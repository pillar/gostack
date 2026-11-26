package maas

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/core/httpx"
	"github.com/pillar/gostack/modules/billing"
)

// call is one proxied request.
type call struct {
	tenant, keyID, requestID string
	model                    config.MaasModel
	body                     []byte // upstream request body
	inBytes                  int64  // client body size = input token upper bound
	maxOut                   int64
	stream                   bool
	wantUsage                bool // client asked for stream_options.include_usage

	usageID    string
	reserved   int64
	rsvID      string
	rsvExpires int64 // unix ms
	start      time.Time
	apiSecret  string

	upstreamOK bool  // the upstream answered 2xx (it accepted the request)
	outBytes   int64 // content bytes delivered so far (stream)
	finished   bool
}

// detached returns a context that survives the client, bounded by d.
func detached(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

func isNull(v json.RawMessage) bool { return len(v) == 0 || string(v) == "null" }

func positiveInt(v json.RawMessage, name string) (int64, error) {
	var n json.Number
	d := json.NewDecoder(bytes.NewReader(v))
	d.UseNumber()
	if err := d.Decode(&n); err != nil {
		return 0, httpx.BadRequest(name + " must be a positive integer")
	}
	i, err := strconv.ParseInt(n.String(), 10, 64)
	if err != nil || i < 1 {
		return 0, httpx.BadRequest(name + " must be a positive integer")
	}
	return i, nil
}

// Request fields forwarded upstream; anything else is refused because it may
// change the cost beyond what the reservation bounds.
var (
	chatFields = setOf("model", "messages", "max_tokens", "max_completion_tokens", "temperature", "top_p", "n", "stop",
		"presence_penalty", "frequency_penalty", "logit_bias", "logprobs", "top_logprobs", "seed", "response_format", "tools",
		"tool_choice", "parallel_tool_calls", "user", "stream", "stream_options")
	embeddingFields = setOf("model", "input", "encoding_format", "dimensions", "user")
	messageFields   = setOf("role", "content", "name", "tool_calls", "tool_call_id", "refusal")
)

func setOf(s ...string) map[string]bool {
	m := map[string]bool{}
	for _, x := range s {
		m[x] = true
	}
	return m
}

// unsupported is 400 unsupported_parameter with the offending parameter path.
func unsupported(param, msg string) error {
	e := httpx.NewError(http.StatusBadRequest, "unsupported_parameter", msg)
	e.Details = map[string]any{"param": param}
	return e
}

// checkMessages allows text-only content: content is a string, null or an
// array of {"type":"text","text":...} parts, and messages carry only
// role/content/name/tool_calls/tool_call_id/refusal.
func checkMessages(msgs []json.RawMessage) error {
	for i, raw := range msgs {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil || m == nil {
			return httpx.BadRequest(fmt.Sprintf("messages[%d] must be an object", i))
		}
		for f := range m {
			if !messageFields[f] {
				return unsupported(fmt.Sprintf("messages[%d].%s", i, f), fmt.Sprintf("message field %q is not supported by this model", f))
			}
		}
		c := m["content"]
		if isNull(c) || c[0] == '"' {
			continue
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(c, &parts) != nil {
			return httpx.BadRequest(fmt.Sprintf("messages[%d].content must be a string or an array of parts", i))
		}
		for j, p := range parts {
			var typ string
			_ = json.Unmarshal(p["type"], &typ)
			if typ != "text" {
				return unsupported(fmt.Sprintf("messages[%d].content[%d].type", i, j),
					fmt.Sprintf("content part type %q is not supported by this model (text only)", typ))
			}
			for f := range p {
				if f != "type" && f != "text" {
					return unsupported(fmt.Sprintf("messages[%d].content[%d].%s", i, j, f), "only type and text are supported in text parts")
				}
			}
		}
	}
	return nil
}

// prepare validates the client body and builds the upstream body.
func (k *Kit) prepare(kind string, body []byte) (*call, error) {
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil || req == nil {
		return nil, httpx.BadRequest("body must be a JSON object")
	}
	var id string
	if err := json.Unmarshal(req["model"], &id); err != nil || id == "" {
		return nil, httpx.BadRequest("model is required")
	}
	m, ok := k.model(id)
	if !ok {
		return nil, httpx.NewError(http.StatusNotFound, "model_not_found", fmt.Sprintf("model %q does not exist or is not available", id))
	}
	if m.Kind != kind {
		return nil, httpx.NewError(http.StatusNotFound, "model_not_found", fmt.Sprintf("model %q does not support %s", id, kind))
	}
	allowed := chatFields
	if kind == KindEmbeddings {
		allowed = embeddingFields
	}
	for f := range req {
		if !allowed[f] {
			return nil, unsupported(f, fmt.Sprintf("parameter %q is not supported", f))
		}
	}
	c := &call{model: m, inBytes: int64(len(body))}
	req["model"], _ = json.Marshal(m.UpstreamModel)
	switch kind {
	case KindChat:
		var msgs []json.RawMessage
		if err := json.Unmarshal(req["messages"], &msgs); err != nil || len(msgs) == 0 {
			return nil, httpx.BadRequest("messages must be a non-empty array")
		}
		if !m.AllowNonTextInput {
			if err := checkMessages(msgs); err != nil {
				return nil, err
			}
		}
		if v, ok := req["n"]; ok && !isNull(v) {
			if n, err := positiveInt(v, "n"); err != nil || n != 1 {
				return nil, httpx.BadRequest("n must be 1 (multiple choices are not supported)")
			}
		}
		if v, ok := req["stream"]; ok && !isNull(v) {
			if err := json.Unmarshal(v, &c.stream); err != nil {
				return nil, httpx.BadRequest("stream must be a boolean")
			}
		}
		c.maxOut = m.DefaultMaxOutputTokens
		set := false
		for _, f := range []string{"max_tokens", "max_completion_tokens"} {
			v, ok := req[f]
			if !ok || isNull(v) {
				continue
			}
			n, err := positiveInt(v, f)
			if err != nil {
				return nil, err
			}
			if !set || n < c.maxOut {
				c.maxOut = n
			}
			set = true
		}
		c.maxOut = min(c.maxOut, m.MaxOutputTokens)
		mt, _ := json.Marshal(c.maxOut)
		if v, ok := req["max_completion_tokens"]; ok && !isNull(v) {
			req["max_completion_tokens"] = mt
		}
		if v, ok := req["max_tokens"]; ok && !isNull(v) || !set {
			req["max_tokens"] = mt
		}
		if c.stream {
			opts := map[string]json.RawMessage{}
			if v, ok := req["stream_options"]; ok && !isNull(v) {
				if err := json.Unmarshal(v, &opts); err != nil {
					return nil, httpx.BadRequest("stream_options must be an object")
				}
			}
			if v, ok := opts["include_usage"]; ok {
				_ = json.Unmarshal(v, &c.wantUsage)
			}
			opts["include_usage"] = json.RawMessage("true")
			req["stream_options"], _ = json.Marshal(opts)
		}
	case KindEmbeddings:
		if isNull(req["input"]) {
			return nil, httpx.BadRequest("input is required")
		}
	}
	var err error
	if c.body, err = json.Marshal(req); err != nil {
		return nil, err
	}
	return c, nil
}

// reserve checks the account and reserves the upper-bound cost. ctx must be
// detached from the client: a reservation must never be left without its row.
func (k *Kit) reserve(ctx context.Context, c *call) error {
	amount := Cost(c.inBytes, c.maxOut, c.model.InputPricePerMTok, c.model.OutputPricePerMTok)
	if amount == 0 {
		return nil // free model
	}
	acct := AccountID(c.model.Currency)
	a, err := k.Billing.GetAccount(ctx, c.tenant, acct)
	var he *httpx.Error
	if errors.As(err, &he) && he.Status == http.StatusNotFound || err == nil && a.Currency != c.model.Currency {
		return httpx.NewError(http.StatusPaymentRequired, "billing_account_missing",
			fmt.Sprintf("no billing account %s in currency %s for this tenant", acct, c.model.Currency))
	}
	if err != nil {
		return err
	}
	insufficient := httpx.NewError(http.StatusPaymentRequired, "insufficient_balance",
		fmt.Sprintf("available balance is below the reservation of %d %s for this request (lower max_tokens or top up)", amount, c.model.Currency))
	if a.Available < amount {
		return insufficient
	}
	res, err := k.Billing.Reserve(ctx, c.tenant, "maas:"+c.usageID+":reserve", acct, amount, k.Config().ReservationTTL,
		"maas "+c.usageID+" "+c.model.ID)
	if errors.As(err, &he) && he.Code == "insufficient_funds" {
		return insufficient
	}
	if err != nil {
		return err
	}
	c.reserved, c.rsvID, c.rsvExpires = amount, res.Reservation.ID, res.Reservation.ExpiresAt
	return nil
}

func (k *Kit) insertPending(ctx context.Context, c *call) error {
	state := BillingNone
	if c.rsvID != "" {
		state = BillingReserved
	}
	stream := 0
	if c.stream {
		stream = 1
	}
	return retry(ctx, func(ctx context.Context) error {
		return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO maas_usage(tenant_id,id,key_id,request_id,model,upstream_model,kind,stream,status,currency,
				input_price,output_price,reserved,reservation_id,billing_state,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT (tenant_id,id) DO NOTHING`,
				c.tenant, c.usageID, c.keyID, c.requestID, c.model.ID, c.model.UpstreamModel, c.model.Kind, stream, StatusPending,
				c.model.Currency, c.model.InputPricePerMTok, c.model.OutputPricePerMTok, c.reserved, c.rsvID, state, c.start.UnixMilli())
			return err
		})
	})
}

// outcome is how a call ended.
type outcome struct {
	status         string
	in, out        int64
	estimated      bool
	upstreamStatus int
	errorCode      string
}

// finish settles (charge) or releases the reservation and finalizes the row,
// exactly once per call, on contexts detached from the client. Transient
// failures (store overload, database errors) are retried with backoff for at
// most SettleTimeout and never past the reservation's expiry; a settlement
// that still cannot be written moves the reservation to billing
// reconciliation (MarkUncertain) and the row to status reconciling, so the
// reservation cannot silently expire into free output.
func (k *Kit) finish(parent context.Context, c *call, o outcome, charge bool) {
	if c.finished {
		return
	}
	c.finished = true
	budget := k.SettleTimeout
	if budget <= 0 {
		budget = 30 * time.Second
	}
	deadline := time.Now().Add(budget)
	if c.rsvExpires > 0 {
		if e := time.UnixMilli(c.rsvExpires).Add(-5 * time.Second); e.Before(deadline) {
			deadline = e
		}
	}
	state, cost, capped := BillingNone, int64(0), false
	if charge {
		cost = Cost(o.in, o.out, c.model.InputPricePerMTok, c.model.OutputPricePerMTok)
	} else {
		o.in, o.out = 0, 0
	}
	if c.rsvID != "" {
		note := "maas " + c.usageID + " " + c.model.ID
		ctx, cancel := context.WithDeadline(context.WithoutCancel(parent), deadline)
		var err error
		if charge {
			if cost > c.reserved {
				cost, capped = c.reserved, true
			}
			state = BillingSettled
			err = retry(ctx, func(ctx context.Context) error {
				_, err := k.Billing.Settle(ctx, c.tenant, "maas:"+c.usageID+":settle", c.rsvID, cost, note)
				return err
			})
		} else {
			state = BillingReleased
			err = retry(ctx, func(ctx context.Context) error {
				_, err := k.Billing.Release(ctx, c.tenant, "maas:"+c.usageID+":release", c.rsvID, note)
				return err
			})
		}
		cancel()
		if err != nil {
			k.log().Error("maas billing finalize failed", "usage_id", c.usageID, "tenant", c.tenant, "want", state, "err", err)
			state, cost = k.billingTruth(parent, c, charge && !definitive(err), cost, note)
			if state == BillingUncertain {
				o.status = StatusReconciling
			}
		}
	}
	if state != BillingSettled {
		cost = 0
	}
	now := k.now()
	var fin any = now.UnixMilli()
	if o.status == StatusReconciling {
		fin = nil
	}
	ctx, cancel := detached(parent, 15*time.Second)
	defer cancel()
	err := retry(ctx, func(ctx context.Context) error {
		return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE maas_usage SET status=?, estimated=?, capped=?, input_tokens=?, output_tokens=?, cost=?,
				billing_state=?, upstream_status=?, error_code=?, latency_ms=?, finished_at=? WHERE tenant_id=? AND id=? AND status=?`,
				o.status, b2i(o.estimated), b2i(capped), o.in, o.out, cost, state, o.upstreamStatus, o.errorCode,
				now.Sub(c.start).Milliseconds(), fin, c.tenant, c.usageID, StatusPending)
			return err
		})
	})
	if err != nil {
		// The row stays pending; Maintain finalizes it from the reservation.
		k.log().Error("maas usage finalize failed; maintenance will finalize it", "usage_id", c.usageID, "tenant", c.tenant, "err", err)
	}
}

