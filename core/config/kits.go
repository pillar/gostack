package config

import (
	"fmt"
	"slices"
	"time"
)

// AgentConfig configures AgentKit (kits: [agent]); see docs/api/agent.md.
type AgentConfig struct {
	// MaxRunningPerTenant bounds runs in status running per tenant (all workflows).
	MaxRunningPerTenant int `yaml:"max_running_per_tenant" json:"max_running_per_tenant"`
	// DefaultTimeout / MaxTimeout bound a run's deadline (created_at + timeout).
	DefaultTimeout time.Duration `yaml:"default_timeout" json:"default_timeout"`
	MaxTimeout     time.Duration `yaml:"max_timeout" json:"max_timeout"`
	// StepTimeout bounds one step; it must be shorter than queue.lease because
	// a run executes inside a leased job.
	StepTimeout time.Duration `yaml:"step_timeout" json:"step_timeout"`
	// DefaultMaxSteps / MaxSteps bound the step budget of a run.
	DefaultMaxSteps int `yaml:"default_max_steps" json:"default_max_steps"`
	MaxSteps        int `yaml:"max_steps" json:"max_steps"`
	// InlineOutputBytes: step outputs above this size go to object storage
	// (storage.driver required, else the step fails).
	InlineOutputBytes int `yaml:"inline_output_bytes" json:"inline_output_bytes"`
	// CancelPoll is how often a running step checks for a cancel request.
	CancelPoll time.Duration `yaml:"cancel_poll" json:"cancel_poll"`
}

// WebConfig configures WebKit (kits: [web]); see docs/api/web.md.
type WebConfig struct {
	// PublicMaxAge is the Cache-Control max-age of public pages, sitemap and robots.
	PublicMaxAge time.Duration `yaml:"public_max_age" json:"public_max_age"`
	// WebhookTimeout bounds one delivery attempt; WebhookMaxAttempts bounds retries.
	WebhookTimeout     time.Duration `yaml:"webhook_timeout" json:"webhook_timeout"`
	WebhookMaxAttempts int           `yaml:"webhook_max_attempts" json:"webhook_max_attempts"`
	// WebhookAllowPrivateNetworks permits webhook URLs resolving to loopback,
	// private or link-local addresses (SSRF guard; off by default).
	WebhookAllowPrivateNetworks bool `yaml:"webhook_allow_private_networks" json:"webhook_allow_private_networks"`
}

func defaultAgent() AgentConfig {
	return AgentConfig{MaxRunningPerTenant: 8, DefaultTimeout: time.Hour, MaxTimeout: 24 * time.Hour,
		StepTimeout: 20 * time.Second, DefaultMaxSteps: 50, MaxSteps: 1000, InlineOutputBytes: 16 << 10,
		CancelPoll: time.Second}
}

func defaultWeb() WebConfig {
	return WebConfig{PublicMaxAge: time.Minute, WebhookTimeout: 10 * time.Second, WebhookMaxAttempts: 8}
}

func (c Config) validateKits() []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if slices.Contains(c.Kits, "agent") {
		a := c.Agent
		if a.MaxRunningPerTenant < 1 || a.MaxRunningPerTenant > 10000 {
			add("agent.max_running_per_tenant must be within [1,10000]")
		}
		if a.DefaultTimeout < time.Second || a.MaxTimeout < a.DefaultTimeout || a.MaxTimeout > 30*24*time.Hour {
			add("agent.default_timeout must be >= 1s and <= agent.max_timeout <= 720h")
		}
		if a.StepTimeout < 100*time.Millisecond || a.StepTimeout >= c.Queue.Lease {
			add("agent.step_timeout must be >= 100ms and shorter than queue.lease (%s)", c.Queue.Lease)
		}
		if a.DefaultMaxSteps < 1 || a.MaxSteps < a.DefaultMaxSteps || a.MaxSteps > 100000 {
			add("agent.default_max_steps must be >= 1 and <= agent.max_steps <= 100000")
		}
		if a.InlineOutputBytes < 1024 || a.InlineOutputBytes > 60<<10 {
			add("agent.inline_output_bytes must be within [1KiB, 60KiB]")
		}
		if a.CancelPoll < 10*time.Millisecond || a.CancelPoll > time.Minute {
			add("agent.cancel_poll must be within [10ms, 1m]")
		}
	}
	if slices.Contains(c.Kits, "web") {
		w := c.Web
		if w.PublicMaxAge < 0 || w.PublicMaxAge > 24*time.Hour {
			add("web.public_max_age must be within [0, 24h]")
		}
		if w.WebhookTimeout < time.Second || w.WebhookTimeout >= c.Queue.Lease {
			add("web.webhook_timeout must be >= 1s and shorter than queue.lease (%s)", c.Queue.Lease)
		}
		if w.WebhookMaxAttempts < 1 || w.WebhookMaxAttempts > 50 {
			add("web.webhook_max_attempts must be within [1,50]")
		}
		if c.Environment == "production" && w.WebhookAllowPrivateNetworks {
			add("production: web.webhook_allow_private_networks enables SSRF to internal addresses; not allowed")
		}
	}
	errs = append(errs, c.validateMaas()...)
	errs = append(errs, c.validateSaaS()...)
	return errs
}

