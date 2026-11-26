package maas

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pillar/gostack/adapters/store"
	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/httpx"
)

// OwnsPath reports whether path is served by the kit's Handler. The app
// serves these paths outside the generic http.request_timeout chain because
// model calls and streams outlive ordinary requests (maas.upstream_timeout).
func OwnsPath(p string) bool {
	return p == "/v1/models" || p == "/v1/chat/completions" || p == "/v1/embeddings" || strings.HasPrefix(p, "/v1/maas/")
}

// Handler returns the kit's routes with an OpenAI-style 404 for unknown paths.
func (k *Kit) Handler() http.Handler {
	mux := http.NewServeMux()
	k.Routes(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, p := mux.Handler(r); p == "" {
			writeError(w, r, httpx.NotFound("route not found"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Routes registers the MaaS routes. Every route needs an API key with scope
// "maas" (Authorization: Bearer gsk_...); the tenant is the key's tenant.
func (k *Kit) Routes(mux *http.ServeMux) {
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request, key auth.APIKey) error) {
		mux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key, err := k.Keys.Verify(r.Context(), httpx.BearerToken(r))
			switch {
			case err != nil:
			case !key.Has(Scope):
				err = httpx.Forbidden("api key lacks maas scope")
			case strings.TrimSpace(key.TenantID) == "":
				err = httpx.Forbidden("api key has no tenant")
			default:
				err = fn(w, r, key)
			}
			if errors.Is(err, store.ErrOverloaded) {
				err = httpx.Overloaded("write queue full")
			}
			if err != nil && !errors.Is(err, errClientGone) {
				writeError(w, r, err)
			}
		}))
	}
	query := func(fn func(w http.ResponseWriter, r *http.Request, key auth.APIKey) error) func(http.ResponseWriter, *http.Request, auth.APIKey) error {
		return func(w http.ResponseWriter, r *http.Request, key auth.APIKey) error {
			d := k.QueryTimeout
			if d <= 0 {
				d = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			return fn(w, r.WithContext(ctx), key)
		}
	}
	h("GET /v1/models", query(func(w http.ResponseWriter, r *http.Request, _ auth.APIKey) error {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": k.Models()})
		return nil
	}))
	h("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request, key auth.APIKey) error {
		return k.proxy(w, r, key, KindChat, "/chat/completions")
	})
	h("POST /v1/embeddings", func(w http.ResponseWriter, r *http.Request, key auth.APIKey) error {
		return k.proxy(w, r, key, KindEmbeddings, "/embeddings")
	})
	h("GET /v1/maas/usage", query(func(w http.ResponseWriter, r *http.Request, key auth.APIKey) error {
		f, err := parseFilter(r, false)
		if err != nil {
			return err
		}
		rows, next, err := k.Usage(r.Context(), key.TenantID, f)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"usage": rows, "next_before": next})
		return nil
	}))
	h("GET /v1/maas/usage/summary", query(func(w http.ResponseWriter, r *http.Request, key auth.APIKey) error {
		f, err := parseFilter(r, true)
		if err != nil {
			return err
		}
		rows, err := k.Summary(r.Context(), key.TenantID, f)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"from": f.From, "to": f.To, "days": rows})
		return nil
	}))
}

// ModelInfo is a /v1/models entry (OpenAI shape plus pricing).
type ModelInfo struct {
	ID              string  `json:"id"`
	Object          string  `json:"object"`
	Created         int64   `json:"created"`
	OwnedBy         string  `json:"owned_by"`
	Kind            string  `json:"kind"`
	Pricing         Pricing `json:"pricing"`
	MaxOutputTokens int64   `json:"max_output_tokens,omitempty"`
}

// Pricing is in integer minor units per 1,000,000 tokens.
type Pricing struct {
	Currency       string `json:"currency"`
	InputPerMTok   int64  `json:"input_per_mtok"`
	OutputPerMTok  int64  `json:"output_per_mtok"`
	BillingAccount string `json:"billing_account"`
}

