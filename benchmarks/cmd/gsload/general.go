package main

// General (non-game) scenarios: core (API-key billing, webauth), WebKit,
// AgentKit and a SaaS-like mix. Server: benchmarks/cmd/gsapp with
// benchmarks/config/bench-general.yaml, dataset from gsseed -dataset general.
// Budgets name their source: "§13 ..." reuses a PRD §13 general budget;
// "候选，非 PRD" marks a candidate target that the PRD does not define.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pillar/gostack/benchmarks/internal/benchdata"
	"github.com/pillar/gostack/benchmarks/internal/hist"
)

// agentE2EP95Ms is the candidate (not PRD) end-to-end budget of a 3-step run,
// created -> succeeded, judged at P95 (it includes up to queue.poll_interval).
const agentE2EP95Ms = 2000

// hotPages bounds the page set of the ETag scenario per site, so warmup
// learns the ETags and the steady phase is (almost) all 304.
const hotPages = 100

func init() {
	scenarios = append(scenarios,
		scenario{"core_apikey_read", "GET /v1/billing/accounts/{id}: API key verify (hash lookup) + account PK read; 10 tenants x 1000 accounts",
			Budget{"§13 索引点查", 500, .99, 50, .001}, []weighted{{"acct_get", 1}}},
		scenario{"core_session_me", "GET /v1/auth/me with a seeded web session cookie (session+user join; no idle-refresh write)",
			Budget{"§13 索引点查", 500, .99, 50, .001}, []weighted{{"me_session", 1}}},
		scenario{"core_billing_full", "billing FULL money path: 50% debit (1 commit, Idempotency-Key, 2% replays) / 50% reserve+settle (2 requests, 2 commits); rate = operations/s",
			Budget{"§13 FULL 同步写", 100, .99, 150, .001}, []weighted{{"debit", 1}, {"reserve_settle", 1}}},
		scenario{"core_login", "POST /v1/auth/login: Argon2id verify (m=19 MiB t=2 p=1, max_concurrent_hashes 2) + session insert (FULL); candidate, not PRD — use -sat for the sustainable rate",
			Budget{"候选，非 PRD: 登录 Argon2id", 10, .99, 500, .001}, []weighted{{"login", 1}}},
		scenario{"web_public_page", "GET /v1/web/public/{site}/pages/{slug} anonymous, no If-None-Match (site + page/revision join, ~2.4 KiB JSON); 10 sites x 1000 pages",
			Budget{"§13 索引点查", 500, .99, 50, .001}, []weighted{{"page", 1}}},
		scenario{"web_public_304", "GET public page with If-None-Match of a known ETag -> 304 (server still reads and hashes the page); 10 sites x 100 hot pages",
			Budget{"§13 索引点查", 500, .99, 50, .001}, []weighted{{"page_inm", 1}}},
		scenario{"web_sitemap", "GET /v1/web/public/{site}/sitemap.xml, 1000 URLs per site (~110 KiB); candidate, not PRD",
			Budget{"候选，非 PRD: sitemap 1000 URL", 20, .99, 200, .001}, []weighted{{"sitemap", 1}}},
		scenario{"web_editor_write", "editor session (cookie + CSRF): POST create page (2 KiB) + POST publish = 2 requests, 2 FULL commits; rate = operations/s",
			Budget{"§13 FULL 同步写 (P99 限值; 1 操作 = 2 次提交)", 50, .99, 150, .001}, []weighted{{"editor_write", 1}}},
		scenario{"web_order_pay", "API key: POST /v1/web/orders (Idempotency-Key) + POST /orders/{id}/pay (billing reserve + settle + transition) ≈ 5 FULL commits; candidate, not PRD",
			Budget{"候选，非 PRD: 下单+支付", 20, .99, 300, .001}, []weighted{{"order_pay", 1}}},
		scenario{"agent_runs", "POST /v1/agent/runs (bench.three_steps, Idempotency-Key, 2% replays); HTTP create judged with the §13 FULL P99; afterwards drain and report created->succeeded latency (candidate P95<=2s), throughput, lost/duplicate runs",
			Budget{"§13 FULL 同步写 (HTTP 创建); 端到端为候选", 10, .99, 150, .001}, []weighted{{"agent_create", 1}}},
		scenario{"saas_mix", "reads 80% (account 20, me 20, page 25, page 304 10, sitemap 5) / writes 20% (debit 8, reserve+settle 4, editor write 3, order+pay 5); candidate, not PRD",
			Budget{"候选，非 PRD: SaaS 80/20 混合", 200, .99, 150, .001},
			[]weighted{{"acct_get", 20}, {"me_session", 20}, {"page", 25}, {"page_inm", 10}, {"sitemap", 5},
				{"debit", 8}, {"reserve_settle", 4}, {"editor_write", 3}, {"order_pay", 5}}},
	)
	postRun["agent_runs"] = agentPost
}

