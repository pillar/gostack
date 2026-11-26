package main

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pillar/gostack/benchmarks/internal/benchdata"
)

// Every op named by a scenario mix is implemented (c.run panics otherwise)
// and every general scenario names a budget source.
func TestScenarioOpsImplemented(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[]}\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"x"`)
		w.Header().Set("X-Usage-Id", "u1")
		if r.Method == "POST" {
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = w.Write([]byte(`{"id":"x","entry":{"id":"e"},"reservation":{"id":"r"},"runs":[],"token":"gsi_x","usage":{}}`))
	}))
	defer srv.Close()
	f := flags{url: srv.URL, players: 10, seed: 1, statePath: t.TempDir() + "/state.json", agentWait: time.Second}
	f.gs.Tenants, f.gs.Accounts, f.gs.Users, f.gs.Sites, f.gs.Pages, f.gs.Orders = 2, 2, 2, 2, 2, 2
	f.maasTenants, f.ss = 2, benchdata.SaaSSize{Orgs: 2, Pool: 10}
	c := newClient(f)
	c.kits.once.Do(func() { c.kits.orgs = []string{"org_a", "org_b"} })
	r := rand.New(rand.NewPCG(1, 2))
	for _, sc := range scenarios {
		if sc.budget.PRD == "" || sc.budget.TargetRPS <= 0 || sc.budget.LimitMs <= 0 {
			t.Errorf("%s: incomplete budget %+v", sc.name, sc.budget)
		}
		if !slices.Contains([]string{"memory", "config_player", "pointread", "mixed9010", "fullwrite", "board", "save8k", "economy", "gamemix"}, sc.name) {
			if !strings.Contains(sc.budget.PRD, "§13") && !strings.Contains(sc.budget.PRD, "候选，非 PRD") {
				t.Errorf("%s: budget source %q is neither PRD §13 nor marked candidate", sc.name, sc.budget.PRD)
			}
		}
		for _, w := range sc.mix {
			func() {
				defer func() {
					if v := recover(); v != nil {
						t.Errorf("%s: op %s: %v", sc.name, w.op, v)
					}
				}()
				o := c.run(context.Background(), w.op, r)
				if o.err() {
					t.Errorf("%s: op %s: %+v", sc.name, w.op, o)
				}
			}()
		}
	}
}

func (o outcome) err() bool { return o.kind != "" && !strings.HasPrefix(o.kind, "expected:") }