// SaaSConfig configures SaaSKit (kits: [saas]); see docs/api/saas.md. It
// requires auth.web.enabled (users, sessions) and billing.enabled (org
// balances that subscriptions are charged against).
type SaaSConfig struct {
	// Plans are the subscription plans; ids are stored in subscriptions, so
	// do not reuse an id for a different offer.
	Plans []SaaSPlan `yaml:"plans" json:"plans"`
	// APIKeyScopes is the allowlist of scopes org owners/admins may put on
	// org API keys. "billing" is refused: a key with it could credit the
	// org's own balance.
	APIKeyScopes []string `yaml:"api_key_scopes" json:"api_key_scopes"`
	// GracePeriod: a past_due subscription keeps its entitlements and is
	// retried every RetryInterval until period end + GracePeriod, then canceled.
	GracePeriod   time.Duration `yaml:"grace_period" json:"grace_period"`
	RetryInterval time.Duration `yaml:"retry_interval" json:"retry_interval"`
	// InviteTTL is how long an invite token can be accepted.
	InviteTTL time.Duration `yaml:"invite_ttl" json:"invite_ttl"`
	// MaxOrgsPerUser bounds the organizations one user can create.
	MaxOrgsPerUser int `yaml:"max_orgs_per_user" json:"max_orgs_per_user"`
}

// SaaSPlan is one subscription plan. Price is in integer minor units of
// Currency per Period; 0 is a free plan (never charged).
type SaaSPlan struct {
	ID           string           `yaml:"id" json:"id"`
	Name         string           `yaml:"name" json:"name"`
	Price        int64            `yaml:"price" json:"price"`
	Currency     string           `yaml:"currency" json:"currency"`
	Period       string           `yaml:"period" json:"period"` // month | year
	TrialDays    int              `yaml:"trial_days" json:"trial_days"`
	Entitlements map[string]int64 `yaml:"entitlements" json:"entitlements"`
}

func defaultSaaS() SaaSConfig {
	return SaaSConfig{GracePeriod: 7 * 24 * time.Hour, RetryInterval: 24 * time.Hour, InviteTTL: 7 * 24 * time.Hour,
		MaxOrgsPerUser: 20}
}

// saasToken: 1-64 chars of [a-z0-9_.:-] (plan ids, scopes, entitlement keys).
func saasToken(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

func saasCurrency(c string) bool {
	if len(c) == 0 || len(c) > 16 || c[0] < 'A' || c[0] > 'Z' {
		return false
	}
	for i := 0; i < len(c); i++ {
		if !(c[i] >= 'A' && c[i] <= 'Z' || c[i] >= '0' && c[i] <= '9' || c[i] == '_') {
			return false
		}
	}
	return true
}

func (c Config) validateSaaS() []error {
	if !slices.Contains(c.Kits, "saas") {
		return nil
	}
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	s := c.SaaS
	if !c.Auth.Web.Enabled {
		add("kit saas requires auth.web.enabled: true (users and sessions)")
	}
	if !c.Billing.Enabled {
		add("kit saas requires billing.enabled: true (org balances)")
	}
	if s.GracePeriod < 0 || s.GracePeriod > 90*24*time.Hour {
		add("saas.grace_period must be within [0, 2160h]")
	}
	if s.RetryInterval < time.Minute || s.RetryInterval > 7*24*time.Hour {
		add("saas.retry_interval must be within [1m, 168h]")
	}
	if s.InviteTTL < time.Hour || s.InviteTTL > 30*24*time.Hour {
		add("saas.invite_ttl must be within [1h, 720h]")
	}
	if s.MaxOrgsPerUser < 1 || s.MaxOrgsPerUser > 10000 {
		add("saas.max_orgs_per_user must be within [1,10000]")
	}
	seen := map[string]bool{}
	for _, sc := range s.APIKeyScopes {
		switch {
		case !saasToken(sc):
			add("saas.api_key_scopes: %q must be 1-64 chars of [a-z0-9_.:-]", sc)
		case sc == "billing":
			add("saas.api_key_scopes: \"billing\" is not allowed (an org key could credit its own balance)")
		case seen[sc]:
			add("saas.api_key_scopes: duplicate %q", sc)
		}
		seen[sc] = true
	}
	if len(s.Plans) > 100 {
		add("saas.plans: at most 100 plans")
	}
	ids := map[string]bool{}
	for i, p := range s.Plans {
		at := fmt.Sprintf("saas.plans[%d]", i)
		if !saasToken(p.ID) {
			add("%s.id must be 1-64 chars of [a-z0-9_.:-]", at)
		} else if ids[p.ID] {
			add("%s.id %q is duplicated", at, p.ID)
		}
		ids[p.ID] = true
		if p.Name == "" || len(p.Name) > 100 {
			add("%s.name must be 1-100 bytes", at)
		}
		if p.Price < 0 || p.Price > 1<<53-1 {
			add("%s.price must be an integer within [0, 2^53-1] minor units", at)
		}
		if !saasCurrency(p.Currency) {
			add("%s.currency must be 1-16 chars of [A-Z0-9_] starting with a letter", at)
		}
		if p.Period != "month" && p.Period != "year" {
			add("%s.period must be month or year", at)
		}
		if p.TrialDays < 0 || p.TrialDays > 365 {
			add("%s.trial_days must be within [0,365]", at)
		}
		if len(p.Entitlements) > 100 {
			add("%s.entitlements: at most 100 keys", at)
		}
		for k := range p.Entitlements {
			if !saasToken(k) {
				add("%s.entitlements key %q must be 1-64 chars of [a-z0-9_.:-]", at, k)
			}
		}
	}
	return errs
}
