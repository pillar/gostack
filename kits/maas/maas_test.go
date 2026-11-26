package maas_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pillar/gostack/adapters/pgtest"
	"github.com/pillar/gostack/adapters/sqlite"
	"github.com/pillar/gostack/adapters/store"
	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/core/httpx"
	"github.com/pillar/gostack/kits/maas"
	"github.com/pillar/gostack/modules/billing"
)

const upstreamKey = "sk-upstream-SECRET-value-123"

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// upstream is a fake OpenAI-compatible server; behaviour is chosen by the
// upstream model name.
type upstream struct {
	mu       sync.Mutex
	headers  []http.Header
	bodies   []map[string]any
	block    chan struct{}
	received chan struct{}
}

func (u *upstream) last() (http.Header, map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.headers[len(u.headers)-1], u.bodies[len(u.bodies)-1]
}

func (u *upstream) count() int { u.mu.Lock(); defer u.mu.Unlock(); return len(u.bodies) }

func chunk(content string) string {
	b, _ := json.Marshal(map[string]any{"id": "c1", "object": "chat.completion.chunk", "model": "upstream-name",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": content}}}})
	return "data: " + string(b) + "\n\n"
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	u.mu.Lock()
	u.headers = append(u.headers, r.Header.Clone())
	u.bodies = append(u.bodies, body)
	u.mu.Unlock()
	model, _ := body["model"].(string)
	stream, _ := body["stream"].(bool)
	fl := w.(http.Flusher)
	usage := map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
	switch model {
	case "up-fail":
		w.WriteHeader(500)
		io.WriteString(w, `{"error":{"message":"boom"}}`)
		return
	case "up-leak":
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"Incorrect API key provided: `+upstreamKey+`"}}`)
		return
	case "up-slow":
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		return
	case "up-block":
		u.received <- struct{}{}
		select {
		case <-u.block:
		case <-r.Context().Done():
			return
		}
	case "up-embed":
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "model": "up-embed", "data": []any{map[string]any{"embedding": []float64{0.1}}},
			"usage": map[string]any{"prompt_tokens": 7, "total_tokens": 7}})
		return
	case "up-huge":
		usage = map[string]any{"prompt_tokens": 1_000_000_000, "completion_tokens": 5}
	case "up-nousage":
		usage = nil
	case "up-200err": // 200 with an error object, also for stream requests
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"error":{"message":"overloaded `+upstreamKey+`","type":"server_error"}}`)
		return
	case "up-headers": // accepts the stream, then produces nothing until the client leaves
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl.Flush()
		<-r.Context().Done()
		return
	case "up-nochoices": // a usage chunk without a choices key
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk("Hi"))
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"x","usage":{"prompt_tokens":10,"completion_tokens":5}}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		return
	case "up-bigline": // one chunk, then a line above the stream line cap
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk("abcdefgh"))
		io.WriteString(w, chunk(strings.Repeat("x", 10<<10)))
		io.WriteString(w, "data: [DONE]\n\n")
		return
	case "up-big":
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"`+strings.Repeat("x", 8<<10)+`"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		return
	case "up-pretty": // formatting and a nested "model" key must survive the model rewrite
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{\n  \"id\" : \"x\",\n  \"choices\" : [ {\"message\": {\"content\": \"Hello!\", \"model\": \"nested\"}} ],\n  \"model\" :  \"upstream-name\" ,\n  \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 5}\n}\n")
		return
	}
	if model == "up-cut" {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk("abcdefgh"))
		fl.Flush()
		<-r.Context().Done()
		return
	}
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, s := range []string{"Hel", "lo", "!"} {
			io.WriteString(w, chunk(s))
			fl.Flush()
		}
		if usage != nil {
			b, _ := json.Marshal(map[string]any{"id": "c1", "object": "chat.completion.chunk", "model": "upstream-name", "choices": []any{}, "usage": usage})
			io.WriteString(w, "data: "+string(b)+"\n\n")
		}
		io.WriteString(w, "data: [DONE]\n\n")
		return
	}
	resp := map[string]any{"id": "x", "object": "chat.completion", "model": "upstream-name",
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "Hello!"}, "finish_reason": "stop"}}}
	if usage != nil {
		resp["usage"] = usage
	}
	json.NewEncoder(w).Encode(resp)
}