// postRun hooks run after a scenario's rate step (after the pass verdict; they may fail it).
var postRun = map[string]func(f flags, c *client, res *Result){}

type recKey struct{}

// recorded reports whether the request belongs to the steady (recorded) phase.
func recorded(ctx context.Context) bool { v, _ := ctx.Value(recKey{}).(bool); return v }

// genState is the client state of the general scenarios.
type genState struct {
	sz      benchdata.GeneralSize
	etags   sync.Map // site/slug -> etag
	pageSeq atomic.Int64

	mu      sync.Mutex
	debits  []replayRec // successful debits for replay checks
	agents  []replayRec // successful run creates for replay checks
	created map[string]bool
	gen     int // agent tag generation (one per rate step)
}

type replayRec struct{ tenant, path, body, key, id string }

func (g *genState) remember(list *[]replayRec, rec replayRec, r *rand.Rand) {
	g.mu.Lock()
	if len(*list) < 4096 {
		*list = append(*list, rec)
	} else {
		(*list)[r.IntN(len(*list))] = rec
	}
	g.mu.Unlock()
}

func (g *genState) pick(list []replayRec, r *rand.Rand) *replayRec {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(list) == 0 || r.IntN(50) != 0 {
		return nil
	}
	x := list[r.IntN(len(list))]
	return &x
}

func (c *client) agentTag() string {
	c.gen.mu.Lock()
	defer c.gen.mu.Unlock()
	return fmt.Sprintf("%s-%d", c.runID, c.gen.gen)
}

func (c *client) key(tenant string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + benchdata.APIKey(c.seed, tenant)}
}

func (c *client) session(u int, csrf bool) map[string]string {
	tok := benchdata.WebSession(c.seed, u)
	// Both cookie names: __Host- in production (bench-general.yaml), plain otherwise.
	h := map[string]string{"Cookie": "__Host-gostack_session=" + tok + "; gostack_session=" + tok}
	if csrf {
		h["X-CSRF-Token"] = benchdata.CSRF(c.seed, u)
	}
	return h
}

func with(h map[string]string, k, v string) map[string]string { h[k] = v; return h }

func idOf(b []byte, path ...string) string {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	for i, p := range path {
		v, ok := m[p]
		if !ok {
			return ""
		}
		if i == len(path)-1 {
			s, _ := v.(string)
			return s
		}
		if m, ok = v.(map[string]any); !ok {
			return ""
		}
	}
	return ""
}

