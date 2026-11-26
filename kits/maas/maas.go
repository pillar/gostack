// Package maas is the MaaS kit: an OpenAI-compatible gateway that sells
// metered access to model upstreams, charged against prepaid tenant balances
// in modules/billing.
//
// Per request (POST /v1/chat/completions, POST /v1/embeddings):
//
//  1. API key with scope "maas"; the tenant is the key's tenant.
//  2. Per-key rate limit (limiter factory) and a per-tenant in-flight slot
//     (per process), taken BEFORE the body is read; the body is read under
//     maas.body_read_timeout.
//  3. The body is validated against a field allowlist (text-only message
//     content unless the model allows other input) and bounded; max_tokens is
//     clamped to the model cap. Upper-bound cost: input tokens <= request body
//     bytes (true for text), output tokens <= max_tokens.
//  4. billing.Reserve of that bound (TTL maas.reservation_ttl) on the account
//     maas-<CURRENCY>, then a pending usage row (own transaction); both on a
//     context detached from the client.
//  5. The upstream is called outside any transaction with only the gateway's
//     own headers. Non-stream calls run detached from the client (bounded by
//     maas.upstream_timeout) so their usage is exact even if the client left.
//  6. Settlement from the upstream "usage" (capped at the reservation);
//     estimates when usage is missing or a stream is cut (see docs/api/maas.md).
//     Settle/Release/row writes retry with backoff on a detached context; if
//     settling keeps failing the reservation is moved to billing reconciliation
//     (MarkUncertain) and the row to status reconciling.
//  7. The usage row is finalized once; a deferred guard (also on panic)
//     guarantees every reserved call is finalized.
//
// A crash between Reserve and Settle leaves the reservation to billing's
// expiry (released) and the pending row to Maintain, which finalizes it from
// the reservation's state.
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
	"github.com/pillar/gostack/core/httpx"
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
	StatusInterrupted = "interrupted" // stream cut after the upstream accepted it (charged by estimate)
	StatusFailed      = "failed"      // upstream failed before output; reservation released
	StatusAbandoned   = "abandoned"   // process died before finalizing; reservation expired/released
	StatusReconciling = "reconciling" // settlement could not be written; reservation in billing reconciliation
)

// Billing states of a usage row.
const (
	BillingNone      = "none" // free model: nothing reserved
	BillingReserved  = "reserved"
	BillingSettled   = "settled"
	BillingReleased  = "released"
	BillingError     = "error"     // settle/release failed definitively; see the reservation
	BillingUncertain = "uncertain" // reservation marked uncertain (billing reconciliation)
)

// AccountID is the billing account charged for a currency: maas-<CURRENCY>.
// Operators create and credit it per tenant through the billing API.
func AccountID(currency string) string { return "maas-" + currency }

// Ledger is the part of *billing.Service the kit uses.
type Ledger interface {
	GetAccount(ctx context.Context, tenant, id string) (billing.Account, error)
	GetReservation(ctx context.Context, tenant, id string) (billing.Reservation, error)
	Reserve(ctx context.Context, tenant, key, accountID string, amount int64, ttl time.Duration, note string) (billing.Result, error)
	Settle(ctx context.Context, tenant, key, reservationID string, actual int64, note string) (billing.Result, error)
	Release(ctx context.Context, tenant, key, reservationID, note string) (billing.Result, error)
	MarkUncertain(ctx context.Context, tenant, key, reservationID, note string) (billing.Result, error)
}

