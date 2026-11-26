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
