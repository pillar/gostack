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
	"time"

	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/core/httpx"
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

	usageID   string
	reserved  int64
	rsvID     string
	start     time.Time
	apiSecret string
}

// finalizeCtx keeps billing and bookkeeping alive after the client left.
func finalizeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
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
	c := &call{model: m, inBytes: int64(len(body))}
	req["model"], _ = json.Marshal(m.UpstreamModel)
	switch kind {
	case KindChat:
		var msgs []json.RawMessage
		if err := json.Unmarshal(req["messages"], &msgs); err != nil || len(msgs) == 0 {
			return nil, httpx.BadRequest("messages must be a non-empty array")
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
		if _, ok := req["max_completion_tokens"]; ok && !isNull(req["max_completion_tokens"]) {
			req["max_completion_tokens"] = mt
		}
		if _, ok := req["max_tokens"]; ok && !isNull(req["max_tokens"]) || !set {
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
		if v, ok := req["stream"]; ok && string(v) == "true" {
			return nil, httpx.BadRequest("embeddings do not stream")
		}
	}
	var err error
	if c.body, err = json.Marshal(req); err != nil {
		return nil, err
	}
	return c, nil
}

// reserve checks the account and reserves the upper-bound cost.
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
	c.reserved, c.rsvID = amount, res.Reservation.ID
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
	return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO maas_usage(tenant_id,id,key_id,request_id,model,upstream_model,kind,stream,status,currency,
			input_price,output_price,reserved,reservation_id,billing_state,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			c.tenant, c.usageID, c.keyID, c.requestID, c.model.ID, c.model.UpstreamModel, c.model.Kind, stream, StatusPending,
			c.model.Currency, c.model.InputPricePerMTok, c.model.OutputPricePerMTok, c.reserved, c.rsvID, state, c.start.UnixMilli())
		return err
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

// finish settles (charge) or releases the reservation and finalizes the row.
// It runs on a context detached from the client.
func (k *Kit) finish(parent context.Context, c *call, o outcome, charge bool) {
	ctx, cancel := finalizeCtx(parent)
	defer cancel()
	state, cost, capped := BillingNone, int64(0), false
	if charge {
		cost = Cost(o.in, o.out, c.model.InputPricePerMTok, c.model.OutputPricePerMTok)
	} else {
		o.in, o.out = 0, 0
	}
	if c.rsvID != "" {
		var err error
		note := "maas " + c.usageID + " " + c.model.ID
		if charge {
			if cost > c.reserved {
				cost, capped = c.reserved, true
			}
			state = BillingSettled
			_, err = k.Billing.Settle(ctx, c.tenant, "maas:"+c.usageID+":settle", c.rsvID, cost, note)
		} else {
			state = BillingReleased
			_, err = k.Billing.Release(ctx, c.tenant, "maas:"+c.usageID+":release", c.rsvID, note)
		}
		if err != nil {
			k.log().Error("maas billing finalize failed; reservation will expire", "usage_id", c.usageID, "tenant", c.tenant,
				"state", state, "err", err)
			state = BillingError
		}
	}
	if state != BillingSettled {
		cost = 0
	}
	now := k.now()
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE maas_usage SET status=?, estimated=?, capped=?, input_tokens=?, output_tokens=?, cost=?,
			billing_state=?, upstream_status=?, error_code=?, latency_ms=?, finished_at=? WHERE tenant_id=? AND id=? AND status=?`,
			o.status, b2i(o.estimated), b2i(capped), o.in, o.out, cost, state, o.upstreamStatus, o.errorCode,
			now.Sub(c.start).Milliseconds(), now.UnixMilli(), c.tenant, c.usageID, StatusPending)
		return err
	})
	if err != nil {
		k.log().Error("maas usage finalize failed", "usage_id", c.usageID, "tenant", c.tenant, "err", err)
	}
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

// upstreamMessage extracts error.message (or a short body) from an upstream error body.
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
// client response. Errors returned have not written anything to w.
func (k *Kit) do(w http.ResponseWriter, r *http.Request, c *call, path string) error {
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
	ctx, cancel := context.WithTimeout(r.Context(), cfg.UpstreamTimeout)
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
		return k.failBeforeOutput(r, ctx, c, 0, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		msg := redact(upstreamMessage(b), c.apiSecret)
		k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: resp.StatusCode, errorCode: fmt.Sprintf("upstream_%d", resp.StatusCode)}, false)
		return upstreamError(resp.StatusCode, msg, resp.Header.Get("Retry-After"))
	}
	if c.stream {
		k.relayStream(w, r, ctx, c, resp)
		return nil
	}
	return k.relayJSON(w, r, ctx, c, resp)
}

// failBeforeOutput handles a transport error before anything was delivered:
// release, row failed.
func (k *Kit) failBeforeOutput(r *http.Request, ctx context.Context, c *call, status int, err error) error {
	switch {
	case r.Context().Err() != nil:
		k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: status, errorCode: "client_closed"}, false)
		return errClientGone
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: status, errorCode: "upstream_timeout"}, false)
		return httpx.NewError(http.StatusGatewayTimeout, "upstream_timeout", "upstream did not answer within maas.upstream_timeout")
	}
	k.log().Warn("maas upstream request failed", "model", c.model.ID, "usage_id", c.usageID, "err", redact(err.Error(), c.apiSecret))
	k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: status, errorCode: "upstream_error"}, false)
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

func (k *Kit) relayJSON(w http.ResponseWriter, r *http.Request, ctx context.Context, c *call, resp *http.Response) error {
	limit := k.Config().MaxResponseBytes
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return k.failBeforeOutput(r, ctx, c, resp.StatusCode, err)
	}
	var body map[string]json.RawMessage
	if int64(len(b)) > limit || json.Unmarshal(b, &body) != nil || body == nil {
		k.finish(r.Context(), c, outcome{status: StatusFailed, upstreamStatus: resp.StatusCode, errorCode: "upstream_bad_response"}, false)
		return httpx.NewError(http.StatusBadGateway, "upstream_error", "upstream returned an invalid or too large response")
	}
	var u *usage
	_ = json.Unmarshal(body["usage"], &u)
	o := outcome{status: StatusSucceeded, upstreamStatus: resp.StatusCode}
	var ok bool
	if o.in, o.out, ok = u.tokens(c.model.Kind); !ok {
		o.estimated = true
		o.in = estimateTokens(c.inBytes)
		o.out = estimateTokens(contentBytes(body["choices"]))
		if c.model.Kind == KindEmbeddings {
			o.out = 0
		}
	}
	if _, ok := body["model"]; ok {
		body["model"], _ = json.Marshal(c.model.ID)
	}
	out, err := json.Marshal(body)
	if err != nil {
		return err
	}
	// Charged once the upstream produced the response, before delivery.
	k.finish(r.Context(), c, o, true)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Usage-Id", c.usageID)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(out, '\n'))
	return nil
}

// relayStream forwards SSE chunks as they arrive (flushing each one), parses
// the final usage chunk and settles. Output delivered before a cut is
// charged by estimate.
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
		outBytes  int64
		done      bool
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
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[5:])
		if string(data) == "[DONE]" {
			done = true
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
				if json.Unmarshal(chunk["choices"], &cs) == nil && len(cs) == 0 {
					continue // the usage-only chunk the client did not ask for
				}
			}
		}
		outBytes += contentBytes(chunk["choices"])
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
	}
	scanErr := sc.Err()
	clientGone := clientErr || r.Context().Err() != nil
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
	in, out, exact := u.tokens(KindChat)
	if errCode != "" {
		o.status = StatusInterrupted
	}
	_ = done // a stream ending without [DONE] but cleanly (EOF) counts as complete
	switch {
	case exact:
		o.in, o.out = in, out
	case errCode != "" && outBytes == 0:
		// Nothing delivered: not charged.
		o.status = StatusFailed
		k.finish(r.Context(), c, o, false)
		return
	default:
		o.estimated = true
		o.in, o.out = estimateTokens(c.inBytes), estimateTokens(outBytes)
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
