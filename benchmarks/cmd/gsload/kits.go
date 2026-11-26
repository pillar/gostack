package main

// MaaS and SaaS kit scenarios. MaaS: server cmd/example + bench-maas.yaml,
// fake upstream cmd/gsupstream (outside the server cgroup). SaaS: server
// cmd/example + bench-saas.yaml. Datasets: gsseed -dataset maas|saas.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pillar/gostack/benchmarks/internal/benchdata"
	"github.com/pillar/gostack/benchmarks/internal/hist"
)

// maasOverheadP99Ms is the candidate (not PRD) gateway overhead budget:
// client latency minus the upstream's configured time, at P99.
const maasOverheadP99Ms = 50

var (
	maasChatUpstreamMs   = float64(benchdata.UpstreamLatencyMs)
	maasStreamUpstreamMs = float64(benchdata.UpstreamChunks * benchdata.UpstreamChunkIntervalMs)
)

func init() {
	scenarios = append(scenarios,
		scenario{"maas_models", "GET /v1/models with a maas API key (key verify + in-memory catalog); 10 tenants",
			Budget{"§13 索引点查", 500, .99, 50, .001}, []weighted{{"maas_models", 1}}},
		scenario{"maas_chat", fmt.Sprintf("POST /v1/chat/completions stream=false via fake upstream (%dms, usage returned): reserve + usage row + settle + finalize = 4 FULL commits; limit = upstream %dms + %dms gateway overhead; candidate, not PRD",
			benchdata.UpstreamLatencyMs, benchdata.UpstreamLatencyMs, maasOverheadP99Ms),
			Budget{"候选，非 PRD: MaaS 网关开销 P99<=50ms", 50, .99, maasChatUpstreamMs + maasOverheadP99Ms, .001}, []weighted{{"maas_chat", 1}}},
		scenario{"maas_stream", fmt.Sprintf("POST /v1/chat/completions stream=true, %d chunks x %dms (%dms upstream), read to [DONE]; latency = whole stream; candidate, not PRD",
			benchdata.UpstreamChunks, benchdata.UpstreamChunkIntervalMs, benchdata.UpstreamChunks*benchdata.UpstreamChunkIntervalMs),
			Budget{"候选，非 PRD: MaaS 流式网关开销 P99<=50ms", 20, .99, maasStreamUpstreamMs + maasOverheadP99Ms, .001}, []weighted{{"maas_stream", 1}}},
		scenario{"saas_reads", "session reads: GET /v1/orgs/{org}/entitlements 40 / members 30 / subscription 30 (membership check + point reads); 1000 orgs x 5 members",
			Budget{"§13 索引点查", 500, .99, 50, .001}, []weighted{{"saas_entitlements", 40}, {"saas_members", 30}, {"saas_subscription", 30}}},
		scenario{"saas_writes", "session writes (CSRF): 50% invite create + accept (2 requests, 2 FULL commits) / 50% member role change (1 commit); rate = operations/s",
			Budget{"§13 FULL 同步写 (P99 限值; 速率为候选)", 50, .99, 150, .001}, []weighted{{"saas_invite_accept", 1}, {"saas_role", 1}}},
	)
	postRun["maas_chat"] = overheadPost(maasChatUpstreamMs)
	postRun["maas_stream"] = overheadPost(maasStreamUpstreamMs)
	prepare["saas_reads"] = (*client).prefetchOrgs
	prepare["saas_writes"] = (*client).prefetchOrgs
}

// prepare hooks run once before a scenario's first rate step.
var prepare = map[string]func(c *client){}

// overheadPost reports gateway overhead = client latency - configured upstream time.
func overheadPost(upstreamMs float64) func(f flags, c *client, res *Result) {
	return func(_ flags, _ *client, res *Result) {
		if res.Extra == nil {
			res.Extra = map[string]any{}
		}
		l := res.Latency
		res.Extra["maas"] = map[string]any{"upstream_configured_ms": upstreamMs,
			"overhead_ms":     map[string]float64{"p50": l.P50 - upstreamMs, "p95": l.P95 - upstreamMs, "p99": l.P99 - upstreamMs, "max": l.Max - upstreamMs},
			"overhead_budget": fmt.Sprintf("候选，非 PRD: P99 <= %d ms", maasOverheadP99Ms)}
	}
}

func chatBody(model string, stream bool, n uint64) []byte {
	return fmt.Appendf(nil, `{"model":%q,"stream":%v,"max_tokens":256,"messages":[{"role":"system","content":"You are a benchmark."},{"role":"user","content":"request %d: say something"}]}`,
		model, stream, n)
}

