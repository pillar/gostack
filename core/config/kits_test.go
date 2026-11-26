package config_test

import (
	"testing"
	"time"

	"github.com/pillar/gostack/core/config"
)

func TestKitSettingsValidated(t *testing.T) {
	ok := config.Defaults()
	ok.Kits = []string{"agent", "web"}
	if err := ok.Validate(); err != nil {
		t.Fatalf("defaults with agent+web rejected: %v", err)
	}
	for name, mut := range map[string]func(*config.Config){
		"step timeout >= lease":   func(c *config.Config) { c.Agent.StepTimeout = c.Queue.Lease },
		"no running slots":        func(c *config.Config) { c.Agent.MaxRunningPerTenant = 0 },
		"default > max timeout":   func(c *config.Config) { c.Agent.DefaultTimeout = 48 * time.Hour },
		"default > max steps":     func(c *config.Config) { c.Agent.DefaultMaxSteps = c.Agent.MaxSteps + 1 },
		"inline output too large": func(c *config.Config) { c.Agent.InlineOutputBytes = 1 << 20 },
		"webhook timeout >= lease": func(c *config.Config) {
			c.Web.WebhookTimeout = c.Queue.Lease
		},
		"webhook attempts": func(c *config.Config) { c.Web.WebhookMaxAttempts = 0 },
		"private webhooks in production": func(c *config.Config) {
			c.Environment = "production"
			c.Web.WebhookAllowPrivateNetworks = true
		},
	} {
		c := config.Defaults()
		c.Kits = []string{"agent", "web"}
		mut(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	saasOK := func() config.Config {
		c := config.Defaults()
		c.Kits = []string{"web", "saas"}
		c.Auth.Web.Enabled = true
		c.Billing.Enabled = true
		c.SaaS.APIKeyScopes = []string{"web"}
		c.SaaS.Plans = []config.SaaSPlan{{ID: "pro", Name: "Pro", Price: 900, Currency: "USD", Period: "month", TrialDays: 7,
			Entitlements: map[string]int64{"seats": 5}}}
		return c
	}
	if err := saasOK().Validate(); err != nil {
		t.Fatalf("valid saas config rejected: %v", err)
	}
	for name, mut := range map[string]func(*config.Config){
		"no webauth":       func(c *config.Config) { c.Auth.Web.Enabled = false },
		"no billing":       func(c *config.Config) { c.Billing.Enabled = false },
		"billing scope":    func(c *config.Config) { c.SaaS.APIKeyScopes = []string{"billing"} },
		"bad scope":        func(c *config.Config) { c.SaaS.APIKeyScopes = []string{"Web Admin"} },
		"duplicate plan":   func(c *config.Config) { c.SaaS.Plans = append(c.SaaS.Plans, c.SaaS.Plans[0]) },
		"negative price":   func(c *config.Config) { c.SaaS.Plans[0].Price = -1 },
		"bad period":       func(c *config.Config) { c.SaaS.Plans[0].Period = "week" },
		"bad currency":     func(c *config.Config) { c.SaaS.Plans[0].Currency = "usd" },
		"bad entitlement":  func(c *config.Config) { c.SaaS.Plans[0].Entitlements = map[string]int64{"Seats!": 1} },
		"long trial":       func(c *config.Config) { c.SaaS.Plans[0].TrialDays = 400 },
		"retry too short":  func(c *config.Config) { c.SaaS.RetryInterval = time.Second },
		"invite ttl short": func(c *config.Config) { c.SaaS.InviteTTL = time.Minute },
		"negative grace":   func(c *config.Config) { c.SaaS.GracePeriod = -time.Hour },
	} {
		c := saasOK()
		mut(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("saas %s: accepted", name)
		}
	}
	// Settings of kits that are not enabled are not checked.
	c := config.Defaults()
	c.Agent.MaxRunningPerTenant = 0
	if err := c.Validate(); err != nil {
		t.Fatalf("disabled kit settings validated: %v", err)
	}
}

func TestMaasSettingsValidated(t *testing.T) {
	base := func() config.Config {
		c := config.Defaults()
		c.Kits = []string{"maas", "web"}
		c.Billing.Enabled = true
		c.Maas.Models = []config.MaasModel{{ID: "gpt-4o-mini", BaseURL: "https://api.example.com/v1", APIKeyRef: "env:K",
			Currency: "USD", InputPricePerMTok: 15, OutputPricePerMTok: 60, MaxOutputTokens: 4096},
			{ID: "emb", Kind: "embeddings", BaseURL: "http://127.0.0.1:8000/v1", Currency: "USD"}}
		return c
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("valid maas config rejected: %v", err)
	}
	for name, mut := range map[string]func(*config.Config){
		"billing off":       func(c *config.Config) { c.Billing.Enabled = false },
		"rate":              func(c *config.Config) { c.Maas.RatePerMinute = 0 },
		"concurrency":       func(c *config.Config) { c.Maas.MaxConcurrentPerTenant = 0 },
		"request bytes":     func(c *config.Config) { c.Maas.MaxRequestBytes = 10 },
		"ttl below timeout": func(c *config.Config) { c.Maas.ReservationTTL = c.Maas.UpstreamTimeout },
		"duplicate id":      func(c *config.Config) { c.Maas.Models[1].ID = c.Maas.Models[0].ID },
		"bad id":            func(c *config.Config) { c.Maas.Models[0].ID = "a b" },
		"bad kind":          func(c *config.Config) { c.Maas.Models[0].Kind = "images" },
		"bad url":           func(c *config.Config) { c.Maas.Models[0].BaseURL = "ftp://x" },
		"url credentials":   func(c *config.Config) { c.Maas.Models[0].BaseURL = "https://u:p@x/v1" },
		"plain key":         func(c *config.Config) { c.Maas.Models[0].APIKeyRef = "sk-123" },
		"currency":          func(c *config.Config) { c.Maas.Models[0].Currency = "usd" },
		"negative price":    func(c *config.Config) { c.Maas.Models[0].InputPricePerMTok = -1 },
		"huge price":        func(c *config.Config) { c.Maas.Models[0].OutputPricePerMTok = config.MaasMaxPricePerMTok + 1 },
		"no output cap":     func(c *config.Config) { c.Maas.Models[0].MaxOutputTokens = 0 },
		"default above cap": func(c *config.Config) { c.Maas.Models[0].DefaultMaxOutputTokens = 5000 },
		"response cap":      func(c *config.Config) { c.Maas.MaxResponseBytes = 32 << 20 },
		"line cap":          func(c *config.Config) { c.Maas.MaxStreamLineBytes = 100 },
		"body read timeout": func(c *config.Config) { c.Maas.BodyReadTimeout = 0 },
		"idem retention":    func(c *config.Config) { c.Billing.IdempotencyRetention = 7 * 24 * time.Hour },
		"production http": func(c *config.Config) {
			c.Environment, c.HTTP.Listen, c.Database.Synchronous = "production", "127.0.0.1:8080", "FULL"
			c.Maas.Models[0].BaseURL = "http://api.example.com/v1"
		},
	} {
		c := base()
		mut(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Production accepts https and loopback http upstreams.
	c := base()
	c.Environment, c.HTTP.Listen, c.Database.Synchronous = "production", "127.0.0.1:8080", "FULL"
	if err := c.Validate(); err != nil {
		t.Fatalf("production with https + loopback upstreams rejected: %v", err)
	}
}