// Kit is the MaaS kit. Set the fields, call Init, then mount Handler.
type Kit struct {
	DB      *store.DB
	Billing Ledger
	Keys    auth.APIKeys
	// Limits builds the per-key limiter (nil: process-local).
	Limits ratelimit.Factory
	// Client calls the upstreams (nil: a client that does not follow redirects).
	Client *http.Client
	// QueryTimeout bounds the non-proxy routes (models, usage); default 10s.
	QueryTimeout time.Duration
	// SettleTimeout bounds the retries of Settle/Release after a call
	// (default 30s; never past the reservation's expiry minus 5s).
	SettleTimeout time.Duration
	Log           *slog.Logger
	Now           func() time.Time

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
	var once sync.Once
	return func() {
		once.Do(func() {
			k.mu.Lock()
			if k.inflight[tenant]--; k.inflight[tenant] <= 0 {
				delete(k.inflight, tenant)
			}
			k.mu.Unlock()
		})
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

// definitive reports whether err is a final answer (a 4xx API error such as
// invalid_state or reservation_expired) rather than a transient failure
// (store overload, database error, deadline).
func definitive(err error) bool {
	var he *httpx.Error
	return errors.As(err, &he) && he.Status < 500
}

// retry runs fn until it succeeds, returns a definitive error or ctx ends,
// backing off from 25ms to 2s. It returns the last error.
func retry(ctx context.Context, fn func(context.Context) error) error {
	d := 25 * time.Millisecond
	for {
		err := fn(ctx)
		if err == nil || definitive(err) {
			return err
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
		d = min(2*d, 2*time.Second)
	}
}

// maintainBatch bounds the rows Maintain looks at per call.
const maintainBatch = 500

// Maintain finalizes usage rows the request path could not finish: rows still
// pending after maas.reservation_ttl (the serving process died) and rows in
// reconciling. It reads each row's billing reservation and records the truth:
// settled -> cost = settled amount (status succeeded, or interrupted if the
// row carries an error code); released -> failed; expired -> abandoned
// (released, not charged); still reserved (sweeper not run yet) -> abandoned
// for a pending row; reconciling -> the row waits for the operator's
// billing.ResolveReconciliation.
func (k *Kit) Maintain(ctx context.Context) error {
	now := k.now().UnixMilli()
	cutoff := now - k.Config().ReservationTTL.Milliseconds()
	type row struct{ tenant, id, rsv, status, errCode string }
	var rows []row
	err := func() error {
		rs, err := k.DB.Read.QueryContext(ctx, `SELECT tenant_id, id, reservation_id, status, error_code FROM maas_usage
			WHERE (status=? AND created_at<=?) OR status=? ORDER BY created_at, tenant_id, id LIMIT ?`,
			StatusPending, cutoff, StatusReconciling, maintainBatch)
		if err != nil {
			return err
		}
		defer rs.Close()
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.tenant, &r.id, &r.rsv, &r.status, &r.errCode); err != nil {
				return err
			}
			rows = append(rows, r)
		}
		return rs.Err()
	}()
	if err != nil {
		return err
	}
	type upd struct {
		row
		status, billingState string
		cost                 int64
		errCode              string
	}
	var ups []upd
	for _, r := range rows {
		u := upd{row: r, errCode: r.errCode}
		if r.rsv == "" {
			if r.status != StatusPending {
				continue
			}
			u.status, u.billingState, u.errCode = StatusAbandoned, BillingNone, "abandoned"
			ups = append(ups, u)
			continue
		}
		rsv, err := k.Billing.GetReservation(ctx, r.tenant, r.rsv)
		if err != nil {
			if definitive(err) && r.status == StatusPending { // reservation missing
				u.status, u.billingState, u.errCode = StatusAbandoned, BillingError, "abandoned"
				ups = append(ups, u)
			}
			continue
		}
		switch rsv.Status {
		case billing.StatusSettled:
			u.status, u.billingState = StatusSucceeded, BillingSettled
			if r.errCode != "" {
				u.status = StatusInterrupted
			}
			if rsv.SettledAmount != nil {
				u.cost = *rsv.SettledAmount
			}
			if r.status == StatusPending {
				u.errCode = "finalized_by_maintenance"
			}
		case billing.StatusReleased:
			u.status, u.billingState = StatusFailed, BillingReleased
		case billing.StatusExpired:
			u.status, u.billingState, u.errCode = StatusAbandoned, BillingReleased, "abandoned"
		case billing.StatusReserved:
			if r.status != StatusPending {
				continue
			}
			u.status, u.billingState, u.errCode = StatusAbandoned, BillingReserved, "abandoned"
		case billing.StatusReconciling:
			if r.status != StatusPending {
				continue
			}
			u.status, u.billingState = StatusReconciling, BillingUncertain
		default:
			continue
		}
		ups = append(ups, u)
	}
	if len(ups) == 0 {
		return nil
	}
	return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, u := range ups {
			var fin any = now
			if u.status == StatusReconciling {
				fin = nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE maas_usage SET status=?, billing_state=?, cost=?, error_code=?, finished_at=?
				WHERE tenant_id=? AND id=? AND status=?`, u.status, u.billingState, u.cost, u.errCode, fin, u.tenant, u.id, u.row.status); err != nil {
				return err
			}
		}
		return nil
	})
}

var errClientGone = errors.New("client went away")