type env struct {
	k   *maas.Kit
	b   *billing.Service
	fl  *faultyLedger
	up  *upstream
	srv *httptest.Server
	log *lockedBuf
	t   *testing.T
}

func model(id, up string, mut ...func(*config.MaasModel)) config.MaasModel {
	m := config.MaasModel{ID: id, UpstreamModel: up, APIKeyRef: "env:MAAS_TEST_UPSTREAM_KEY", Currency: "USD",
		InputPricePerMTok: 1_000_000, OutputPricePerMTok: 2_000_000, DefaultMaxOutputTokens: 50, MaxOutputTokens: 100}
	for _, f := range mut {
		f(&m)
	}
	return m
}

func newEnv(t *testing.T, mut func(*config.MaasConfig)) *env {
	t.Helper()
	t.Setenv("MAAS_TEST_UPSTREAM_KEY", upstreamKey)
	o := sqlite.Options{Path: filepath.Join(t.TempDir(), "app.db"), ReadConnections: 4, Synchronous: "FULL",
		BusyTimeout: time.Second, WALAutocheckpoint: 1000, WriteQueue: 256}
	db := pgtest.Open(t, o)
	up := &upstream{block: make(chan struct{}), received: make(chan struct{}, 8)}
	usrv := httptest.NewServer(up)
	t.Cleanup(usrv.Close)
	base := usrv.URL + "/v1"
	cfg := config.Defaults().Maas
	cfg.Models = []config.MaasModel{
		model("gpt", "up-ok"), model("nousage", "up-nousage"), model("fail", "up-fail"), model("slow", "up-slow"),
		model("leak", "up-leak"), model("cut", "up-cut"), model("block", "up-block"), model("huge", "up-huge"),
		model("embed", "up-embed", func(m *config.MaasModel) { m.Kind = "embeddings"; m.MaxOutputTokens, m.DefaultMaxOutputTokens = 0, 0 }),
		model("off", "up-ok", func(m *config.MaasModel) { m.Disabled = true }),
		model("free", "up-ok", func(m *config.MaasModel) { m.InputPricePerMTok, m.OutputPricePerMTok = 0, 0 }),
		model("err200", "up-200err"), model("headers", "up-headers"), model("nochoices", "up-nochoices"),
		model("bigline", "up-bigline"), model("big", "up-big"), model("pretty", "up-pretty"),
		model("vision", "up-ok", func(m *config.MaasModel) { m.AllowNonTextInput = true }),
	}
	for i := range cfg.Models {
		cfg.Models[i].BaseURL = base
	}
	if mut != nil {
		mut(&cfg)
	}
	lb := &lockedBuf{}
	b := &billing.Service{DB: db}
	fl := &faultyLedger{Service: b}
	k := &maas.Kit{DB: db, Billing: fl, Keys: auth.APIKeys{DB: db}, Log: slog.New(slog.NewTextHandler(lb, nil))}
	k.Init(cfg)
	srv := httptest.NewServer(httpx.WithRequestID()(k.Handler()))
	t.Cleanup(srv.Close)
	return &env{k: k, b: b, fl: fl, up: up, srv: srv, log: lb, t: t}
}

// faultyLedger injects billing failures: settleFails transient errors
// (store overload; -1 = always) and an optional gate Reserve waits on.
type faultyLedger struct {
	*billing.Service
	mu             sync.Mutex
	settleFails    int
	settleCalls    int
	reserveGate    chan struct{}
	reserveEntered chan struct{}
}

func (f *faultyLedger) Settle(ctx context.Context, tenant, key, id string, actual int64, note string) (billing.Result, error) {
	f.mu.Lock()
	f.settleCalls++
	fail := f.settleFails != 0
	if f.settleFails > 0 {
		f.settleFails--
	}
	f.mu.Unlock()
	if fail {
		return billing.Result{}, store.ErrOverloaded
	}
	return f.Service.Settle(ctx, tenant, key, id, actual, note)
}

func (f *faultyLedger) Reserve(ctx context.Context, tenant, key, acct string, amount int64, ttl time.Duration, note string) (billing.Result, error) {
	if f.reserveGate != nil {
		f.reserveEntered <- struct{}{}
		<-f.reserveGate
	}
	return f.Service.Reserve(ctx, tenant, key, acct, amount, ttl, note)
}