// billingTruth is called when Settle/Release did not succeed. It reads the
// reservation (an earlier attempt may have committed); if it is still
// reserved and we meant to charge, it is marked uncertain for operator
// reconciliation. It returns the row's billing state and cost.
func (k *Kit) billingTruth(parent context.Context, c *call, markUncertain bool, cost int64, note string) (string, int64) {
	ctx, cancel := detached(parent, 15*time.Second)
	defer cancel()
	var r = struct {
		status  string
		settled int64
	}{}
	err := retry(ctx, func(ctx context.Context) error {
		rsv, err := k.Billing.GetReservation(ctx, c.tenant, c.rsvID)
		if err == nil {
			r.status = rsv.Status
			if rsv.SettledAmount != nil {
				r.settled = *rsv.SettledAmount
			}
		}
		return err
	})
	if err == nil {
		switch r.status {
		case billing.StatusSettled:
			return BillingSettled, r.settled
		case billing.StatusReleased, billing.StatusExpired:
			return BillingReleased, 0
		case billing.StatusReconciling:
			return BillingUncertain, 0
		}
	}
	if !markUncertain {
		return BillingError, 0 // release failed: the reservation expires (released)
	}
	err = retry(ctx, func(ctx context.Context) error {
		_, err := k.Billing.MarkUncertain(ctx, c.tenant, "maas:"+c.usageID+":uncertain", c.rsvID,
			fmt.Sprintf("%s: settle of %d failed; usage row %s", note, cost, c.usageID))
		return err
	})
	if err != nil {
		k.log().Error("maas mark uncertain failed; reservation will expire", "usage_id", c.usageID, "tenant", c.tenant, "err", err)
		return BillingError, 0
	}
	return BillingUncertain, 0
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// upstreamError maps an upstream failure status to the client error.
func upstreamError(status int, msg string, retryAfter string) *httpx.Error {
	if msg == "" {
		msg = http.StatusText(status)
	}
	msg = "upstream: " + msg
	switch {
	case status == http.StatusTooManyRequests:
		e := httpx.NewError(http.StatusTooManyRequests, "upstream_rate_limited", msg)
		if s, err := strconv.Atoi(retryAfter); err == nil && s > 0 && s < 3600 {
			e.RetryAfter = time.Duration(s) * time.Second
		} else {
			e.RetryAfter = time.Second
		}
		return e
	case status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusRequestEntityTooLarge ||
		status == http.StatusUnprocessableEntity:
		return httpx.NewError(http.StatusBadRequest, "upstream_invalid_request", msg)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		// The gateway's own upstream credential failed: not the caller's fault.
		return httpx.NewError(http.StatusBadGateway, "upstream_error", "upstream: credentials rejected")
	}
	return httpx.NewError(http.StatusBadGateway, "upstream_error", msg)
}

// upstreamMessage extracts error.message (or a string error) from a body.
func upstreamMessage(b []byte) string {
	var env struct {
		Error json.RawMessage `json:"error"`
	}
	msg := ""
	if json.Unmarshal(b, &env) == nil && len(env.Error) > 0 {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(env.Error, &e) == nil && e.Message != "" {
			msg = e.Message
		} else {
			_ = json.Unmarshal(env.Error, &msg)
		}
	}
	if len(msg) > 500 {
		msg = msg[:500]
	}
	return msg
}

// do runs a prepared and reserved call against the upstream and writes the
// client response. Errors returned have not written anything to w. Every path,
// including a panic, finalizes the call (deferred guard).
func (k *Kit) do(w http.ResponseWriter, r *http.Request, c *call, path string) error {
	defer func() {
		p := recover()
		if !c.finished {
			o := outcome{status: StatusFailed, errorCode: "internal_error"}
			charge := false
			if c.upstreamOK && c.stream {
				o = outcome{status: StatusInterrupted, estimated: true, errorCode: "internal_error",
					in: estimateTokens(c.inBytes), out: estimateTokens(c.outBytes)}
				charge = true
			}
			k.finish(r.Context(), c, o, charge)
		}
		if p != nil {
			panic(p)
		}
	}()
	cfg := k.Config()
	if c.model.APIKeyRef != "" {
		s, err := config.ResolveSecret(c.model.APIKeyRef)
		if err != nil {
			k.log().Error("maas upstream credential unavailable", "model", c.model.ID, "err", err)
			k.finish(r.Context(), c, outcome{status: StatusFailed, errorCode: "upstream_credentials"}, false)
			return httpx.NewError(http.StatusBadGateway, "upstream_error", "upstream credentials unavailable")
		}
		c.apiSecret = s
	}
	// A stream is tied to the client (a disconnect closes the upstream); a
	// non-stream call is detached so its usage is known even if the client left.
	parent := r.Context()
	if !c.stream {
		parent = context.WithoutCancel(parent)
	}
	ctx, cancel := context.WithTimeout(parent, cfg.UpstreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.model.BaseURL, "/")+path, bytes.NewReader(c.body))
	if err != nil {
		k.finish(r.Context(), c, outcome{status: StatusFailed, errorCode: "upstream_error"}, false)
		return httpx.NewError(http.StatusBadGateway, "upstream_error", "invalid upstream url")
	}
	// Only the gateway's own headers: client headers (Authorization, cookies,
	// hop-by-hop headers) are never forwarded.
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "gostack-maas")
	if c.stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if c.apiSecret != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiSecret)
	}
	resp, err := k.Client.Do(req)
	if err != nil {
		return k.failBeforeOutput(r, ctx, c, 0, "upstream_error", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		msg := redact(upstreamMessage(b), c.apiSecret)
		k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: resp.StatusCode, errorCode: fmt.Sprintf("upstream_%d", resp.StatusCode)}, false)
		return upstreamError(resp.StatusCode, msg, resp.Header.Get("Retry-After"))
	}
	if c.stream {
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(ct), "text/event-stream") {
			// A stream was requested but the upstream answered something else
			// (typically a JSON error with status 200): failure, not charged.
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			msg := redact(upstreamMessage(b), c.apiSecret)
			if msg == "" {
				msg = "expected text/event-stream, got " + ct
			}
			k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: resp.StatusCode, errorCode: "upstream_bad_response"}, false)
			return httpx.NewError(http.StatusBadGateway, "upstream_error", "upstream: "+msg)
		}
		c.upstreamOK = true
		k.relayStream(w, r, ctx, c, resp)
		return nil
	}
	return k.relayJSON(w, r, ctx, c, resp)
}

