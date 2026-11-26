package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pillar/gostack/adapters/store"
	"github.com/pillar/gostack/app"
	"github.com/pillar/gostack/benchmarks/internal/benchdata"
	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/kits/maas"
	"github.com/pillar/gostack/kits/saas"
	"github.com/pillar/gostack/modules/billing"
	"github.com/pillar/gostack/modules/jobs"
)

// openSeed opens a fresh database for seeding with synchronous=NORMAL (this
// process only; the server keeps FULL) and refuses a used one.
func openSeed(ctx context.Context, cfg config.Config) *store.DB {
	cfg.Database.Synchronous = "NORMAL"
	db, err := app.OpenDB(ctx, cfg, true)
	if err != nil {
		log.Fatal(err)
	}
	var n int
	if err := db.Read.QueryRowContext(ctx, `SELECT count(*) FROM api_keys`).Scan(&n); err != nil || n > 0 {
		log.Fatalf("use a fresh database (api_keys rows: %d, err: %v)", n, err)
	}
	var u int
	if err := db.Read.QueryRowContext(ctx, `SELECT count(*) FROM web_users`).Scan(&u); err != nil || u > 0 {
		log.Fatalf("use a fresh database (web_users rows: %d, err: %v)", u, err)
	}
	return db
}

func finishSeed(ctx context.Context, db *store.DB, cfg config.Config, start time.Time, out map[string]any) {
	if _, err := db.Write.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		log.Fatal(err)
	}
	if _, err := db.Write.ExecContext(ctx, `ANALYZE`); err != nil {
		log.Fatal(err)
	}
	st, _ := os.Stat(cfg.Database.Path)
	out["db_bytes"], out["elapsed_s"] = st.Size(), time.Since(start).Seconds()
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
}