// runGeneral executes a general-suite op; ok=false when op is not one of them.
func (c *client) runGeneral(ctx context.Context, op string, r *rand.Rand) (outcome, bool) {
	g := c.gen
	o := outcome{op: op}
	var st int
	var b []byte
	var err error
	finish := func() (outcome, bool) {
		o.status = st
		o.kind, _ = classify(st, b, err)
		if err != nil {
			o.errMsg = err.Error()
		}
		return o, true
	}
	replay := func(rec *replayRec, name string) (outcome, bool) {
		o.op = name
		var h2 http.Header
		st, b, h2, err = c.do(ctx, "POST", c.base+rec.path, -1, []byte(rec.body), with(c.key(rec.tenant), "Idempotency-Key", rec.key))
		if err == nil && st < 300 {
			got := idOf(b, "entry", "id")
			if got == "" {
				got = idOf(b, "id")
			}
			ok := got == rec.id && h2.Get("Idempotent-Replayed") == "true"
			if ok {
				c.replays.ok.Add(1)
			} else {
				c.replays.mismatch.Add(1)
			}
		}
		return finish()
	}
	switch op {
	case "acct_get":
		t := benchdata.BillingTenant(r.IntN(g.sz.Tenants))
		st, b, _, err = c.do(ctx, "GET", c.base+"/v1/billing/accounts/"+benchdata.AccountID(r.IntN(g.sz.Accounts)), -1, nil, c.key(t))
	case "debit":
		if rec := g.pick(g.debits, r); rec != nil {
			return replay(rec, "debit_replay")
		}
		t := benchdata.BillingTenant(r.IntN(g.sz.Tenants))
		path := "/v1/billing/accounts/" + benchdata.AccountID(r.IntN(g.sz.Accounts)) + "/debit"
		key := fmt.Sprintf("db-%s-%x", c.runID, r.Uint64())
		body := `{"amount":1,"note":"bench"}`
		st, b, _, err = c.do(ctx, "POST", c.base+path, -1, []byte(body), with(c.key(t), "Idempotency-Key", key))
		if err == nil && st == 200 {
			if id := idOf(b, "entry", "id"); id != "" {
				g.remember(&g.debits, replayRec{t, path, body, key, id}, r)
			}
		}
	case "reserve_settle":
		t := benchdata.BillingTenant(r.IntN(g.sz.Tenants))
		key := fmt.Sprintf("rs-%s-%x", c.runID, r.Uint64())
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/billing/accounts/"+benchdata.AccountID(r.IntN(g.sz.Accounts))+"/reservations", -1,
			[]byte(`{"amount":5,"ttl_seconds":300}`), with(c.key(t), "Idempotency-Key", key+"-r"))
		if err != nil || st != 201 {
			o.op = "reserve_settle:reserve"
			return finish()
		}
		rid := idOf(b, "reservation", "id")
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/billing/reservations/"+rid+"/settle", -1, []byte(`{"amount":3}`), with(c.key(t), "Idempotency-Key", key+"-s"))
	case "login":
		u := r.IntN(g.sz.Users)
		body, _ := json.Marshal(map[string]string{"email": benchdata.UserEmail(u), "password": benchdata.Password(c.seed)})
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/auth/login", -1, body, nil)
	case "me_session":
		st, b, _, err = c.do(ctx, "GET", c.base+"/v1/auth/me", -1, nil, c.session(r.IntN(g.sz.Users), false))
	case "page":
		st, b, _, err = c.do(ctx, "GET", c.base+"/v1/web/public/"+benchdata.SiteID(r.IntN(g.sz.Sites))+"/pages/"+benchdata.Slug(r.IntN(g.sz.Pages)), -1, nil, nil)
	case "page_inm":
		p := benchdata.SiteID(r.IntN(g.sz.Sites)) + "/pages/" + benchdata.Slug(r.IntN(min(hotPages, g.sz.Pages)))
		var hdr map[string]string
		if et, ok := g.etags.Load(p); ok {
			hdr = map[string]string{"If-None-Match": et.(string)}
		}
		var h http.Header
		st, b, h, err = c.do(ctx, "GET", c.base+"/v1/web/public/"+p, -1, nil, hdr)
		switch {
		case err == nil && st == 304:
			o.op = "page_304"
		case err == nil && st == 200:
			o.op = "page_200_etag_unknown"
			if hdr != nil {
				o.op = "page_200_etag_changed"
			}
			if et := h.Get("ETag"); et != "" {
				g.etags.Store(p, et)
			}
		}
	case "sitemap":
		st, b, _, err = c.do(ctx, "GET", c.base+"/v1/web/public/"+benchdata.SiteID(r.IntN(g.sz.Sites))+"/sitemap.xml", -1, nil, nil)
	case "editor_write":
		u := r.IntN(g.sz.Users)
		n := g.pageSeq.Add(1)
		body := fmt.Sprintf(`{"kind":"post","slug":"r-%s/p-%d","title":"Bench %d","body":%q,"seo":{"description":"bench"}}`,
			c.runID, n, n, benchdata.PageBody(c.seed, 99, int(n)))
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/web/sites/"+benchdata.EditSite+"/pages", -1, []byte(body), c.session(u, true))
		if err != nil || st != 201 {
			o.op = "editor_write:create"
			return finish()
		}
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/web/pages/"+idOf(b, "id")+"/publish", -1, []byte(`{}`), c.session(u, true))
	case "order_pay":
		acct := benchdata.CustomerAccount(r.IntN(g.sz.Orders))
		body := fmt.Sprintf(`{"account_id":%q,"amount":%d,"customer_ref":"bench","items":[{"sku":"bench-item","qty":1}]}`, acct, 100+r.IntN(900))
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/web/orders", -1, []byte(body),
			with(c.key(benchdata.WebTenant), "Idempotency-Key", fmt.Sprintf("ord-%s-%x", c.runID, r.Uint64())))
		if err != nil || st != 201 {
			o.op = "order_pay:create"
			return finish()
		}
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/web/orders/"+idOf(b, "id")+"/pay", -1, []byte(`{}`), c.key(benchdata.WebTenant))
	case "agent_create":
		if rec := g.pick(g.agents, r); rec != nil {
			return replay(rec, "agent_create_replay")
		}
		path := "/v1/agent/runs"
		body := fmt.Sprintf(`{"workflow":%q,"input":{"tag":%q,"n":%d}}`, benchdata.Workflow, c.agentTag(), r.Uint32())
		key := fmt.Sprintf("ag-%s-%x", c.runID, r.Uint64())
		st, b, _, err = c.do(ctx, "POST", c.base+path, -1, []byte(body), with(c.key(benchdata.WebTenant), "Idempotency-Key", key))
		if err == nil && st == 201 {
			if id := idOf(b, "id"); id != "" {
				g.mu.Lock()
				g.created[id] = recorded(ctx)
				g.mu.Unlock()
				g.remember(&g.agents, replayRec{benchdata.WebTenant, path, body, key, id}, r)
			}
		}
	default:
		return outcome{}, false
	}
	return finish()
}