// failBeforeOutput handles a transport error before the upstream answered:
// release, row failed.
func (k *Kit) failBeforeOutput(r *http.Request, ctx context.Context, c *call, status int, code string, err error) error {
	switch {
	case c.stream && r.Context().Err() != nil:
		k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: status, errorCode: "client_closed"}, false)
		return errClientGone
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: status, errorCode: "upstream_timeout"}, false)
		return httpx.NewError(http.StatusGatewayTimeout, "upstream_timeout", "upstream did not answer within maas.upstream_timeout")
	}
	k.log().Warn("maas upstream request failed", "model", c.model.ID, "usage_id", c.usageID, "err", redact(err.Error(), c.apiSecret))
	k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: status, errorCode: code}, false)
	return httpx.NewError(http.StatusBadGateway, "upstream_error", "upstream unavailable")
}

type usage struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
}

// tokens returns exact token counts if the usage object is complete.
func (u *usage) tokens(kind string) (in, out int64, ok bool) {
	if u == nil || u.PromptTokens == nil || *u.PromptTokens < 0 {
		return 0, 0, false
	}
	if kind == KindChat {
		if u.CompletionTokens == nil || *u.CompletionTokens < 0 {
			return 0, 0, false
		}
		out = *u.CompletionTokens
	}
	return *u.PromptTokens, out, true
}

