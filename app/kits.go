package app

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/core/httpx"
	"github.com/pillar/gostack/core/observability"
	"github.com/pillar/gostack/kits/agent"
	"github.com/pillar/gostack/kits/maas"
	"github.com/pillar/gostack/kits/saas"
	"github.com/pillar/gostack/kits/web"
	"github.com/pillar/gostack/modules/jobs"
)

// initKits builds AgentKit and WebKit when configured (after initModules:
// they use the object storage and billing modules).
func (a *App) initKits(cfg config.Config) {
	if slices.Contains(cfg.Kits, "agent") {
		a.Agent = &agent.Kit{DB: a.DB, Jobs: a.Jobs, Storage: a.Mod.Storage, Cfg: cfg.Agent, Lease: cfg.Queue.Lease, Log: a.Log}
	}
	if slices.Contains(cfg.Kits, "web") {
		a.Web = &web.Kit{DB: a.DB, Jobs: a.Jobs, Keys: auth.APIKeys{DB: a.DB}, Billing: a.Mod.Billing, WebAuth: a.WebAuth,
			Cfg: cfg.Web, Production: cfg.Environment == "production", Log: a.Log}
	}
	if slices.Contains(cfg.Kits, "maas") {
		a.Maas = &maas.Kit{DB: a.DB, Billing: a.Mod.Billing, Keys: auth.APIKeys{DB: a.DB}, Limits: a.Limits,
			QueryTimeout: cfg.HTTP.RequestTimeout, Log: a.Log}
		a.Maas.Init(cfg.Maas)
		a.OnReload(func(_, n config.Config) { a.Maas.SetConfig(n.Maas) })
	}
	// Config validation guarantees auth.web and billing are enabled.
	if slices.Contains(cfg.Kits, "saas") && a.WebAuth != nil && a.Mod.Billing != nil {
		a.SaaS = &saas.Kit{DB: a.DB, Jobs: a.Jobs, Keys: auth.APIKeys{DB: a.DB}, Billing: a.Mod.Billing, WebAuth: a.WebAuth,
			Cfg: cfg.SaaS, Log: a.Log}
	}
}

// kitRoutes registers hook workflows and mounts the kits' routes.
func (a *App) kitRoutes(mux *http.ServeMux, h Hooks) error {
	var errs []error
	if a.Agent != nil {
		for name, w := range h.Workflows {
			if err := a.Agent.Register(name, w); err != nil {
				errs = append(errs, err)
			}
		}
		a.Agent.Routes(mux, auth.APIKeys{DB: a.DB})
	} else if len(h.Workflows) > 0 {
		errs = append(errs, fmt.Errorf("hooks define %d workflows but kits does not include agent", len(h.Workflows)))
	}
	if a.Web != nil {
		a.Web.Routes(mux)
	}
	if a.SaaS != nil {
		if h.SaaSInvite != nil {
			a.SaaS.OnInvite = h.SaaSInvite
		}
		a.SaaS.Routes(mux)
	}
	return errors.Join(errs...)
}

func (a *App) kitJobHandlers() map[string]jobs.Handler {
	out := map[string]jobs.Handler{}
	if a.Agent != nil {
		out[agent.JobType] = a.Agent.HandleJob
	}
	if a.Web != nil {
		for k, v := range a.Web.JobHandlers() {
			out[k] = v
		}
	}
	if a.SaaS != nil {
		for k, v := range a.SaaS.JobHandlers() {
			out[k] = v
		}
	}
	return out
}

// maasRoute serves the MaaS paths (maas.OwnsPath) outside the generic chain:
// model calls and streams are bounded by maas.upstream_timeout and
// maas.max_request_bytes instead of http.request_timeout/max_body_bytes. They
// keep request ids, access logs, panic recovery and the in-flight cap.
func (a *App) maasRoute(main http.Handler) http.Handler {
	if a.Maas == nil {
		return main
	}
	slack := 30 * time.Second
	chain := httpx.Chain(observability.CaptureRoute(a.Maas.Handler()),
		httpx.WithRequestID(),
		observability.AccessLog(a.Metrics, a.Log),
		httpx.WithRecover(),
		a.concurrencyGate,
		func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := http.NewResponseController(w)
				dl := time.Now().Add(a.Maas.Config().UpstreamTimeout + slack)
				_ = rc.SetReadDeadline(dl)
				_ = rc.SetWriteDeadline(dl)
				next.ServeHTTP(w, r)
			})
		},
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if maas.OwnsPath(r.URL.Path) {
			chain.ServeHTTP(w, r)
			return
		}
		main.ServeHTTP(w, r)
	})
}