// prefetchETags learns the ETags of the hot pages before a scenario that uses
// page_inm, so its steady phase measures 304s rather than cold 200s.
func (c *client) prefetchETags(sc scenario) {
	uses := false
	for _, w := range sc.mix {
		uses = uses || w.op == "page_inm"
	}
	if !uses {
		return
	}
	g := c.gen
	jobs := make(chan string)
	var wg sync.WaitGroup
	var failed atomic.Int64
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				st, _, h, err := c.do(context.Background(), "GET", c.base+"/v1/web/public/"+p, -1, nil, nil)
				if err != nil || st != 200 || h.Get("ETag") == "" {
					failed.Add(1)
					continue
				}
				g.etags.Store(p, h.Get("ETag"))
			}
		}()
	}
	for s := range g.sz.Sites {
		for p := range min(hotPages, g.sz.Pages) {
			jobs <- benchdata.SiteID(s) + "/pages/" + benchdata.Slug(p)
		}
	}
	close(jobs)
	wg.Wait()
	if n := failed.Load(); n > 0 {
		log.Printf("prefetch ETags: %d pages failed", n)
	}
}

type runRow struct {
	ID         string          `json:"id"`
	Status     string          `json:"status"`
	Input      json.RawMessage `json:"input"`
	CreatedAt  int64           `json:"created_at"`
	FinishedAt *int64          `json:"finished_at"`
}