// contentBytes counts delivered text in choices[].message|delta: content,
// reasoning_content, refusal and tool call arguments.
func contentBytes(choices json.RawMessage) int64 {
	var cs []map[string]json.RawMessage
	if json.Unmarshal(choices, &cs) != nil {
		return 0
	}
	var n int64
	for _, ch := range cs {
		for _, f := range []string{"message", "delta"} {
			var m struct {
				Content          *string `json:"content"`
				ReasoningContent *string `json:"reasoning_content"`
				Refusal          *string `json:"refusal"`
				ToolCalls        []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			}
			if json.Unmarshal(ch[f], &m) != nil {
				continue
			}
			for _, s := range []*string{m.Content, m.ReasoningContent, m.Refusal} {
				if s != nil {
					n += int64(len(*s))
				}
			}
			for _, tc := range m.ToolCalls {
				n += int64(len(tc.Function.Name) + len(tc.Function.Arguments))
			}
		}
	}
	return n
}

var errBadJSON = errors.New("not a JSON object")

// topLevel scans a JSON object once and returns the byte spans of the values
// of the wanted top-level keys (the span may include the ':' and whitespace).
// Other values are skipped through one reused buffer, so the body is not
// decoded into a map and re-encoded.
func topLevel(b []byte, want ...string) (map[string][2]int, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errBadJSON
	}
	out := map[string][2]int{}
	var skip json.RawMessage
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := t.(string)
		if !ok {
			return nil, errBadJSON
		}
		start := int(dec.InputOffset())
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
		for _, w := range want {
			if w == key {
				out[key] = [2]int{start, int(dec.InputOffset())}
			}
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, errBadJSON
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errBadJSON
	}
	return out, nil
}

