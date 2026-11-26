package main

import (
	"context"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Every op named by a scenario mix is implemented (c.run panics otherwise)
// and every general scenario names a budget source.
func TestScenarioOpsImplemented(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"x"`)
		if r.Method == "POST" {
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = w.Write([]byte(`{"id":"x","entry":{"id":"e"},"reservation":{"id":"r"},"runs":[]}`))
	}))
	defer srv.Close()
	f := flags{url: srv.URL, players: 10, seed: 1, statePath: t.TempDir() + "/state.json", agentWait: time.Second}
	f.gs.Tenants, f.gs.Accounts, f.gs.Users, f.gs.Sites, f.gs.Pages, f.gs.Orders = 2, 2, 2, 2, 2, 2
	c := newClient(f)
	r := rand.New(rand.NewPCG(1, 2))
	for _, sc := range scenarios {
		if sc.budget.PRD == "" || sc.budget.TargetRPS <= 0 || sc.budget.LimitMs <= 0 {
			t.Errorf("%s: incomplete budget %+v", sc.name, sc.budget)
		}
		if strings.HasPrefix(sc.name, "core_") || strings.HasPrefix(sc.name, "web_") || sc.name == "saas_mix" || sc.name == "agent_runs" {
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