// readStream reads an SSE body to the end; it fails unless it ends with
// [DONE] and carries no error event.
func readStream(resp *http.Response) (chunks int, err error) {
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	done := false
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		data := line[6:]
		if string(data) == "[DONE]" {
			done = true
			continue
		}
		if bytes.Contains(data, []byte(`"error":`)) {
			return chunks, fmt.Errorf("stream error event: %.200s", data)
		}
		chunks++
	}
	if err := sc.Err(); err != nil {
		return chunks, err
	}
	if !done {
		return chunks, fmt.Errorf("stream ended without [DONE] after %d chunks", chunks)
	}
	return chunks, nil
}

func (c *client) maasStream(ctx context.Context, tenant, model string, n uint64) (int, int, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", c.base+"/v1/chat/completions", bytes.NewReader(chatBody(model, true, n)))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+benchdata.APIKey(c.seed, tenant))
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		return 0, resp.StatusCode, fmt.Errorf("status %d: %.200s", resp.StatusCode, b.String())
	}
	chunks, err := readStream(resp)
	return chunks, 200, err
}

// kitState is the client state of the kit scenarios.
type kitState struct {
	maasTenants int
	ss          benchdata.SaaSSize
	orgs        []string // org id of owner i
	invCur      atomic.Int64
	once        sync.Once
}

// prefetchOrgs resolves org ids (random at seed time) through each owner's
// GET /v1/orgs, once per process.
func (c *client) prefetchOrgs() {
	k := c.kits
	k.once.Do(func() {
		k.orgs = make([]string, k.ss.Orgs)
		jobs := make(chan int)
		var wg sync.WaitGroup
		var failed atomic.Int64
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					st, b, _, err := c.do(context.Background(), "GET", c.base+"/v1/orgs", -1, nil, c.session(i, false))
					var out struct {
						Orgs []struct {
							ID   string `json:"id"`
							Role string `json:"role"`
						} `json:"orgs"`
					}
					if err != nil || st != 200 || json.Unmarshal(b, &out) != nil {
						failed.Add(1)
						continue
					}
					for _, o := range out.Orgs {
						if o.Role == "owner" {
							k.orgs[i] = o.ID
						}
					}
				}
			}()
		}
		for i := range k.ss.Orgs {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
		if n := failed.Load(); n > 0 {
			log.Fatalf("prefetch orgs: %d owners failed (is the saas dataset seeded and the server up?)", n)
		}
	})
}

// runKits executes a kit-scenario op; ok=false when op is not one of them.
func (c *client) runKits(ctx context.Context, op string, r *rand.Rand) (outcome, bool) {
	k := c.kits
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
	mt := benchdata.MaasTenant(r.IntN(k.maasTenants))
	switch op {
	case "maas_models":
		st, b, _, err = c.do(ctx, "GET", c.base+"/v1/models", -1, nil, c.key(mt))
	case "maas_chat":
		var h http.Header
		st, b, h, err = c.do(ctx, "POST", c.base+"/v1/chat/completions", -1, chatBody(benchdata.MaasChatModel, false, r.Uint64()), c.key(mt))
		if err == nil && st == 200 && (h.Get("X-Usage-Id") == "" || !bytes.Contains(b, []byte(`"usage"`))) {
			st, b = 599, []byte(`{"error":{"code":"bench_missing_usage"}}`)
		}
	case "maas_stream":
		_, s, e := c.maasStream(ctx, mt, benchdata.MaasStreamModel, r.Uint64())
		switch {
		case e == nil:
			st = 200
		case s == 0:
			err = e
		case s == 200: // accepted, but the stream did not end with [DONE] or carried an error event
			st, b, o.errMsg = 598, []byte(`{"error":{"code":"bench_stream_incomplete"}}`), e.Error()
		default:
			st, b = s, []byte(e.Error())
		}
	case "saas_entitlements", "saas_members", "saas_subscription":
		i := r.IntN(k.ss.Orgs)
		u := i
		if m := r.IntN(1 + benchdata.SaaSSeedMembers); m > 0 {
			u = k.ss.Member(i, m-1)
		}
		path := map[string]string{"saas_entitlements": "/entitlements", "saas_members": "/members", "saas_subscription": "/subscription"}[op]
		st, b, _, err = c.do(ctx, "GET", c.base+"/v1/orgs/"+k.orgs[i]+path, -1, nil, c.session(u, false))
	case "saas_invite_accept":
		i, u := k.ss.Invitee(k.invCur.Add(1) - 1)
		body := fmt.Appendf(nil, `{"email":%q,"role":"member"}`, benchdata.UserEmail(u))
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/orgs/"+k.orgs[i]+"/invites", -1, body, c.session(i, true))
		if err != nil || st != 201 {
			o.op = "saas_invite_accept:invite"
			return finish()
		}
		tok := idOf(b, "token")
		st, b, _, err = c.do(ctx, "POST", c.base+"/v1/orgs/invites/accept", -1, fmt.Appendf(nil, `{"token":%q}`, tok), c.session(u, true))
	case "saas_role":
		i := r.IntN(k.ss.Orgs)
		role := []string{"member", "admin"}[r.IntN(2)]
		target := benchdata.UserID(k.ss.Member(i, r.IntN(benchdata.SaaSSeedMembers)))
		st, b, _, err = c.do(ctx, "PATCH", c.base+"/v1/orgs/"+k.orgs[i]+"/members/"+target, -1, fmt.Appendf(nil, `{"role":%q}`, role), c.session(i, true))
	default:
		return outcome{}, false
	}
	return finish()
}