func spanValue(b []byte, s [2]int, ok bool) []byte {
	if !ok {
		return nil
	}
	v := bytes.TrimSpace(b[s[0]:s[1]])
	return bytes.TrimSpace(bytes.TrimPrefix(v, []byte(":")))
}

func (k *Kit) relayJSON(w http.ResponseWriter, r *http.Request, ctx context.Context, c *call, resp *http.Response) error {
	limit := k.Config().MaxResponseBytes
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return k.failBeforeOutput(r, ctx, c, resp.StatusCode, "upstream_bad_response", err)
	}
	bad := func(code, msg string) error {
		k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: resp.StatusCode, errorCode: code}, false)
		return httpx.NewError(http.StatusBadGateway, "upstream_error", msg)
	}
	if int64(len(b)) > limit {
		return bad("upstream_too_large", "upstream response exceeds maas.max_response_bytes")
	}
	spans, err := topLevel(b, "model", "usage", "error", "choices")
	if err != nil {
		return bad("upstream_bad_response", "upstream returned an invalid response")
	}
	if e := spanValue(b, spans["error"], hasKey(spans, "error")); len(e) > 0 && !isNull(e) {
		// 200 with an error object: the upstream failed; not charged.
		msg := redact(upstreamMessage(b), c.apiSecret)
		if msg == "" {
			msg = "error"
		}
		return bad("upstream_error_body", "upstream: "+msg)
	}
	c.upstreamOK = true
	var u *usage
	_ = json.Unmarshal(spanValue(b, spans["usage"], hasKey(spans, "usage")), &u)
	o := outcome{status: StatusSucceeded, upstreamStatus: resp.StatusCode}
	var ok bool
	if o.in, o.out, ok = u.tokens(c.model.Kind); !ok {
		o.estimated = true
		o.in = estimateTokens(c.inBytes)
		o.out = estimateTokens(contentBytes(spanValue(b, spans["choices"], hasKey(spans, "choices"))))
		if c.model.Kind == KindEmbeddings {
			o.out = 0
		}
	}
	// Charged once the upstream produced the response, before delivery (the
	// call ran detached from the client, so a client that left is charged too).
	k.finish(r.Context(), c, o, true)
	parts := [][]byte{b}
	if s, ok := spans["model"]; ok {
		model, _ := json.Marshal(c.model.ID)
		parts = [][]byte{b[:s[0]], []byte(":"), model, b[s[1]:]}
	}
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(n))
	w.Header().Set("X-Usage-Id", c.usageID)
	w.WriteHeader(http.StatusOK)
	for _, p := range parts {
		if _, err := w.Write(p); err != nil {
			break
		}
	}
	return nil
}

