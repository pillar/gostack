package config

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"
)

// MaasConfig configures the MaaS kit (kits: [maas]); see docs/api/maas.md.
// It requires billing.enabled: requests are charged against prepaid billing
// accounts named maas-<CURRENCY> in the caller's tenant.
type MaasConfig struct {
	// RatePerMinute is the request budget per API key (hot-reloadable).
	RatePerMinute int `yaml:"rate_per_minute" json:"rate_per_minute"`
	// MaxConcurrentPerTenant bounds in-flight upstream requests per tenant.
	// The counter is per process: with N instances a tenant can have up to N×.
	MaxConcurrentPerTenant int `yaml:"max_concurrent_per_tenant" json:"max_concurrent_per_tenant"`
	// MaxRequestBytes bounds a request body; it also bounds the input token
	// upper bound used for the reservation (1 byte >= 1 token for text).
	MaxRequestBytes int64 `yaml:"max_request_bytes" json:"max_request_bytes"`
	// MaxResponseBytes bounds a non-streaming upstream response body (held in
	// memory once per in-flight request; default 4 MiB, max 16 MiB).
	MaxResponseBytes int64 `yaml:"max_response_bytes" json:"max_response_bytes"`
	// MaxStreamLineBytes bounds one SSE line of an upstream stream (default 1 MiB).
	MaxStreamLineBytes int `yaml:"max_stream_line_bytes" json:"max_stream_line_bytes"`
	// BodyReadTimeout bounds reading the client request body (slow-body
	// guard); the tenant's in-flight slot is held meanwhile.
	BodyReadTimeout time.Duration `yaml:"body_read_timeout" json:"body_read_timeout"`
	// UpstreamTimeout bounds one upstream call including a whole stream.
	UpstreamTimeout time.Duration `yaml:"upstream_timeout" json:"upstream_timeout"`
	// ReservationTTL is the billing reservation lifetime; it must outlast
	// UpstreamTimeout so a request settles before its reservation expires.
	// Pending usage rows older than this are marked abandoned by maintenance.
	ReservationTTL time.Duration `yaml:"reservation_ttl" json:"reservation_ttl"`
	// Models is the catalog (hot-reloadable as a whole).
	Models []MaasModel `yaml:"models" json:"models"`
}

// MaasModel is one catalog entry.
type MaasModel struct {
	// ID is the public model name clients send in "model".
	ID string `yaml:"id" json:"id"`
	// Kind is chat (POST /v1/chat/completions, default) or embeddings.
	Kind string `yaml:"kind" json:"kind"`
	// BaseURL is the OpenAI-compatible upstream API root, e.g.
	// https://api.example.com/v1 (operator-trusted; /chat/completions or
	// /embeddings is appended).
	BaseURL string `yaml:"base_url" json:"base_url"`
	// UpstreamModel is the model name sent upstream (default: ID).
	UpstreamModel string `yaml:"upstream_model" json:"upstream_model"`
	// APIKeyRef is the upstream credential as env:NAME or file:/path, resolved
	// per request; empty sends no Authorization header.
	APIKeyRef string `yaml:"api_key_ref" json:"api_key_ref"`
	// Currency of the prices; the billing account is maas-<Currency>.
	Currency string `yaml:"currency" json:"currency"`
	// Prices in integer minor units per 1,000,000 tokens.
	InputPricePerMTok  int64 `yaml:"input_price_per_mtok" json:"input_price_per_mtok"`
	OutputPricePerMTok int64 `yaml:"output_price_per_mtok" json:"output_price_per_mtok"`
	// DefaultMaxOutputTokens is used when the request sets no max_tokens /
	// max_completion_tokens; MaxOutputTokens caps what a request may ask for.
	DefaultMaxOutputTokens int64 `yaml:"default_max_output_tokens" json:"default_max_output_tokens"`
	MaxOutputTokens        int64 `yaml:"max_output_tokens" json:"max_output_tokens"`
	// AllowNonTextInput accepts message content parts other than text (image,
	// audio, file) and message fields beyond role/content/name/tool calls.
	// Their token cost is NOT bounded by the request size: the charge is
	// capped at the reservation, so enabling it can under-charge.
	AllowNonTextInput bool `yaml:"allow_non_text_input" json:"allow_non_text_input"`
	// Disabled hides the model from /v1/models and rejects requests for it.
	Disabled bool `yaml:"disabled" json:"disabled"`
}

// MaasMaxPricePerMTok bounds prices so cost arithmetic cannot overflow.
const MaasMaxPricePerMTok = 10_000_000_000