// --- concurrent long streams (memory) -------------------------------------

// StreamsResult is the concurrent-stream run (gsload -scenario maas_streams).
type StreamsResult struct {
	Label       string           `json:"label"`
	Scenario    string           `json:"scenario"`
	Desc        string           `json:"description"`
	Budget      string           `json:"budget"`
	Target      int              `json:"target_streams"`
	Started     int64            `json:"started"`
	Completed   int64            `json:"completed_ok"`
	Errors      map[string]int64 `json:"errors"`
	MaxOpen     int64            `json:"max_open"`
	Duration    hist.Summary     `json:"stream_duration"`
	UpstreamMs  float64          `json:"upstream_configured_ms"`
	WallS       float64          `json:"wall_s"`
	Server      *ServerSample    `json:"server,omitempty"`
	RSSBudgetMi float64          `json:"rss_budget_mib"`
	Pass        bool             `json:"pass_local"`
	FailReasons []string         `json:"fail_reasons,omitempty"`
}

// runMaasStreams opens f.conns concurrent long streams (model bench-long) at
// f.connRate per second and reads each to the end, sampling server RSS.
func runMaasStreams(f flags) *StreamsResult {
	c := newClient(f)
	c.hc = &http.Client{Transport: newTransport()} // streams outlive the default 15 s client timeout; ctx bounds each
	up := float64(f.longChunks) * float64(f.longInterval) / float64(time.Millisecond)
	res := &StreamsResult{Label: f.label, Scenario: "maas_streams", Target: f.conns, Errors: map[string]int64{}, UpstreamMs: up, RSSBudgetMi: 256,
		Desc: fmt.Sprintf("%d concurrent stream=true calls of model %s (%d chunks x %dms), opened at %.0f/s; all must finish with [DONE]",
			f.conns, benchdata.MaasLongModel, f.longChunks, f.longInterval.Milliseconds(), f.connRate),
		Budget: "全部完成、0 错误；服务端 RSS 峰值 <= 256 MiB（PRD §13 稳态应用 RSS，用作该负载的判定）"}
	sp := startSampler(f.pid)
	h := hist.New()
	var mu sync.Mutex
	var open, maxOpen, started, ok atomic.Int64
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := range f.conns {
		at := t0.Add(time.Duration(float64(i) * float64(time.Second) / f.connRate))
		time.Sleep(time.Until(at))
		wg.Add(1)
		started.Add(1)
		go func(i int) {
			defer wg.Done()
			if n := open.Add(1); n > maxOpen.Load() {
				maxOpen.Store(n)
			}
			defer open.Add(-1)
			s := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(up)*time.Millisecond+2*time.Minute)
			defer cancel()
			_, st, err := c.maasStream(ctx, benchdata.MaasTenant(i%c.kits.maasTenants), benchdata.MaasLongModel, uint64(i))
			if err != nil {
				kind := "transport"
				if st != 0 {
					kind = fmt.Sprintf("status_%d", st)
				}
				if st == 200 {
					kind = "incomplete_stream"
				}
				mu.Lock()
				res.Errors[kind]++
				mu.Unlock()
				return
			}
			ok.Add(1)
			h.Record(time.Since(s))
		}(i)
	}
	wg.Wait()
	res.WallS = time.Since(t0).Seconds()
	res.Server = sp.finish()
	res.Started, res.Completed, res.MaxOpen, res.Duration = started.Load(), ok.Load(), maxOpen.Load(), h.Summary()
	res.Pass = res.Completed == int64(f.conns)
	if !res.Pass {
		res.FailReasons = append(res.FailReasons, fmt.Sprintf("%d of %d streams completed", res.Completed, f.conns))
	}
	if res.Server != nil && float64(res.Server.RSSMaxKiB)/1024 > res.RSSBudgetMi {
		res.Pass = false
		res.FailReasons = append(res.FailReasons, fmt.Sprintf("server RSS max %.0f MiB > %.0f MiB", float64(res.Server.RSSMaxKiB)/1024, res.RSSBudgetMi))
	}
	log.Printf("maas_streams: %d/%d completed, max open %d, duration p50=%.0f p99=%.0f ms (upstream %.0f), errors %v",
		res.Completed, f.conns, res.MaxOpen, res.Duration.P50, res.Duration.P99, up, res.Errors)
	return res
}