func hasKey(m map[string][2]int, k string) bool { _, ok := m[k]; return ok }

// testHookChunk, when set by tests, runs after each forwarded stream chunk.
var testHookChunk atomic.Pointer[func()]

// relayStream forwards SSE chunks as they arrive (flushing each one), parses
// the final usage chunk and settles. Once the upstream accepted the request
// (2xx event stream), a client disconnect or missing usage is charged by
// estimate (input estimate + output delivered so far); upstream failures
// before any output are released.
func (k *Kit) relayStream(w http.ResponseWriter, r *http.Request, ctx context.Context, c *call, resp *http.Response) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Usage-Id", c.usageID)
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	var (
		u         *usage
		clientErr bool
		errCode   string
	)
	model, _ := json.Marshal(c.model.ID)
	write := func(p []byte) bool {
		if _, err := w.Write(p); err != nil {
			clientErr = true
			return false
		}
		if err := rc.Flush(); err != nil {
			clientErr = true
			return false
		}
		return true
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 4096), k.Config().MaxStreamLineBytes)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[5:])
		if string(data) == "[DONE]" {
			write([]byte("data: [DONE]\n\n"))
			break
		}
		var chunk map[string]json.RawMessage
		if json.Unmarshal(data, &chunk) != nil || chunk == nil {
			continue
		}
		if e, ok := chunk["error"]; ok && !isNull(e) {
			errCode = "upstream_stream_error"
			msg := redact(upstreamMessage(data), c.apiSecret)
			write(sseError("upstream_error", "upstream: "+msg))
			break
		}
		if v, ok := chunk["usage"]; ok {
			if !isNull(v) {
				_ = json.Unmarshal(v, &u)
			}
			if !c.wantUsage {
				delete(chunk, "usage")
				var cs []json.RawMessage
				if isNull(chunk["choices"]) || json.Unmarshal(chunk["choices"], &cs) == nil && len(cs) == 0 {
					continue // the usage-only chunk the client did not ask for
				}
			}
		}
		if isNull(chunk["choices"]) {
			chunk["choices"] = json.RawMessage("[]") // clients index choices unconditionally
		}
		c.outBytes += contentBytes(chunk["choices"])
		if _, ok := chunk["model"]; ok {
			chunk["model"] = model
		}
		b, err := json.Marshal(chunk)
		if err != nil {
			continue
		}
		if !write(append(append([]byte("data: "), b...), '\n', '\n')) {
			break
		}
		if f := testHookChunk.Load(); f != nil {
			(*f)()
		}
	}
	scanErr := sc.Err()
	clientGone := clientErr || r.Context().Err() != nil
	if clientGone {
		resp.Body.Close() // stop the upstream generating for nobody
	}
	timedOut := !clientGone && errors.Is(ctx.Err(), context.DeadlineExceeded)
	switch {
	case clientGone:
		errCode = "client_closed"
	case timedOut:
		errCode = "upstream_timeout"
		write(sseError("upstream_timeout", "upstream did not finish within maas.upstream_timeout"))
	case scanErr != nil && errCode == "":
		errCode = "upstream_error"
		write(sseError("upstream_error", "upstream stream broken"))
	}
	o := outcome{status: StatusSucceeded, upstreamStatus: resp.StatusCode, errorCode: errCode}
	if errCode != "" {
		o.status = StatusInterrupted
	}
	in, out, exact := u.tokens(KindChat)
	switch {
	case exact:
		o.in, o.out = in, out
	case errCode != "" && !clientGone && c.outBytes == 0:
		// The upstream failed before producing anything: not charged.
		o.status = StatusFailed
		k.finish(r.Context(), c, o, false)
		return
	default:
		// Missing usage or a client that left: the upstream accepted the
		// request, so at least the input estimate is charged.
		o.estimated = true
		o.in, o.out = estimateTokens(c.inBytes), estimateTokens(c.outBytes)
	}
	k.finish(r.Context(), c, o, true)
}

func sseError(code, msg string) []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "api_error", "code": code}})
	return append(append([]byte("data: "), b...), '\n', '\n')
}

// newCall builds a call for an authenticated request.
func newCall(r *http.Request, key auth.APIKey, c *call) {
	c.tenant, c.keyID, c.requestID = key.TenantID, key.ID, httpx.RequestID(r.Context())
	c.usageID = httpx.RandomID("use_")
}