func insertKey(ctx context.Context, tx *sql.Tx, seed uint64, i int, tenant, scopes string, nowMs int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO api_keys(id,tenant_id,name,key_hash,scopes,created_at) VALUES(?,?,?,?,?,?)`,
		fmt.Sprintf("key_bench%03d", i), tenant, "bench "+tenant, auth.Hash(benchdata.APIKey(seed, tenant)), scopes, nowMs)
	return err
}

// --- MaaS ------------------------------------------------------------------

// seedMaas: per tenant one API key (scope maas) and a prepaid maas-USD account.
func seedMaas(ctx context.Context, cfg config.Config, seed uint64, tenants int) {
	start := time.Now()
	db := openSeed(ctx, cfg)
	defer db.Close()
	nowMs := start.UnixMilli()
	must(db.WriteTx(ctx, func(tx *sql.Tx) error {
		for t := range tenants {
			if err := insertKey(ctx, tx, seed, t, benchdata.MaasTenant(t), maas.Scope, nowMs); err != nil {
				return err
			}
		}
		return nil
	}), "api keys")
	svc := &billing.Service{DB: db}
	acct := maas.AccountID(benchdata.Currency)
	for t := range tenants {
		tn := benchdata.MaasTenant(t)
		if _, err := svc.CreateAccount(ctx, tn, "seed-create", acct, benchdata.Currency); err != nil {
			log.Fatalf("account %s: %v", tn, err)
		}
		if _, err := svc.Credit(ctx, tn, "seed-credit", acct, benchdata.SeedBalance, "seed"); err != nil {
			log.Fatalf("credit %s: %v", tn, err)
		}
	}
	finishSeed(ctx, db, cfg, start, map[string]any{"dataset": "maas", "seed": seed, "tenants": tenants, "account": acct,
		"balance_per_tenant": benchdata.SeedBalance, "models": cfg.Maas.Models})
}

// verifyMaas (server stopped): billing reconcile, every usage row final,
// settled usage cost == settle ledger total per tenant, no open reservation.
func verifyMaas(ctx context.Context, cfg config.Config) error {
	db, err := app.OpenDB(ctx, cfg, true)
	if err != nil {
		return err
	}
	defer db.Close()
	mism, err := (&billing.Service{DB: db}).Reconcile(ctx, "")
	if err != nil {
		return err
	}
	type tot struct {
		Rows, UsageCost, Settled int64
		Status                   map[string]int64
		BillingStates            map[string]int64
	}
	per := map[string]*tot{}
	get := func(t string) *tot {
		if per[t] == nil {
			per[t] = &tot{Status: map[string]int64{}, BillingStates: map[string]int64{}}
		}
		return per[t]
	}
	rows, err := db.Read.QueryContext(ctx, `SELECT tenant_id, status, billing_state, count(*), coalesce(sum(cost),0) FROM maas_usage
		GROUP BY tenant_id, status, billing_state ORDER BY tenant_id, status, billing_state`)
	if err != nil {
		return err
	}
	var open, badState int64
	for rows.Next() {
		var t, st, bs string
		var n, cost int64
		if err := rows.Scan(&t, &st, &bs, &n, &cost); err != nil {
			return err
		}
		x := get(t)
		x.Rows += n
		x.Status[st] += n
		x.BillingStates[bs] += n
		if bs == "settled" {
			x.UsageCost += cost
		}
		if st == "pending" || st == "reconciling" {
			open += n
		}
		if bs == "reserved" || bs == "uncertain" || bs == "error" {
			badState += n
		}
	}
	rows.Close()
	rows, err = db.Read.QueryContext(ctx, `SELECT tenant_id, coalesce(sum(amount),0) FROM billing_ledger_entries
		WHERE type='settle' AND account_id=? GROUP BY tenant_id ORDER BY tenant_id`, maas.AccountID(benchdata.Currency))
	if err != nil {
		return err
	}
	for rows.Next() {
		var t string
		var s int64
		if err := rows.Scan(&t, &s); err != nil {
			return err
		}
		get(t).Settled = s
	}
	rows.Close()
	var costMismatch int64
	for _, x := range per {
		if x.UsageCost != x.Settled {
			costMismatch++
		}
	}
	var openRsv int64
	if err := db.Read.QueryRowContext(ctx, `SELECT count(*) FROM billing_reservations WHERE status IN ('reserved','reconciling')`).Scan(&openRsv); err != nil {
		return err
	}
	ok := len(mism) == 0 && open == 0 && badState == 0 && costMismatch == 0 && openRsv == 0
	out := map[string]any{"billing_reconcile_mismatches": len(mism), "usage_rows_pending_or_reconciling": open,
		"usage_rows_billing_reserved_uncertain_error": badState, "tenants_usage_cost_ne_settled": costMismatch,
		"reservations_open": openRsv, "per_tenant": per, "ok": ok}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
	if !ok {
		return fmt.Errorf("maas verify failed")
	}
	return nil
}

// --- SaaS ------------------------------------------------------------------

func saasKit(db *store.DB, cfg config.Config) *saas.Kit {
	return &saas.Kit{DB: db, Jobs: &jobs.Queue{DB: db}, Keys: auth.APIKeys{DB: db}, Billing: &billing.Service{DB: db}, Cfg: cfg.SaaS}
}

// seedSaaS: users with sessions; Orgs orgs (owner + 4 members via invite and
// accept, active plan pro); Renewals orgs subscribed to bench-renew with a
// clock one month and a day in the past, so their renewal is due at start.
func seedSaaS(ctx context.Context, cfg config.Config, seed uint64, sz benchdata.SaaSSize) {
	start := time.Now()
	db := openSeed(ctx, cfg)
	defer db.Close()
	nowMs := start.UnixMilli()
	phc := probeHash(ctx, db, cfg, seed)
	ttl := cfg.Auth.Web.SessionTTL.Milliseconds()
	for lo := 0; lo < sz.Users(); lo += 2000 {
		hi := min(lo+2000, sz.Users())
		must(db.WriteTx(ctx, func(tx *sql.Tx) error {
			for u := lo; u < hi; u++ {
				if _, err := tx.ExecContext(ctx, `INSERT INTO web_users(id,tenant_id,email,password_hash,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
					benchdata.UserID(u), benchdata.WebTenant, benchdata.UserEmail(u), phc, nowMs, nowMs); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO web_sessions(id,tenant_id,user_id,token_hash,csrf_token,created_at,last_seen_at,expires_at) VALUES(?,?,?,?,?,?,?,?)`,
					fmt.Sprintf("wss_bench%05d", u), benchdata.WebTenant, benchdata.UserID(u), auth.Hash(benchdata.WebSession(seed, u)), benchdata.CSRF(seed, u), nowMs, nowMs, nowMs+ttl); err != nil {
					return err
				}
			}
			return nil
		}), "users")
	}
	k := saasKit(db, cfg)
	org := func(owner int, plan string) string {
		o, err := k.CreateOrg(ctx, benchdata.UserID(owner), fmt.Sprintf("Bench org %d", owner), fmt.Sprintf("bench-org-%05d", owner))
		if err != nil {
			log.Fatalf("org of %d: %v", owner, err)
		}
		if _, err := k.TopUp(ctx, o.ID, benchdata.Currency, benchdata.SeedBalance, "seed-topup", "seed"); err != nil {
			log.Fatalf("topup %s: %v", o.ID, err)
		}
		if _, err := k.Subscribe(ctx, benchdata.UserID(owner), o.ID, plan); err != nil {
			log.Fatalf("subscribe %s: %v", o.ID, err)
		}
		return o.ID
	}
	for i := range sz.Orgs {
		id := org(i, benchdata.SaaSReadPlan)
		for m := range benchdata.SaaSSeedMembers {
			u := sz.Member(i, m)
			_, tok, err := k.CreateInvite(ctx, benchdata.UserID(i), id, benchdata.UserEmail(u), saas.RoleMember)
			if err != nil {
				log.Fatalf("invite %d into %s: %v", u, id, err)
			}
			if _, err := k.AcceptInvite(ctx, benchdata.UserID(u), benchdata.UserEmail(u), tok); err != nil {
				log.Fatalf("accept %d into %s: %v", u, id, err)
			}
		}
		if (i+1)%200 == 0 {
			log.Printf("orgs %d/%d (%s)", i+1, sz.Orgs, time.Since(start).Round(time.Second))
		}
	}
	past := time.Now().AddDate(0, -1, -1)
	k.Now = func() time.Time { return past }
	for r := range sz.Renewals {
		org(sz.Orgs+sz.Pool+r, benchdata.SaaSRenewPlan)
	}
	log.Printf("renewal orgs %d (%s)", sz.Renewals, time.Since(start).Round(time.Second))
	finishSeed(ctx, db, cfg, start, map[string]any{"dataset": "saas", "seed": seed, "size": sz, "users": sz.Users(),
		"members_per_org": 1 + benchdata.SaaSSeedMembers, "renewal_subscriptions_due": sz.Renewals,
		"password_hash_params": phcParams(phc)})
}

func openRO(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
}

// renewalRateTarget is the candidate (not PRD) renewal throughput.
const renewalRateTarget = 50.0

// waitRenewals runs while the server is up (read-only connection): waits until
// all bench-renew subscriptions advanced to period 2 and reports the renewal
// throughput from the renewal debits' ledger timestamps.
func waitRenewals(ctx context.Context, cfg config.Config, want int, timeout time.Duration) error {
	db, err := openRO(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer db.Close()
	t0 := time.Now()
	var done int
	for {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM saas_subscriptions WHERE plan_id=? AND period_n>=2`, benchdata.SaaSRenewPlan).Scan(&done); err != nil {
			return err
		}
		if done >= want || time.Since(t0) > timeout {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	var n, first, last int64
	if err := db.QueryRowContext(ctx, `SELECT count(*), coalesce(min(created_at),0), coalesce(max(created_at),0) FROM billing_ledger_entries
		WHERE type='debit' AND idempotency_key LIKE 'saas-sub:%:2'`).Scan(&n, &first, &last); err != nil {
		return err
	}
	rate := 0.0
	if last > first {
		rate = float64(n) / (float64(last-first) / 1000)
	}
	ok := done >= want && rate >= renewalRateTarget
	out := map[string]any{"scenario": "saas_renewals", "renewals_due": want, "renewed": done, "renewal_debits": n,
		"first_to_last_s": float64(last-first) / 1000, "renewals_per_s": rate, "waited_s": time.Since(t0).Seconds(),
		"budget": fmt.Sprintf("候选，非 PRD: 全部续费完成且不少于 %.0f 次/s", renewalRateTarget), "pass_local": ok}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
	if done < want {
		return fmt.Errorf("only %d of %d subscriptions renewed after %s", done, want, timeout)
	}
	return nil
}