func (e *env) key(tenant string, scopes ...string) string {
	e.t.Helper()
	if len(scopes) == 0 {
		scopes = []string{"maas"}
	}
	_, s, err := e.k.Keys.Create(context.Background(), tenant, "k", scopes, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) fund(tenant string, amount int64) {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.b.CreateAccount(ctx, tenant, "create-"+tenant, maas.AccountID("USD"), "USD"); err != nil {
		e.t.Fatal(err)
	}
	if amount > 0 {
		if _, err := e.b.Credit(ctx, tenant, "credit-"+tenant, maas.AccountID("USD"), amount, "top up"); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) account(tenant string) billing.Account {
	e.t.Helper()
	a, err := e.b.GetAccount(context.Background(), tenant, maas.AccountID("USD"))
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) reconcile(tenant string) {
	e.t.Helper()
	ms, err := e.b.Reconcile(context.Background(), tenant)
	if err != nil || len(ms) != 0 {
		e.t.Fatalf("reconcile: %v %+v", err, ms)
	}
}

type resp struct {
	status int
	hdr    http.Header
	body   []byte
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("decode %q: %v", r.body, err)
	}
	return m
}

func (r resp) code(t *testing.T) string {
	t.Helper()
	e, _ := r.json(t)["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func (e *env) do(method, path, key, body string, hdr ...string) resp {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

func chatBody(model string, extra string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"hi there"}]` + extra + `}`
}

func (e *env) usage(tenant, id string) maas.UsageRecord {
	e.t.Helper()
	u, err := e.k.Get(context.Background(), tenant, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

func (e *env) waitFinal(tenant, id string) maas.UsageRecord {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if u := e.usage(tenant, id); u.Status != maas.StatusPending {
			return u
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatal("usage row stayed pending")
	return maas.UsageRecord{}
}

func TestCost(t *testing.T) {
	for _, c := range []struct{ in, out, pi, po, want int64 }{
		{10, 5, 1_000_000, 2_000_000, 20},
		{1, 0, 1, 0, 1}, // rounds up
		{0, 0, 5, 5, 0},
		{1 << 40, 1 << 40, config.MaasMaxPricePerMTok, config.MaasMaxPricePerMTok, billing.MaxAmount},
	} {
		if got := maas.Cost(c.in, c.out, c.pi, c.po); got != c.want {
			t.Errorf("Cost(%v) = %d want %d", c, got, c.want)
		}
	}
}

// Non-streaming chat: exact usage is settled, the ledger reconciles, the
// upstream gets only the gateway's credential and a clamped max_tokens.
func TestChatNonStreamExactBilling(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", `,"max_tokens":1000`), "Cookie", "sid=1", "X-Custom", "v", "Connection", "keep-alive, X-Custom")
	if r.status != 200 {
		t.Fatalf("status %d %s", r.status, r.body)
	}
	m := r.json(t)
	if m["model"] != "gpt" {
		t.Fatalf("model not rewritten to public id: %v", m["model"])
	}
	h, body := e.up.last()
	if h.Get("Authorization") != "Bearer "+upstreamKey {
		t.Fatalf("upstream authorization %q", h.Get("Authorization"))
	}
	if h.Get("Cookie") != "" || h.Get("X-Custom") != "" || strings.Contains(fmt.Sprint(h), key) {
		t.Fatalf("client headers forwarded: %v", h)
	}
	if body["max_tokens"] != float64(100) || body["model"] != "up-ok" {
		t.Fatalf("upstream body %v", body)
	}
	id := r.hdr.Get("X-Usage-Id")
	u := e.usage("A", id)
	if u.Status != maas.StatusSucceeded || u.InputTokens != 10 || u.OutputTokens != 5 || u.Cost != 20 || u.Estimated || u.Capped ||
		u.BillingState != maas.BillingSettled || u.UpstreamStatus != 200 || u.InputPrice != 1_000_000 || u.OutputPrice != 2_000_000 {
		t.Fatalf("usage %+v", u)
	}
	a := e.account("A")
	if a.Available != 100000-20 || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	e.reconcile("A")
}

func readSSE(t *testing.T, body io.Reader) (events []string) {
	t.Helper()
	sc := bufio.NewScanner(body)
	for sc.Scan() {
		if l := sc.Text(); strings.HasPrefix(l, "data: ") {
			events = append(events, strings.TrimPrefix(l, "data: "))
		}
	}
	return events
}

func TestChatStreamExactBilling(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	for _, wantUsage := range []bool{false, true} {
		extra := `,"stream":true`
		if wantUsage {
			extra += `,"stream_options":{"include_usage":true}`
		}
		r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", extra))
		if r.status != 200 || !strings.HasPrefix(r.hdr.Get("Content-Type"), "text/event-stream") {
			t.Fatalf("status %d %s", r.status, r.body)
		}
		ev := readSSE(t, bytes.NewReader(r.body))
		var text strings.Builder
		sawUsage := false
		for _, s := range ev[:len(ev)-1] {
			var c struct {
				Model   string
				Choices []struct{ Delta struct{ Content string } }
				Usage   map[string]any
			}
			if err := json.Unmarshal([]byte(s), &c); err != nil {
				t.Fatal(err)
			}
			if c.Model != "gpt" {
				t.Fatalf("chunk model %q", c.Model)
			}
			for _, ch := range c.Choices {
				text.WriteString(ch.Delta.Content)
			}
			sawUsage = sawUsage || c.Usage != nil
		}
		if text.String() != "Hello!" || ev[len(ev)-1] != "[DONE]" || sawUsage != wantUsage {
			t.Fatalf("stream text %q last %q usage %v (want %v)", text.String(), ev[len(ev)-1], sawUsage, wantUsage)
		}
		_, body := e.up.last()
		if so, _ := body["stream_options"].(map[string]any); so["include_usage"] != true {
			t.Fatalf("include_usage not forced: %v", body)
		}
		u := e.usage("A", r.hdr.Get("X-Usage-Id"))
		if u.Status != maas.StatusSucceeded || !u.Stream || u.Cost != 20 || u.Estimated {
			t.Fatalf("usage %+v", u)
		}
	}
	if a := e.account("A"); a.Available != 100000-40 || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	e.reconcile("A")
}

func TestInsufficientBalanceAndMissingAccount(t *testing.T) {
	e := newEnv(t, nil)
	key := e.key("A")
	r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", ""))
	if r.status != 402 || r.code(t) != "billing_account_missing" {
		t.Fatalf("no account: %d %s", r.status, r.body)
	}
	e.fund("A", 10)
	r = e.do("POST", "/v1/chat/completions", key, chatBody("gpt", ""))
	if r.status != 402 || r.code(t) != "insufficient_balance" || r.json(t)["error"].(map[string]any)["type"] != "insufficient_quota" {
		t.Fatalf("insufficient: %d %s", r.status, r.body)
	}
	if e.up.count() != 0 {
		t.Fatal("upstream called without funds")
	}
	if a := e.account("A"); a.Available != 10 || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	// A free model needs no account balance.
	if r := e.do("POST", "/v1/chat/completions", key, chatBody("free", "")); r.status != 200 {
		t.Fatalf("free model: %d %s", r.status, r.body)
	}
	e.reconcile("A")
}

func TestUpstreamFailureReleases(t *testing.T) {
	e := newEnv(t, func(c *config.MaasConfig) { c.UpstreamTimeout = 300 * time.Millisecond })
	e.fund("A", 100000)
	key := e.key("A")
	for _, c := range []struct {
		model, code string
		status      int
	}{{"fail", "upstream_error", 502}, {"slow", "upstream_timeout", 504}} {
		r := e.do("POST", "/v1/chat/completions", key, chatBody(c.model, ""))
		if r.status != c.status || r.code(t) != c.code {
			t.Fatalf("%s: %d %s", c.model, r.status, r.body)
		}
		rows, _, err := e.k.Usage(context.Background(), "A", maas.Filter{Model: c.model})
		if err != nil || len(rows) != 1 {
			t.Fatalf("%s rows %v %v", c.model, rows, err)
		}
		if u := rows[0]; u.Status != maas.StatusFailed || u.Cost != 0 || u.BillingState != maas.BillingReleased || u.Reserved == 0 {
			t.Fatalf("%s usage %+v", c.model, u)
		}
	}
	if a := e.account("A"); a.Available != 100000 || a.Reserved != 0 {
		t.Fatalf("charged on failure: %+v", a)
	}
	e.reconcile("A")
}

func TestMissingUsageEstimated(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	body := chatBody("nousage", "")
	r := e.do("POST", "/v1/chat/completions", key, body)
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	in := int64((len(body) + 3) / 4)
	u := e.usage("A", r.hdr.Get("X-Usage-Id"))
	// "Hello!" = 6 bytes -> 2 output tokens.
	if !u.Estimated || u.Status != maas.StatusSucceeded || u.InputTokens != in || u.OutputTokens != 2 || u.Cost != in+4 {
		t.Fatalf("usage %+v (in %d)", u, in)
	}
	sbody := chatBody("nousage", `,"stream":true`)
	r = e.do("POST", "/v1/chat/completions", key, sbody)
	u = e.usage("A", r.hdr.Get("X-Usage-Id"))
	sin := int64((len(sbody) + 3) / 4)
	if !u.Estimated || u.Status != maas.StatusSucceeded || u.InputTokens != sin || u.OutputTokens != 2 {
		t.Fatalf("stream usage %+v", u)
	}
	if a := e.account("A"); a.Available != 100000-(in+4)-(sin+4) || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	e.reconcile("A")
}

func TestClientDisconnectMidStream(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	body := chatBody("cut", `,"stream":true`)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	id := res.Header.Get("X-Usage-Id")
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, "abcdefgh") {
		t.Fatalf("first chunk %q %v", line, err)
	}
	cancel()
	res.Body.Close()
	u := e.waitFinal("A", id)
	in := int64((len(body) + 3) / 4)
	if u.Status != maas.StatusInterrupted || !u.Estimated || u.ErrorCode != "client_closed" || u.OutputTokens != 2 || u.Cost != in+4 ||
		u.BillingState != maas.BillingSettled {
		t.Fatalf("usage %+v", u)
	}
	if a := e.account("A"); a.Available != 100000-(in+4) || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	e.reconcile("A")
}

func TestCappedAtReservation(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	r := e.do("POST", "/v1/chat/completions", e.key("A"), chatBody("huge", ""))
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	u := e.usage("A", r.hdr.Get("X-Usage-Id"))
	if !u.Capped || u.Cost != u.Reserved || u.InputTokens != 1_000_000_000 {
		t.Fatalf("usage %+v", u)
	}
	e.reconcile("A")
}

func TestEmbeddings(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	r := e.do("POST", "/v1/embeddings", key, `{"model":"embed","input":"hello"}`)
	if r.status != 200 || r.json(t)["model"] != "embed" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if u := e.usage("A", r.hdr.Get("X-Usage-Id")); u.Cost != 7 || u.InputTokens != 7 || u.OutputTokens != 0 || u.Kind != "embeddings" {
		t.Fatalf("usage %+v", u)
	}
	if r := e.do("POST", "/v1/chat/completions", key, chatBody("embed", "")); r.status != 404 || r.code(t) != "model_not_found" {
		t.Fatalf("embeddings model on chat: %d %s", r.status, r.body)
	}
	e.reconcile("A")
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t, func(c *config.MaasConfig) { c.RatePerMinute = 2 })
	e.fund("A", 100000)
	key := e.key("A")
	for i := 0; i < 2; i++ {
		if r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", "")); r.status != 200 {
			t.Fatalf("%d %s", r.status, r.body)
		}
	}
	r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", ""))
	if r.status != 429 || r.code(t) != "rate_limited" || r.hdr.Get("Retry-After") == "" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	// Another key has its own budget.
	if r := e.do("POST", "/v1/chat/completions", e.key("A"), chatBody("gpt", "")); r.status != 200 {
		t.Fatalf("second key: %d", r.status)
	}
}

func TestConcurrencyCap(t *testing.T) {
	e := newEnv(t, func(c *config.MaasConfig) { c.MaxConcurrentPerTenant = 1 })
	e.fund("A", 100000)
	e.fund("B", 100000)
	key := e.key("A")
	done := make(chan resp, 1)
	go func() { done <- e.do("POST", "/v1/chat/completions", key, chatBody("block", "")) }()
	<-e.up.received
	r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", ""))
	if r.status != 429 || r.code(t) != "concurrency_limit_exceeded" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/chat/completions", e.key("B"), chatBody("gpt", "")); r.status != 200 {
		t.Fatalf("other tenant blocked: %d", r.status)
	}
	close(e.up.block)
	if r := <-done; r.status != 200 {
		t.Fatalf("blocked request: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", "")); r.status != 200 {
		t.Fatalf("slot not released: %d", r.status)
	}
}

func TestTenantIsolationAndUsageAPI(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	e.fund("B", 100000)
	ka, kb := e.key("A"), e.key("B")
	var ids []string
	for i := 0; i < 3; i++ {
		r := e.do("POST", "/v1/chat/completions", ka, chatBody("gpt", ""))
		ids = append(ids, r.hdr.Get("X-Usage-Id"))
	}
	e.do("POST", "/v1/embeddings", ka, `{"model":"embed","input":"x"}`)
	r := e.do("GET", "/v1/maas/usage", kb, "")
	if r.status != 200 || len(r.json(t)["usage"].([]any)) != 0 {
		t.Fatalf("B sees usage: %s", r.body)
	}
	if r := e.do("GET", "/v1/maas/usage?before="+ids[0], kb, ""); r.status != 400 {
		t.Fatalf("B used A's cursor: %d", r.status)
	}
	r = e.do("GET", "/v1/maas/usage?model=gpt&limit=2", ka, "")
	page := r.json(t)
	if len(page["usage"].([]any)) != 2 || page["next_before"] == "" {
		t.Fatalf("page 1 %s", r.body)
	}
	r = e.do("GET", "/v1/maas/usage?model=gpt&limit=2&before="+page["next_before"].(string), ka, "")
	if n := len(r.json(t)["usage"].([]any)); n != 1 {
		t.Fatalf("page 2 has %d rows: %s", n, r.body)
	}
	r = e.do("GET", "/v1/maas/usage/summary", ka, "")
	days := r.json(t)["days"].([]any)
	if r.status != 200 || len(days) != 2 {
		t.Fatalf("summary %s", r.body)
	}
	for _, d := range days {
		d := d.(map[string]any)
		switch d["model"] {
		case "gpt":
			if d["requests"] != float64(3) || d["cost"] != float64(60) || d["input_tokens"] != float64(30) {
				t.Fatalf("gpt summary %v", d)
			}
		case "embed":
			if d["cost"] != float64(7) {
				t.Fatalf("embed summary %v", d)
			}
		}
	}
	if r := e.do("GET", "/v1/maas/usage/summary", kb, ""); len(r.json(t)["days"].([]any)) != 0 {
		t.Fatalf("B summary %s", r.body)
	}
}

func TestModelsAndValidation(t *testing.T) {
	e := newEnv(t, func(c *config.MaasConfig) { c.MaxRequestBytes = 2048 })
	e.fund("A", 100000)
	key := e.key("A")
	r := e.do("GET", "/v1/models", key, "")
	var list struct {
		Object string
		Data   []maas.ModelInfo
	}
	_ = json.Unmarshal(r.body, &list)
	if list.Object != "list" || len(list.Data) != 17 {
		t.Fatalf("models %s", r.body)
	}
	for _, m := range list.Data {
		if m.ID == "off" {
			t.Fatal("disabled model listed")
		}
		if m.ID == "gpt" && (m.Pricing.InputPerMTok != 1_000_000 || m.Pricing.BillingAccount != "maas-USD" || m.MaxOutputTokens != 100) {
			t.Fatalf("gpt %+v", m)
		}
	}
	for name, c := range map[string]struct {
		body, code string
		status     int
	}{
		"unknown":     {chatBody("nope", ""), "model_not_found", 404},
		"disabled":    {chatBody("off", ""), "model_not_found", 404},
		"n>1":         {chatBody("gpt", `,"n":2`), "invalid_request", 400},
		"bad max":     {chatBody("gpt", `,"max_tokens":-1`), "invalid_request", 400},
		"no messages": {`{"model":"gpt"}`, "invalid_request", 400},
		"not json":    {`[1]`, "invalid_request", 400},
		"too large":   {chatBody("gpt", `,"user":"`+strings.Repeat("x", 4096)+`"`), "payload_too_large", 413},
	} {
		r := e.do("POST", "/v1/chat/completions", key, c.body)
		if r.status != c.status || r.code(t) != c.code {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if e.up.count() != 0 {
		t.Fatal("invalid requests reached the upstream")
	}
	if a := e.account("A"); a.Reserved != 0 || a.Available != 100000 {
		t.Fatalf("account %+v", a)
	}
}

func TestAuth(t *testing.T) {
	e := newEnv(t, nil)
	if r := e.do("GET", "/v1/models", "", ""); r.status != 401 || r.json(t)["error"].(map[string]any)["type"] != "authentication_error" {
		t.Fatalf("no key: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/chat/completions", e.key("A", "billing"), chatBody("gpt", "")); r.status != 403 {
		t.Fatalf("wrong scope: %d", r.status)
	}
	if r := e.do("GET", "/v1/maas/nope", e.key("A"), ""); r.status != 404 || r.code(t) != "not_found" {
		t.Fatalf("unknown route: %d %s", r.status, r.body)
	}
}

func TestSecretRedaction(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	r := e.do("POST", "/v1/chat/completions", e.key("A"), chatBody("leak", ""))
	if r.status != 400 || r.code(t) != "upstream_invalid_request" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if strings.Contains(string(r.body), upstreamKey) || !strings.Contains(string(r.body), "[REDACTED]") {
		t.Fatalf("secret leaked or not redacted: %s", r.body)
	}
	rows, _, _ := e.k.Usage(context.Background(), "A", maas.Filter{})
	b, _ := json.Marshal(rows)
	if strings.Contains(string(b), upstreamKey) || strings.Contains(e.log.String(), upstreamKey) {
		t.Fatal("secret in usage rows or logs")
	}
	// An unresolvable credential is a gateway error and is not charged.
	t.Setenv("MAAS_TEST_UPSTREAM_KEY", "")
	if r := e.do("POST", "/v1/chat/completions", e.key("A"), chatBody("gpt", "")); r.status != 502 || r.code(t) != "upstream_error" {
		t.Fatalf("missing credential: %d %s", r.status, r.body)
	}
	if a := e.account("A"); a.Available != 100000 || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
}

func TestMaintainAbandonsStalePendingAndRowsAreImmutable(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	r := e.do("POST", "/v1/chat/completions", e.key("A"), chatBody("gpt", ""))
	done := r.hdr.Get("X-Usage-Id")
	ctx := context.Background()
	old := time.Now().Add(-time.Hour).UnixMilli()
	if err := e.k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO maas_usage(tenant_id,id,key_id,request_id,model,upstream_model,kind,status,currency,input_price,output_price,billing_state,created_at)
			VALUES('A','use_stale','k','r','gpt','up-ok','chat','pending','USD',1,1,'reserved',?)`, old)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.k.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if u := e.usage("A", "use_stale"); u.Status != maas.StatusAbandoned {
		t.Fatalf("stale row %+v", u)
	}
	if u := e.usage("A", done); u.Status != maas.StatusSucceeded {
		t.Fatalf("finished row touched: %+v", u)
	}
	for _, q := range []string{`UPDATE maas_usage SET cost=0 WHERE tenant_id='A' AND id='` + done + `'`, `DELETE FROM maas_usage WHERE tenant_id='A'`} {
		if err := e.k.DB.WriteTx(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q); return err }); err == nil {
			t.Fatalf("%s: allowed", q)
		}
	}
}

func TestReloadModels(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	cfg := e.k.Config()
	cfg.Models = slices.Clone(cfg.Models[:1])
	cfg.Models[0].ID = "renamed"
	e.k.SetConfig(cfg)
	if r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", "")); r.status != 404 {
		t.Fatalf("old model still served: %d", r.status)
	}
	if r := e.do("POST", "/v1/chat/completions", key, chatBody("renamed", "")); r.status != 200 {
		t.Fatalf("new model: %d %s", r.status, r.body)
	}
}
