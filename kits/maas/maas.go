// Package maas is the MaaS kit: an OpenAI-compatible gateway that sells
// metered access to model upstreams, charged against prepaid tenant balances
// in modules/billing.
//
// Per request (POST /v1/chat/completions, POST /v1/embeddings):
//
//  1. API key with scope "maas"; the tenant is the key's tenant.
//  2. Per-key rate limit (Kit.NewLimiter) and a per-tenant in-flight cap
//     (per process).
//  3. The body is validated and bounded; max_tokens is clamped to the model
//     cap. An upper-bound cost is computed: input tokens <= request body bytes
//     (true for text with BPE tokenizers), output tokens <= max_tokens.
//  4. billing.Reserve of that bound (TTL maas.reservation_ttl) on the account
//     maas-<CURRENCY>; a pending usage row is written (own transaction).
//  5. The upstream is called outside any transaction. Only the gateway's own
//     headers are sent (Content-Type, Accept, the upstream key): no client
//     header is forwarded.
//  6. The actual cost from the upstream "usage" is settled (capped at the
//     reservation: the row is flagged capped); without usage, or when a stream
//     is cut after output was delivered, tokens are estimated (input: body
//     bytes / 4, output: delivered content bytes / 4, rounded up) and the row
//     is flagged estimated. Failures before any output release the
//     reservation (not charged).
//  7. The usage row is finalized once (status, tokens, cost, price snapshot,
//     latency, upstream status).
//
// A crash between Reserve and Settle leaves the reservation to billing's
// expiry (released: not charged) and the pending row to Maintain (abandoned).
package maas

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pillar/gostack/adapters/store"
	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/modules/billing"
	"github.com/pillar/gostack/modules/ratelimit"
)

// Scope is the API key scope required by every MaaS route.
const Scope = "maas"

// Model kinds.
const (
	KindChat       = "chat"
	KindEmbeddings = "embeddings"
)

// Usage row statuses.
const (
	StatusPending     = "pending"
	StatusSucceeded   = "succeeded"
	StatusInterrupted = "interrupted" // stream cut after output was delivered (charged by estimate)
	StatusFailed      = "failed"      // nothing delivered; reservation released
	StatusAbandoned   = "abandoned"   // process died before finalizing (see Maintain)
)

// Billing states of a usage row.
const (
	BillingNone     = "none" // free model: nothing reserved
	BillingReserved = "reserved"
	BillingSettled  = "settled"
	BillingReleased = "released"
	BillingError    = "error" // settle/release failed; the reservation expires (released)
)

// AccountID is the billing account charged for a currency: maas-<CURRENCY>.
// Operators create and credit it per tenant through the billing API.
func AccountID(currency string) string { return "maas-" + currency }

// Kit is the MaaS kit. Set the fields, call Init, then mount Handler.
type Kit struct {
	DB      *store.DB
	Billing *billing.Service
	Keys    auth.APIKeys
	// Limits builds the per-key limiter (nil: process-local).
	Limits ratelimit.Factory
	// Client calls the upstreams (nil: a client that does not follow redirects).
	Client *http.Client
	// QueryTimeout bounds the non-proxy routes (models, usage); default 10s.
	QueryTimeout time.Duration
	Log          *slog.Logger
	Now          func() time.Time

	cfg      atomic.Pointer[config.MaasConfig]
	limiter  ratelimit.Allower
	mu       sync.Mutex
	inflight map[string]int
}

// Init prepares the kit with its configuration.
func (k *Kit) Init(cfg config.MaasConfig) {
	k.cfg.Store(&cfg)
	k.limiter = ratelimit.OrLocal(k.Limits)("maas_key", cfg.RatePerMinute, ratelimit.FailLocal)
	k.inflight = map[string]int{}
	if k.Client == nil {
		k.Client = &http.Client{
			Transport:     http.DefaultTransport.(*http.Transport).Clone(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
}

// SetConfig applies a reloaded configuration (model catalog and rate).
func (k *Kit) SetConfig(cfg config.MaasConfig) {
	k.cfg.Store(&cfg)
	k.limiter.SetPerMinute(cfg.RatePerMinute)
}

// Config returns the current configuration.
func (k *Kit) Config() config.MaasConfig { return *k.cfg.Load() }

func (k *Kit) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

func (k *Kit) log() *slog.Logger {
	if k.Log != nil {
		return k.Log
	}
	return slog.Default()
}

// model returns an enabled catalog entry with defaults applied.
func (k *Kit) model(id string) (config.MaasModel, bool) {
	for _, m := range k.Config().Models {
		if m.ID == id && !m.Disabled {
			if m.Kind == "" {
				m.Kind = KindChat
			}
			if m.UpstreamModel == "" {
				m.UpstreamModel = m.ID
			}
			if m.DefaultMaxOutputTokens == 0 {
				m.DefaultMaxOutputTokens = m.MaxOutputTokens
			}
			return m, true
		}
	}
	return config.MaasModel{}, false
}

// acquire takes a per-tenant in-flight slot.
func (k *Kit) acquire(tenant string, max int) (func(), bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.inflight[tenant] >= max {
		return nil, false
	}
	k.inflight[tenant]++
	return func() {
		k.mu.Lock()
		if k.inflight[tenant]--; k.inflight[tenant] <= 0 {
			delete(k.inflight, tenant)
		}
		k.mu.Unlock()
	}, true
}

// Cost is ceil((in*inPrice + out*outPrice) / 1e6), capped at billing.MaxAmount.
func Cost(in, out, inPrice, outPrice int64) int64 {
	if in < 0 {
		in = 0
	}
	if out < 0 {
		out = 0
	}
	t := new(big.Int).Mul(big.NewInt(in), big.NewInt(inPrice))
	t.Add(t, new(big.Int).Mul(big.NewInt(out), big.NewInt(outPrice)))
	t.Add(t, big.NewInt(999_999))
	t.Quo(t, big.NewInt(1_000_000))
	if !t.IsInt64() || t.Int64() > billing.MaxAmount {
		return billing.MaxAmount
	}
	return t.Int64()
}

// estimateTokens is the documented fallback: bytes / 4, rounded up.
func estimateTokens(bytes int64) int64 { return (bytes + 3) / 4 }

// redact removes a secret value from s.
func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[REDACTED]")
}

// Maintain marks usage rows still pending after maas.reservation_ttl as
// abandoned: the process that served them died before finalizing. Their
// reservations are released by billing's expiry sweep (not charged).
func (k *Kit) Maintain(ctx context.Context) error {
	now := k.now().UnixMilli()
	cutoff := now - k.Config().ReservationTTL.Milliseconds()
	return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE maas_usage SET status=?, error_code='abandoned', finished_at=?
			WHERE status=? AND created_at<=?`, StatusAbandoned, now, StatusPending, cutoff)
		return err
	})
}

var errClientGone = errors.New("client went away")