// verifySaaS (server stopped): billing reconcile; every paid subscription has
// exactly one debit per paid period (keys saas-sub:<sub>:1..period_n); all
// bench-renew subscriptions renewed once and none due; every org has an owner.
func verifySaaS(ctx context.Context, cfg config.Config, sz benchdata.SaaSSize) error {
	db, err := app.OpenDB(ctx, cfg, true)
	if err != nil {
		return err
	}
	defer db.Close()
	mism, err := (&billing.Service{DB: db}).Reconcile(ctx, "")
	if err != nil {
		return err
	}
	debits := map[string]map[int64]int{}
	rows, err := db.Read.QueryContext(ctx, `SELECT idempotency_key FROM billing_ledger_entries WHERE type='debit' AND idempotency_key LIKE 'saas-sub:%' ORDER BY idempotency_key`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return err
		}
		parts := strings.Split(k, ":")
		if len(parts) != 3 {
			continue
		}
		n, _ := strconv.ParseInt(parts[2], 10, 64)
		if debits[parts[1]] == nil {
			debits[parts[1]] = map[int64]int{}
		}
		debits[parts[1]][n]++
	}
	rows.Close()
	now := time.Now().UnixMilli()
	var subs, wrongDebits, due, renewed, renewSubs int64
	rows, err = db.Read.QueryContext(ctx, `SELECT id, plan_id, state, period_n, period_end FROM saas_subscriptions ORDER BY id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, plan, state string
		var n, end int64
		if err := rows.Scan(&id, &plan, &state, &n, &end); err != nil {
			return err
		}
		subs++
		d := debits[id]
		okd := len(d) == int(n)
		for p := int64(1); p <= n; p++ {
			okd = okd && d[p] == 1
		}
		if !okd {
			wrongDebits++
		}
		if state != saas.StateCanceled && end <= now {
			due++
		}
		if plan == benchdata.SaaSRenewPlan {
			renewSubs++
			if n == 2 {
				renewed++
			}
		}
	}
	rows.Close()
	var renewalDebits, noOwner, deadJobs, members, accepted int64
	q := func(dst *int64, s string, args ...any) {
		if err := db.Read.QueryRowContext(ctx, s, args...).Scan(dst); err != nil {
			log.Fatalf("%s: %v", s, err)
		}
	}
	q(&renewalDebits, `SELECT count(*) FROM billing_ledger_entries WHERE type='debit' AND idempotency_key LIKE 'saas-sub:%:2'`)
	q(&noOwner, `SELECT count(*) FROM saas_orgs o WHERE NOT EXISTS (SELECT 1 FROM saas_memberships m WHERE m.org_id=o.id AND m.role='owner')`)
	q(&deadJobs, `SELECT count(*) FROM jobs WHERE status='dead'`)
	q(&members, `SELECT count(*) FROM saas_memberships`)
	q(&accepted, `SELECT count(*) FROM saas_invites WHERE accepted_at IS NOT NULL`)
	ok := len(mism) == 0 && wrongDebits == 0 && due == 0 && renewed == int64(sz.Renewals) && renewSubs == int64(sz.Renewals) &&
		renewalDebits == renewed && noOwner == 0 && deadJobs == 0
	out := map[string]any{"billing_reconcile_mismatches": len(mism), "subscriptions": subs,
		"subscriptions_without_exactly_one_debit_per_period": wrongDebits, "subscriptions_due": due,
		"renewal_subscriptions": renewSubs, "renewed_once": renewed, "renewal_debits": renewalDebits,
		"orgs_without_owner": noOwner, "dead_jobs": deadJobs, "memberships": members, "invites_accepted": accepted, "ok": ok}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
	if !ok {
		return fmt.Errorf("saas verify failed")
	}
	return nil
}