// Models lists enabled models in catalog order.
func (k *Kit) Models() []ModelInfo {
	out := []ModelInfo{}
	for _, c := range k.Config().Models {
		m, ok := k.model(c.ID)
		if !ok {
			continue
		}
		mi := ModelInfo{ID: m.ID, Object: "model", OwnedBy: "gostack", Kind: m.Kind,
			Pricing: Pricing{Currency: m.Currency, InputPerMTok: m.InputPricePerMTok, OutputPerMTok: m.OutputPricePerMTok,
				BillingAccount: AccountID(m.Currency)}}
		if m.Kind == KindChat {
			mi.MaxOutputTokens = m.MaxOutputTokens
		}
		out = append(out, mi)
	}
	return out
}

// proxy runs one metered upstream call (see the package documentation).
func (k *Kit) proxy(w http.ResponseWriter, r *http.Request, key auth.APIKey, kind, path string) error {
	cfg := k.Config()
	if ok, retry := k.limiter.Allow(key.ID); !ok {
		return httpx.RateLimited(retry)
	}
	// The tenant's slot is taken before the body is read, so slow bodies
	// occupy the sender's own slots, and the body must arrive within
	// maas.body_read_timeout.
	release, ok := k.acquire(key.TenantID, cfg.MaxConcurrentPerTenant)
	if !ok {
		e := httpx.NewError(http.StatusTooManyRequests, "concurrency_limit_exceeded", "too many concurrent requests for this tenant")
		e.RetryAfter = time.Second
		return e
	}
	defer release()
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(cfg.BodyReadTimeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, cfg.MaxRequestBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			return httpx.TooLarge("request body exceeds maas.max_request_bytes")
		case errors.Is(err, os.ErrDeadlineExceeded):
			return httpx.NewError(http.StatusRequestTimeout, "body_read_timeout", "request body not received within maas.body_read_timeout")
		}
		return httpx.BadRequest("could not read body")
	}
	// The upstream phase: the listener must not cut the request (a read
	// deadline hit while streaming would cancel the request context).
	_ = rc.SetReadDeadline(time.Now().Add(cfg.UpstreamTimeout + 30*time.Second))
	c, err := k.prepare(kind, body)
	if err != nil {
		return err
	}
	newCall(r, key, c)
	c.start = k.now()
	// Reserve and insert the pending row detached from the client: a
	// reservation is never left behind by a disconnect.
	ctx, cancel := detached(r.Context(), 15*time.Second)
	defer cancel()
	if err := k.reserve(ctx, c); err != nil {
		return err
	}
	if err := k.insertPending(ctx, c); err != nil {
		if c.rsvID != "" {
			c.finished = false
			k.finish(r.Context(), c, outcome{status: StatusFailed, errorCode: "not_started"}, false)
		}
		return err
	}
	return k.do(w, r, c, path)
}

// errorType maps a status to the OpenAI error "type".
func errorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusPaymentRequired:
		return "insufficient_quota"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == http.StatusNotFound || status < 500:
		return "invalid_request_error"
	case status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		return "api_error"
	}
	return "server_error"
}

// writeError renders the OpenAI-compatible envelope
// {"error":{"message","type","code","param"},"request_id"}.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var e *httpx.Error
	if !errors.As(err, &e) {
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			e = httpx.TooLarge("request body too large")
		case errors.Is(err, context.DeadlineExceeded):
			e = httpx.Overloaded("request deadline exceeded")
		default:
			slog.ErrorContext(r.Context(), "internal error", "err", err, "request_id", httpx.RequestID(r.Context()), "path", r.URL.Path)
			e = httpx.NewError(http.StatusInternalServerError, "internal", "internal error")
		}
	}
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}
	var param any
	if p, ok := e.Details["param"].(string); ok {
		param = p
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":      map[string]any{"message": e.Message, "type": errorType(e.Status), "code": e.Code, "param": param},
		"request_id": httpx.RequestID(r.Context()),
	})
}
