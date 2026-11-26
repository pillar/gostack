package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/kits/agent"
	"github.com/pillar/gostack/kits/saas"
	"github.com/pillar/gostack/modules/jobs"
)

// kits: [agent, web] wires both kits: hook workflows are registered, routes
// are mounted, and the worker executes agent runs and web jobs.
func TestAgentAndWebKitsWired(t *testing.T) {
	c := testConfig(t)
	c.Kits = []string{"agent", "web"}
	c.Billing.Enabled = true
	a := newTestApp(t, c)
	if a.Agent == nil || a.Web == nil || a.Game != nil {
		t.Fatalf("kits not built: agent=%v web=%v game=%v", a.Agent != nil, a.Web != nil, a.Game != nil)
	}
	hooks := Hooks{Workflows: map[string]agent.Workflow{"echo": {Func: func(ctx context.Context, r *agent.Run) error {
		out, err := r.Step(ctx, "echo", func(context.Context) (agent.Output, error) { return agent.Output{Data: r.Input()}, nil })
		if err != nil {
			return err
		}
		return r.SetOutput(json.RawMessage(out))
	}}}}
	srv := httptest.NewServer(a.Handler(hooks))
	defer srv.Close()
	ctx := context.Background()
	_, key, err := (auth.APIKeys{DB: a.DB}).Create(ctx, "default", "k", []string{"agent", "web"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, body string) map[string]any {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(res.Body).Decode(&m)
		if res.StatusCode != 201 && res.StatusCode != 200 {
			t.Fatalf("%s: %d %v", path, res.StatusCode, m)
		}
		return m
	}
	run := post("/v1/agent/runs", `{"workflow":"echo","input":{"x":1}}`)
	post("/v1/web/sites", `{"id":"s","name":"S","base_url":"https://s.example.com"}`)
	page := post("/v1/web/sites/s/pages", `{"slug":"later","title":"Later"}`)
	post("/v1/web/pages/"+page["id"].(string)+"/publish", `{"at":`+jsonInt(time.Now().Add(300*time.Millisecond).UnixMilli())+`}`)

	wctx, cancel := context.WithCancel(ctx)
	w := &jobs.Worker{Queue: a.Jobs, Handlers: a.kitJobHandlers(), Workers: 1, Poll: 20 * time.Millisecond, Lease: c.Queue.Lease, Log: a.Log}
	done := make(chan struct{})
	go func() { w.Run(wctx); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r, err := a.Agent.Get(ctx, "default", run["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		p, err := a.Web.GetPage(ctx, "default", page["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if r.Status == agent.StatusSucceeded && p.Status == "published" {
			if string(r.Output) != `{"x":1}` {
				t.Fatalf("output %s", r.Output)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("run or scheduled publish did not complete")
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

// kits: [maas] is served outside http.request_timeout: a stream that outlives
// the generic deadline (and the listener's write timeout) is delivered whole
// and charged; models reload with the configuration.
func TestMaasKitWiredOutsideRequestTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 4; i++ {
			fmt.Fprintf(w, "data: {\"model\":\"u\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(500 * time.Millisecond)
		}
		fmt.Fprint(w, "data: {\"model\":\"u\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	c := testConfig(t)
	c.Kits = []string{"maas"}
	c.Billing.Enabled = true
	c.HTTP.RequestTimeout = time.Second
	c.Maas.Models = []config.MaasModel{{ID: "m", BaseURL: upstream.URL + "/v1", Currency: "USD",
		InputPricePerMTok: 1_000_000, OutputPricePerMTok: 1_000_000, MaxOutputTokens: 16}}
	a := newTestApp(t, c)
	if a.Maas == nil {
		t.Fatal("maas kit not built")
	}
	if _, ok := a.maintainers()["maas"]; !ok {
		t.Fatal("maas maintenance not registered")
	}
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = a.httpServer(Hooks{})
	srv.Start()
	defer srv.Close()
	ctx := context.Background()
	_, key, err := (auth.APIKeys{DB: a.DB}).Create(ctx, "t1", "k", []string{"maas"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Mod.Billing.CreateAccount(ctx, "t1", "c", "maas-USD", "USD"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Mod.Billing.Credit(ctx, "t1", "d", "maas-USD", 1000, ""); err != nil {
		t.Fatal(err)
	}
	post := func(model string) (*http.Response, string) {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		return res, string(b)
	}
	res, body := post("m")
	if res.StatusCode != 200 || !strings.HasSuffix(body, "data: [DONE]\n\n") || strings.Count(body, `"content":"x"`) != 4 || res.Header.Get("X-Request-ID") == "" {
		t.Fatalf("stream cut or wrong: %d %q", res.StatusCode, body)
	}
	acct, err := a.Mod.Billing.GetAccount(ctx, "t1", "maas-USD")
	if err != nil || acct.Available != 1000-7 || acct.Reserved != 0 {
		t.Fatalf("account %+v %v", acct, err)
	}
	next := a.Config()
	next.Maas.Models = []config.MaasModel{{ID: "m2", BaseURL: upstream.URL + "/v1", Currency: "USD", MaxOutputTokens: 16}}
	if _, err := a.Reload(next); err != nil {
		t.Fatal(err)
	}
	if res, _ := post("m"); res.StatusCode != 404 {
		t.Fatalf("removed model still served: %d", res.StatusCode)
	}
	// Other routes keep the generic chain.
	if r, err := http.Get(srv.URL + "/healthz"); err != nil || r.StatusCode != 200 {
		t.Fatalf("healthz %v %v", r, err)
	}
}

// kits: [web, saas] wires SaaSKit next to WebKit: routes are mounted behind
// web sessions, the renewal job handler is registered and the invite hook
// from Hooks reaches the kit.
func TestSaaSKitWired(t *testing.T) {
	c := testConfig(t)
	c.Kits = []string{"web", "saas"}
	c.Billing.Enabled = true
	c.Auth.Web.Enabled = true
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(t, c)
	if a.SaaS == nil || a.Web == nil {
		t.Fatalf("kits not built: saas=%v web=%v", a.SaaS != nil, a.Web != nil)
	}
	called := false
	srv := httptest.NewServer(a.Handler(Hooks{SaaSInvite: func(context.Context, saas.Invite, string) error { called = true; return nil }}))
	defer srv.Close()
	res, err := http.Get(srv.URL + "/v1/orgs")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v1/orgs without session: %d", res.StatusCode)
	}
	if _, ok := a.kitJobHandlers()[saas.JobRenew]; !ok {
		t.Fatal("renewal job handler not registered")
	}
	ctx := context.Background()
	o, err := a.SaaS.CreateOrg(ctx, "usr_1", "Acme", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.SaaS.CreateInvite(ctx, "usr_1", o.ID, "x@example.com", saas.RoleMember); err != nil || !called {
		t.Fatalf("invite hook called=%v err=%v", called, err)
	}
	// Without billing the kit is refused by validation.
	c.Billing.Enabled = false
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "billing.enabled") {
		t.Fatalf("saas without billing: %v", err)
	}
}
