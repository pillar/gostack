package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/pillar/gostack/adapters/store"
	"github.com/pillar/gostack/app"
	"github.com/pillar/gostack/benchmarks/internal/benchdata"
	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/kits/agent"
	"github.com/pillar/gostack/kits/web"
	"github.com/pillar/gostack/modules/billing"
	"github.com/pillar/gostack/modules/jobs"
	"github.com/pillar/gostack/modules/webauth"
)

// seedGeneral writes the general (non-game) dataset through the modules' own
// Go APIs where they exist (billing.Service, web.Kit, webauth signup for the
// password hash) and direct inserts for rows whose secrets must be
// deterministic (API keys, users, web sessions, editors).
//
// Seeding runs with synchronous=NORMAL (this process only; the server keeps
// the configured FULL) and ends with a TRUNCATE checkpoint, so the dataset is
// durable before the server starts.
func seedGeneral(ctx context.Context, cfg config.Config, seed uint64, sz benchdata.GeneralSize) {
	start := time.Now()
	cfg.Database.Synchronous = "NORMAL"
	db, err := app.OpenDB(ctx, cfg, true)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.Read.QueryRowContext(ctx, `SELECT count(*) FROM api_keys`).Scan(&n); err != nil || n > 0 {
		log.Fatalf("use a fresh database (api_keys rows: %d, err: %v)", n, err)
	}
	now := time.Now()
	nowMs := now.UnixMilli()

	// API keys: one per billing tenant (scope billing) and one for WebTenant
	// (billing web agent). Inserted directly so the secret is derivable.
	keys := []struct{ tenant, scopes string }{{benchdata.WebTenant, "billing web agent"}}
	for t := range sz.Tenants {
		keys = append(keys, struct{ tenant, scopes string }{benchdata.BillingTenant(t), "billing"})
	}
	must(db.WriteTx(ctx, func(tx *sql.Tx) error {
		for i, k := range keys {
			if _, err := tx.ExecContext(ctx, `INSERT INTO api_keys(id,tenant_id,name,key_hash,scopes,created_at) VALUES(?,?,?,?,?,?)`,
				fmt.Sprintf("key_bench%03d", i), k.tenant, "bench "+k.tenant, auth.Hash(benchdata.APIKey(seed, k.tenant)), k.scopes, nowMs); err != nil {
				return err
			}
		}
		return nil
	}), "api keys")

	// Billing accounts via the service (one ledger entry per credit).
	svc := &billing.Service{DB: db}
	account := func(tenant, id string) {
		if _, err := svc.CreateAccount(ctx, tenant, "seed-create-"+id, id, benchdata.Currency); err != nil {
			log.Fatalf("create account %s/%s: %v", tenant, id, err)
		}
		if _, err := svc.Credit(ctx, tenant, "seed-credit-"+id, id, benchdata.SeedBalance, "seed"); err != nil {
			log.Fatalf("credit %s/%s: %v", tenant, id, err)
		}
	}
	for t := range sz.Tenants {
		for a := range sz.Accounts {
			account(benchdata.BillingTenant(t), benchdata.AccountID(a))
		}
		log.Printf("billing tenant %d/%d (%s)", t+1, sz.Tenants, time.Since(start).Round(time.Second))
	}
	for c := range sz.Orders {
		account(benchdata.WebTenant, benchdata.CustomerAccount(c))
	}

	// Password hash produced by the real webauth signup path (configured
	// Argon2id parameters), shared by every seeded user.
	phc := probeHash(ctx, db, cfg, seed)
	ttl := cfg.Auth.Web.SessionTTL.Milliseconds()
	must(db.WriteTx(ctx, func(tx *sql.Tx) error {
		for u := range sz.Users {
			id := benchdata.UserID(u)
			if _, err := tx.ExecContext(ctx, `INSERT INTO web_users(id,tenant_id,email,password_hash,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
				id, benchdata.WebTenant, benchdata.UserEmail(u), phc, nowMs, nowMs); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO web_sessions(id,tenant_id,user_id,token_hash,csrf_token,created_at,last_seen_at,expires_at) VALUES(?,?,?,?,?,?,?,?)`,
				fmt.Sprintf("wss_bench%05d", u), benchdata.WebTenant, id, auth.Hash(benchdata.WebSession(seed, u)), benchdata.CSRF(seed, u), nowMs, nowMs, nowMs+ttl); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO web_editors(tenant_id,user_id,created_at) VALUES(?,?,?)`, benchdata.WebTenant, id, nowMs); err != nil {
				return err
			}
		}
		return nil
	}), "users")

	// Sites and published pages through WebKit.
	wk := &web.Kit{DB: db, Jobs: &jobs.Queue{DB: db}, Cfg: cfg.Web, Production: cfg.Environment == "production"}
	for s := 0; s <= sz.Sites; s++ {
		id := benchdata.SiteID(s)
		if s == sz.Sites {
			id = benchdata.EditSite
		}
		if _, err := wk.CreateSite(ctx, benchdata.WebTenant, web.Site{ID: id, Name: "Bench " + id, BaseURL: "https://" + id + ".bench.example"}); err != nil {
			log.Fatalf("create site %s: %v", id, err)
		}
		if s == sz.Sites {
			break
		}
		for p := range sz.Pages {
			pg, err := wk.CreatePage(ctx, benchdata.WebTenant, id, "seed", web.PageInput{Kind: "post", Slug: benchdata.Slug(p),
				Title: fmt.Sprintf("Article %d", p), Body: benchdata.PageBody(seed, s, p),
				SEO: web.SEO{Description: fmt.Sprintf("Benchmark article %d of %s", p, id)}})
			if err != nil {
				log.Fatalf("create page %s/%d: %v", id, p, err)
			}
			if _, err := wk.Publish(ctx, benchdata.WebTenant, pg.ID, 0, time.Time{}); err != nil {
				log.Fatalf("publish %s: %v", pg.ID, err)
			}
		}
		log.Printf("site %d/%d (%s)", s+1, sz.Sites, time.Since(start).Round(time.Second))
	}

	if _, err := db.Write.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		log.Fatal(err)
	}
	if _, err := db.Write.ExecContext(ctx, `ANALYZE`); err != nil {
		log.Fatal(err)
	}
	st, _ := os.Stat(cfg.Database.Path)
	out := map[string]any{"dataset": "general", "seed": seed, "size": sz, "api_keys": len(keys),
		"billing_accounts": sz.Tenants*sz.Accounts + sz.Orders, "users": sz.Users, "sessions": sz.Users,
		"sites": sz.Sites + 1, "published_pages": sz.Sites * sz.Pages, "page_body_bytes": benchdata.PageBodyBytes,
		"password_hash_params": phcParams(phc), "db_bytes": st.Size(), "elapsed_s": time.Since(start).Seconds()}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
}

func must(err error, what string) {
	if err != nil {
		log.Fatalf("%s: %v", what, err)
	}
}

// probeHash signs up a throwaway user through the webauth HTTP handler,
// reads its stored Argon2id PHC string and deletes the user again.
func probeHash(ctx context.Context, db *store.DB, cfg config.Config, seed uint64) string {
	m := &webauth.Module{DB: db, Cfg: cfg.Auth.Web, Tenant: benchdata.WebTenant}
	m.Cfg.AllowSignup = true
	m.Init()
	mux := http.NewServeMux()
	m.Routes(mux)
	const email = "hash-probe@bench.example"
	body, _ := json.Marshal(map[string]string{"email": email, "password": benchdata.Password(seed)})
	req := httptest.NewRequest("POST", "/v1/auth/signup", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		log.Fatalf("probe signup: %d %s", rec.Code, rec.Body.String())
	}
	var id, phc string
	must(db.Read.QueryRowContext(ctx, `SELECT id,password_hash FROM web_users WHERE tenant_id=? AND email=?`, benchdata.WebTenant, email).Scan(&id, &phc), "probe user")
	must(db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM web_sessions WHERE tenant_id=? AND user_id=?`, benchdata.WebTenant, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM web_users WHERE tenant_id=? AND id=?`, benchdata.WebTenant, id)
		return err
	}), "delete probe user")
	return phc
}

// phcParams returns the "m=..,t=..,p=.." part of a PHC string.
func phcParams(phc string) string {
	parts := strings.Split(phc, "$")
	if len(parts) == 6 {
		return parts[1] + " " + parts[3]
	}
	return "unknown"
}

// verifyGeneral checks correctness after a general-suite run (server stopped):
// billing reconcile, orders paid exactly once, agent runs terminal without
// missing steps or pending jobs (agent_steps' primary key (run, seq) already
// rules out duplicate step rows).
func verifyGeneral(ctx context.Context, cfg config.Config) error {
	db, err := app.OpenDB(ctx, cfg, true)
	if err != nil {
		return err
	}
	defer db.Close()
	q := func(s string, args ...any) int64 {
		var n int64
		if err := db.Read.QueryRowContext(ctx, s, args...).Scan(&n); err != nil {
			log.Fatalf("%s: %v", s, err)
		}
		return n
	}
	svc := &billing.Service{DB: db}
	mism, err := svc.Reconcile(ctx, "")
	if err != nil {
		return err
	}
	g := benchdata.WebTenant
	// Orders: every paid order has exactly one settle entry of its amount; no
	// order has more than one; unpaid orders have none.
	ordersBy := map[string]int64{}
	rows, err := db.Read.QueryContext(ctx, `SELECT status, count(*) FROM web_orders WHERE tenant_id=? GROUP BY status ORDER BY status`, g)
	if err != nil {
		return err
	}
	for rows.Next() {
		var s string
		var n int64
		if err := rows.Scan(&s, &n); err != nil {
			return err
		}
		ordersBy[s] = n
	}
	rows.Close()
	// Settle entries of orders: key web-order:<id>:settle[:<generation>].
	settles := map[string][]int64{}
	rows, err = db.Read.QueryContext(ctx, `SELECT idempotency_key, amount FROM billing_ledger_entries
		WHERE tenant_id=? AND type='settle' AND idempotency_key LIKE 'web-order:%' ORDER BY idempotency_key`, g)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k string
		var amt int64
		if err := rows.Scan(&k, &amt); err != nil {
			return err
		}
		rest := strings.TrimPrefix(k, "web-order:")
		id, step, _ := strings.Cut(rest, ":")
		if step == "settle" || strings.HasPrefix(step, "settle:") {
			settles[id] = append(settles[id], amt)
		}
	}
	rows.Close()
	var paidWithoutOne, paidWrongAmount, unpaidCharged, orphanSettles int64
	known := map[string]bool{}
	rows, err = db.Read.QueryContext(ctx, `SELECT id, status, amount FROM web_orders WHERE tenant_id=? ORDER BY id`, g)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, status string
		var amt int64
		if err := rows.Scan(&id, &status, &amt); err != nil {
			return err
		}
		known[id] = true
		st := settles[id]
		switch status {
		case "paid", "fulfilled":
			if len(st) != 1 {
				paidWithoutOne++
			} else if st[0] != amt {
				paidWrongAmount++
			}
		case "created":
			if len(st) > 0 {
				unpaidCharged++
			}
		}
	}
	rows.Close()
	for id := range settles {
		if !known[id] {
			orphanSettles++
		}
	}
	// Agent runs.
	runsBy := map[string]int64{}
	rows, err = db.Read.QueryContext(ctx, `SELECT status, count(*) FROM agent_runs WHERE tenant_id=? GROUP BY status ORDER BY status`, g)
	if err != nil {
		return err
	}
	var runs, nonTerminal int64
	for rows.Next() {
		var s string
		var n int64
		if err := rows.Scan(&s, &n); err != nil {
			return err
		}
		runsBy[s] = n
		runs += n
		if s != agent.StatusSucceeded && s != agent.StatusFailed && s != agent.StatusCancelled && s != agent.StatusTimedOut {
			nonTerminal += n
		}
	}
	rows.Close()
	notSucceeded := runs - runsBy[agent.StatusSucceeded]
	wrongSteps := q(`SELECT count(*) FROM agent_runs r WHERE r.tenant_id=? AND r.status='succeeded' AND
		(SELECT count(*) FROM agent_steps s WHERE s.tenant_id=r.tenant_id AND s.run_id=r.id AND s.status='succeeded') <> 3`, g)
	pendingJobs := q(`SELECT count(*) FROM jobs WHERE type=? AND status NOT IN ('succeeded','dead')`, agent.JobType)
	deadJobs := q(`SELECT count(*) FROM jobs WHERE status='dead'`)
	var e2e []int64
	rows, err = db.Read.QueryContext(ctx, `SELECT finished_at - created_at FROM agent_runs WHERE tenant_id=? AND status='succeeded' AND finished_at IS NOT NULL ORDER BY 1`, g)
	if err != nil {
		return err
	}
	for rows.Next() {
		var d int64
		if err := rows.Scan(&d); err != nil {
			return err
		}
		e2e = append(e2e, d)
	}
	rows.Close()
	pct := func(p float64) int64 {
		if len(e2e) == 0 {
			return 0
		}
		return e2e[min(len(e2e)-1, int(p*float64(len(e2e))))]
	}
	editorPages := q(`SELECT count(*) FROM web_pages WHERE tenant_id=? AND site_id=?`, g, benchdata.EditSite)
	editorUnpublished := q(`SELECT count(*) FROM web_pages WHERE tenant_id=? AND site_id=? AND status<>'published'`, g, benchdata.EditSite)
	ok := len(mism) == 0 && paidWithoutOne == 0 && paidWrongAmount == 0 && unpaidCharged == 0 && orphanSettles == 0 &&
		nonTerminal == 0 && notSucceeded == 0 && wrongSteps == 0 && pendingJobs == 0 && deadJobs == 0
	out := map[string]any{
		"billing_reconcile_mismatches": len(mism), "billing_mismatch_samples": mism[:min(len(mism), 5)],
		"orders_by_status": ordersBy, "paid_orders_without_exactly_one_settle": paidWithoutOne,
		"settle_amount_mismatches": paidWrongAmount, "unpaid_orders_with_settle": unpaidCharged, "settles_without_order": orphanSettles,
		"agent_runs_by_status": runsBy, "agent_runs_non_terminal": nonTerminal, "agent_runs_not_succeeded": notSucceeded,
		"agent_succeeded_runs_without_3_steps": wrongSteps,
		"agent_jobs_pending":                   pendingJobs, "dead_jobs": deadJobs,
		"agent_e2e_ms_all_runs": map[string]int64{"n": int64(len(e2e)), "p50": pct(.5), "p95": pct(.95), "p99": pct(.99), "max": pct(1)},
		"editor_pages_created":  editorPages, "editor_pages_not_published": editorUnpublished,
		"ok": ok}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
	if !ok {
		return fmt.Errorf("general verify failed")
	}
	return nil
}