// agentPost waits until the runs created by this rate step are finished, then
// reports created->finished latency (server timestamps), throughput and
// lost/duplicate runs. Runs are matched by the input tag of this step.
func agentPost(f flags, c *client, res *Result) {
	g := c.gen
	g.mu.Lock()
	created := g.created
	tag := fmt.Sprintf("%s-%d", c.runID, g.gen)
	g.created = map[string]bool{}
	g.gen++
	g.mu.Unlock()
	ctx := context.Background()
	hdr := c.key(benchdata.WebTenant)
	list := func(q string) ([]runRow, string, error) {
		st, b, _, err := c.do(ctx, "GET", c.base+"/v1/agent/runs?"+q, -1, nil, hdr)
		if err != nil || st != 200 {
			return nil, "", fmt.Errorf("list runs: %d %v %s", st, err, b)
		}
		var out struct {
			Runs []runRow `json:"runs"`
			Next string   `json:"next_before"`
		}
		err = json.Unmarshal(b, &out)
		return out.Runs, out.Next, err
	}
	t0 := time.Now()
	drained := false
	for time.Since(t0) < f.agentWait {
		busy := 0
		for _, s := range []string{"queued", "running", "waiting"} {
			rs, _, err := list("limit=1&status=" + s)
			if err != nil {
				log.Printf("agent drain: %v", err)
			}
			busy += len(rs)
		}
		if busy == 0 {
			drained = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	drain := time.Since(t0)
	// Collect this step's runs (newest first) until older than the oldest create.
	var minCreated int64 = 1<<63 - 1
	seen := map[string]runRow{}
	before := ""
	for pages := 0; pages < 100000; pages++ {
		q := "limit=100"
		if before != "" {
			q += "&before=" + url.QueryEscape(before)
		}
		rs, next, err := list(q)
		if err != nil {
			log.Printf("agent collect: %v", err)
			break
		}
		older := false
		for _, r := range rs {
			var in struct {
				Tag string `json:"tag"`
			}
			_ = json.Unmarshal(r.Input, &in)
			if in.Tag == tag {
				seen[r.ID] = r
				minCreated = min(minCreated, r.CreatedAt)
			} else if len(seen) > 0 && r.CreatedAt < minCreated-60_000 {
				older = true
			}
		}
		if older || next == "" || len(rs) == 0 {
			break
		}
		before = next
	}
	e2e := hist.New()
	var lost, notSucceeded, dup, steadyRuns int64
	var firstCreated, lastFinished int64 = 1<<63 - 1, 0
	for id, rec := range created {
		r, ok := seen[id]
		if !ok {
			lost++
			continue
		}
		if r.Status != "succeeded" || r.FinishedAt == nil {
			notSucceeded++
			continue
		}
		if rec {
			steadyRuns++
			e2e.Record(time.Duration(*r.FinishedAt-r.CreatedAt) * time.Millisecond)
			firstCreated = min(firstCreated, r.CreatedAt)
			lastFinished = max(lastFinished, *r.FinishedAt)
		}
	}
	for id := range seen {
		if _, ok := created[id]; !ok {
			dup++
		}
	}
	thr := 0.0
	if lastFinished > firstCreated {
		thr = float64(steadyRuns) / (float64(lastFinished-firstCreated) / 1000)
	}
	sum := e2e.Summary()
	p95 := e2e.Quantile(.95)
	if res.Extra == nil {
		res.Extra = map[string]any{}
	}
	res.Extra["agent"] = map[string]any{
		"tag": tag, "created_201": len(created), "found": len(seen), "steady_runs": steadyRuns,
		"lost": lost, "not_succeeded": notSucceeded, "duplicates": dup, "drained": drained, "drain_s": drain.Seconds(),
		"e2e_created_to_finished": sum, "e2e_p95_ms": p95, "e2e_budget": "候选，非 PRD: P95 <= " + strconv.Itoa(agentE2EP95Ms) + " ms",
		"runs_per_s_completed": thr,
	}
	fail := func(s string) { res.Pass = false; res.FailReasons = append(res.FailReasons, s) }
	if !drained {
		fail(fmt.Sprintf("agent runs not drained after %s", f.agentWait))
	}
	if lost+notSucceeded > 0 {
		fail(fmt.Sprintf("%d runs lost, %d not succeeded", lost, notSucceeded))
	}
	if dup > 0 {
		fail(fmt.Sprintf("%d duplicate runs", dup))
	}
	if p95 > agentE2EP95Ms {
		fail(fmt.Sprintf("agent e2e p95 %.0fms > %dms (candidate)", p95, agentE2EP95Ms))
	}
	log.Printf("agent_runs: created=%d found=%d lost=%d not_succeeded=%d dup=%d drain=%.1fs e2e p50=%.0f p95=%.0f p99=%.0f ms, %.1f runs/s",
		len(created), len(seen), lost, notSucceeded, dup, drain.Seconds(), sum.P50, p95, sum.P99, thr)
}