func defaultMaas() MaasConfig {
	return MaasConfig{RatePerMinute: 60, MaxConcurrentPerTenant: 4, MaxRequestBytes: 512 << 10, MaxResponseBytes: 4 << 20,
		MaxStreamLineBytes: 1 << 20, BodyReadTimeout: 10 * time.Second, UpstreamTimeout: 2 * time.Minute, ReservationTTL: 15 * time.Minute}
}

func validMaasModelID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("._:/-@", c) >= 0) {
			return false
		}
	}
	return true
}

func validCurrencyCode(c string) bool {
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

func (c Config) validateMaas() []error {
	if !slices.Contains(c.Kits, "maas") {
		return nil
	}
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	m := c.Maas
	if !c.Billing.Enabled {
		add("kits: maas requires billing.enabled: true (requests are charged against billing accounts)")
	}
	if m.RatePerMinute < 1 || m.RatePerMinute > 1_000_000 {
		add("maas.rate_per_minute must be within [1,1000000]")
	}
	if m.MaxConcurrentPerTenant < 1 || m.MaxConcurrentPerTenant > 10000 {
		add("maas.max_concurrent_per_tenant must be within [1,10000]")
	}
	if m.MaxRequestBytes < 1024 || m.MaxRequestBytes > 16<<20 {
		add("maas.max_request_bytes must be within [1KiB, 16MiB]")
	}
	if m.MaxResponseBytes < 1024 || m.MaxResponseBytes > 16<<20 {
		add("maas.max_response_bytes must be within [1KiB, 16MiB]")
	}
	if m.MaxStreamLineBytes < 4<<10 || m.MaxStreamLineBytes > 16<<20 {
		add("maas.max_stream_line_bytes must be within [4KiB, 16MiB]")
	}
	if m.BodyReadTimeout < 100*time.Millisecond || m.BodyReadTimeout > 5*time.Minute {
		add("maas.body_read_timeout must be within [100ms, 5m]")
	}
	if m.UpstreamTimeout < time.Second || m.UpstreamTimeout > time.Hour {
		add("maas.upstream_timeout must be within [1s, 1h]")
	}
	if m.ReservationTTL < m.UpstreamTimeout+time.Minute || m.ReservationTTL > 7*24*time.Hour {
		add("maas.reservation_ttl must be >= maas.upstream_timeout + 1m and <= 168h")
	}
	seen := map[string]bool{}
	for i, md := range m.Models {
		at := fmt.Sprintf("maas.models[%d]", i)
		if !validMaasModelID(md.ID) {
			add("%s.id must be 1-128 chars of [A-Za-z0-9._:/-@]", at)
		} else if seen[md.ID] {
			add("%s.id %q is duplicated", at, md.ID)
		}
		seen[md.ID] = true
		if md.Kind != "" && md.Kind != "chat" && md.Kind != "embeddings" {
			add("%s.kind must be chat or embeddings", at)
		}
		u, err := url.Parse(md.BaseURL)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
			add("%s.base_url must be an http(s) URL without credentials, query or fragment", at)
		case c.Environment == "production" && u.Scheme != "https" && !loopbackHost(u.Hostname()):
			add("production: %s.base_url must use https (plain http only for loopback upstreams)", at)
		}
		if md.UpstreamModel != "" && len(md.UpstreamModel) > 256 {
			add("%s.upstream_model too long", at)
		}
		if md.APIKeyRef != "" && !IsSecretRef(md.APIKeyRef) {
			add("%s.api_key_ref must be env:NAME or file:/path", at)
		}
		if !validCurrencyCode(md.Currency) {
			add("%s.currency must be an uppercase code like USD", at)
		}
		if md.InputPricePerMTok < 0 || md.InputPricePerMTok > MaasMaxPricePerMTok ||
			md.OutputPricePerMTok < 0 || md.OutputPricePerMTok > MaasMaxPricePerMTok {
			add("%s prices must be within [0, %d] minor units per 1M tokens", at, int64(MaasMaxPricePerMTok))
		}
		if md.Kind != "embeddings" {
			if md.MaxOutputTokens < 1 || md.MaxOutputTokens > 10_000_000 {
				add("%s.max_output_tokens must be within [1, 10000000]", at)
			}
			if md.DefaultMaxOutputTokens < 0 || md.DefaultMaxOutputTokens > md.MaxOutputTokens {
				add("%s.default_max_output_tokens must be within [0, max_output_tokens] (0 = max_output_tokens)", at)
			}
		}
	}
	return errs
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
