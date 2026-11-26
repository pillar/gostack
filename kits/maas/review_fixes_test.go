package maas_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/kits/maas"
	"github.com/pillar/gostack/modules/billing"
)

func (e *env) rsvStatus(tenant, id string) string {
	e.t.Helper()
	r, err := e.b.GetReservation(context.Background(), tenant, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Status
}

// Review 1: transient store overload on Settle is retried with backoff.
func TestSettleRetriesOnOverload(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	e.fl.settleFails = 3
	r := e.do("POST", "/v1/chat/completions", e.key("A"), chatBody("gpt", ""))
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	u := e.usage("A", r.hdr.Get("X-Usage-Id"))
	if u.Status != maas.StatusSucceeded || u.Cost != 20 || u.BillingState != maas.BillingSettled || e.fl.settleCalls != 4 {
		t.Fatalf("usage %+v after %d settle calls", u, e.fl.settleCalls)
	}
	if a := e.account("A"); a.Available != 100000-20 || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	e.reconcile("A")
}

// Review 1: a settlement that keeps failing moves the reservation to billing
// reconciliation (it cannot expire into free output) and the row to
// reconciling; after the operator resolves it, Maintain finalizes the row.
func TestSettlePersistentFailureReconciles(t *testing.T) {
	e := newEnv(t, nil)
	e.k.SettleTimeout = 300 * time.Millisecond
	e.fund("A", 100000)
	e.fl.settleFails = -1
	r := e.do("POST", "/v1/chat/completions", e.key("A"), chatBody("gpt", ""))
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	id := r.hdr.Get("X-Usage-Id")
	u := e.usage("A", id)
	if u.Status != maas.StatusReconciling || u.BillingState != maas.BillingUncertain || u.Cost != 0 || u.InputTokens != 10 || u.FinishedAt != nil {
		t.Fatalf("usage %+v", u)
	}
	if s := e.rsvStatus("A", u.ReservationID); s != billing.StatusReconciling {
		t.Fatalf("reservation %s", s)
	}
	// Reconciling reservations are never expired by the sweeper.
	if err := e.b.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.k.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if u := e.usage("A", id); u.Status != maas.StatusReconciling {
		t.Fatalf("unresolved row changed: %+v", u)
	}
	if _, err := e.b.ResolveReconciliation(context.Background(), "A", "op-1", u.ReservationID, "settle", 20, "upstream usage 10/5"); err != nil {
		t.Fatal(err)
	}
	if err := e.k.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	u = e.usage("A", id)
	if u.Status != maas.StatusSucceeded || u.Cost != 20 || u.BillingState != maas.BillingSettled || u.FinishedAt == nil {
		t.Fatalf("resolved row %+v", u)
	}
	if a := e.account("A"); a.Available != 100000-20 || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	e.reconcile("A")
}

// Review 1: Maintain finalizes stale pending rows from their reservation:
// settled -> cost from billing; still reserved -> abandoned.
func TestMaintainFinalizesFromReservation(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	ctx := context.Background()
	acct := maas.AccountID("USD")
	r1, err := e.b.Reserve(ctx, "A", "r1", acct, 50, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.b.Settle(ctx, "A", "s1", r1.Reservation.ID, 15, ""); err != nil {
		t.Fatal(err)
	}
	r2, err := e.b.Reserve(ctx, "A", "r2", acct, 50, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).UnixMilli()
	for id, rsv := range map[string]string{"use_settled": r1.Reservation.ID, "use_open": r2.Reservation.ID} {
		if err := e.k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO maas_usage(tenant_id,id,key_id,request_id,model,upstream_model,kind,status,currency,input_price,output_price,reserved,reservation_id,billing_state,created_at)
				VALUES('A',?,'k','r','gpt','up-ok','chat','pending','USD',1,1,50,?,'reserved',?)`, id, rsv, old)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.k.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if u := e.usage("A", "use_settled"); u.Status != maas.StatusSucceeded || u.Cost != 15 || u.BillingState != maas.BillingSettled ||
		u.ErrorCode != "finalized_by_maintenance" {
		t.Fatalf("settled row %+v", u)
	}
	if u := e.usage("A", "use_open"); u.Status != maas.StatusAbandoned || u.Cost != 0 || u.BillingState != maas.BillingReserved {
		t.Fatalf("open row %+v", u)
	}
}

// Review 2: a non-stream call runs detached from the client; a client that
// leaves after the upstream accepted the request is charged exactly.
func TestNonStreamClientDisconnectStillCharged(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(chatBody("block", "")))
	req.Header.Set("Authorization", "Bearer "+e.key("A"))
	done := make(chan error, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			res.Body.Close()
		}
		done <- err
	}()
	<-e.up.received
	cancel()
	<-done
	close(e.up.block)
	rows := e.waitRows("A", 1)
	u := e.waitFinal("A", rows[0].ID)
	if u.Status != maas.StatusSucceeded || u.Cost != 20 || u.Estimated {
		t.Fatalf("usage %+v", u)
	}
	if a := e.account("A"); a.Available != 100000-20 || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
}

func (e *env) waitRows(tenant string, n int) []maas.UsageRecord {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rows, _, err := e.k.Usage(context.Background(), tenant, maas.Filter{})
		if err != nil {
			e.t.Fatal(err)
		}
		if len(rows) >= n {
			return rows
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("fewer than %d usage rows", n)
	return nil
}

// Review 2: once the upstream accepted a stream (2xx event stream), a client
// disconnect before any output still charges the input estimate.
func TestStreamDisconnectBeforeOutputChargesInput(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	body := chatBody("headers", `,"stream":true`)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.key("A"))
	res, err := http.DefaultClient.Do(req) // returns once the gateway flushed the headers
	if err != nil {
		t.Fatal(err)
	}
	id := res.Header.Get("X-Usage-Id")
	cancel()
	res.Body.Close()
	u := e.waitFinal("A", id)
	in := int64((len(body) + 3) / 4)
	if u.Status != maas.StatusInterrupted || u.ErrorCode != "client_closed" || !u.Estimated || u.InputTokens != in || u.OutputTokens != 0 || u.Cost != in {
		t.Fatalf("usage %+v (in %d)", u, in)
	}
	if a := e.account("A"); a.Available != 100000-in || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	e.reconcile("A")
}

// Review 3: fields outside the allowlist and non-text content are refused
// (400 unsupported_parameter with param) unless the model allows them.
func TestRequestAllowlist(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	img := `,"messages":[{"role":"user","content":[{"type":"text","text":"what is this"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]`
	for name, c := range map[string]struct{ path, body, param string }{
		"audio output":       {"/v1/chat/completions", chatBody("gpt", `,"modalities":["text","audio"]`), "modalities"},
		"prediction":         {"/v1/chat/completions", chatBody("gpt", `,"prediction":{"type":"content","content":"x"}`), "prediction"},
		"legacy functions":   {"/v1/chat/completions", chatBody("gpt", `,"functions":[]`), "functions"},
		"image part":         {"/v1/chat/completions", `{"model":"gpt"` + img + `}`, "messages[0].content[1].type"},
		"audio message":      {"/v1/chat/completions", `{"model":"gpt","messages":[{"role":"assistant","audio":{"id":"a1"}}]}`, "messages[0].audio"},
		"embeddings unknown": {"/v1/embeddings", `{"model":"embed","input":"x","foo":1}`, "foo"},
	} {
		r := e.do("POST", c.path, key, c.body)
		if r.status != 400 || r.code(t) != "unsupported_parameter" || r.json(t)["error"].(map[string]any)["param"] != c.param {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if e.up.count() != 0 {
		t.Fatal("refused requests reached the upstream")
	}
	ok := []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"gpt","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"temperature":0.2,"seed":1,"tools":[],"user":"u"}`},
		{"/v1/chat/completions", `{"model":"vision"` + img + `}`},
		{"/v1/embeddings", `{"model":"embed","input":["a","b"],"encoding_format":"float","dimensions":8}`},
	}
	for _, c := range ok {
		if r := e.do("POST", c.path, key, c.body); r.status != 200 {
			t.Errorf("%s: %d %s", c.body, r.status, r.body)
		}
	}
}

// Review 4: the tenant's slot is taken before the body is read and a slow body
// is cut after maas.body_read_timeout, releasing the slot.
func TestSlowBodyHoldsTenantSlotAndTimesOut(t *testing.T) {
	e := newEnv(t, func(c *config.MaasConfig) {
		c.MaxConcurrentPerTenant = 1
		c.BodyReadTimeout = 300 * time.Millisecond
	})
	e.fund("A", 100000)
	key := e.key("A")
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 200\r\n\r\n{\"model\":", key)
	time.Sleep(100 * time.Millisecond) // the slow request holds the slot
	if r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", "")); r.status != 429 || r.code(t) != "concurrency_limit_exceeded" {
		t.Fatalf("second request: %d %s", r.status, r.body)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Error struct{ Code string } }
	_ = json.NewDecoder(res.Body).Decode(&env)
	if res.StatusCode != 408 || env.Error.Code != "body_read_timeout" {
		t.Fatalf("slow body: %d %+v", res.StatusCode, env)
	}
	if r := e.do("POST", "/v1/chat/completions", key, chatBody("gpt", "")); r.status != 200 {
		t.Fatalf("slot not released: %d %s", r.status, r.body)
	}
	if e.up.count() != 1 {
		t.Fatalf("upstream calls %d", e.up.count())
	}
}

// Review 5: a 200 whose body is an error object, and a stream request answered
// with a non-SSE body, are upstream failures: released, 502, not charged.
func TestUpstream200ErrorAndNonSSEReleased(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	for _, extra := range []string{"", `,"stream":true`} {
		r := e.do("POST", "/v1/chat/completions", key, chatBody("err200", extra))
		if r.status != 502 || r.code(t) != "upstream_error" || strings.Contains(string(r.body), upstreamKey) {
			t.Fatalf("%q: %d %s", extra, r.status, r.body)
		}
	}
	rows := e.waitRows("A", 2)
	for _, u := range rows {
		if u.Status != maas.StatusFailed || u.Cost != 0 || u.BillingState != maas.BillingReleased {
			t.Fatalf("usage %+v", u)
		}
	}
	if a := e.account("A"); a.Available != 100000 || a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
}

// Review 6: a client that leaves while the reservation is being made does not
// orphan it (reserve runs detached); the non-stream call completes and settles.
func TestReserveDetachedFromClient(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	e.fl.reserveGate, e.fl.reserveEntered = make(chan struct{}), make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(chatBody("gpt", "")))
	req.Header.Set("Authorization", "Bearer "+e.key("A"))
	done := make(chan struct{})
	go func() {
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
		close(done)
	}()
	<-e.fl.reserveEntered
	cancel()
	<-done
	close(e.fl.reserveGate)
	u := e.waitFinal("A", e.waitRows("A", 1)[0].ID)
	if u.Status != maas.StatusSucceeded || u.Cost != 20 {
		t.Fatalf("usage %+v", u)
	}
	if a := e.account("A"); a.Reserved != 0 || a.Available != 100000-20 {
		t.Fatalf("account %+v", a)
	}
}

// Review 6: a panic while relaying a stream still finalizes the call (the
// deferred guard charges the estimate of what the upstream accepted).
func TestPanicMidStreamStillFinalizes(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	maas.SetChunkHook(func() { panic("boom in relay") })
	t.Cleanup(func() { maas.SetChunkHook(nil) })
	body := chatBody("gpt", `,"stream":true`)
	req, _ := http.NewRequest("POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.key("A"))
	if res, err := http.DefaultClient.Do(req); err == nil {
		_, _ = bufio.NewReader(res.Body).ReadString(0)
		res.Body.Close()
	}
	u := e.waitFinal("A", e.waitRows("A", 1)[0].ID)
	in := int64((len(body) + 3) / 4)
	// "Hel" (3 bytes) was forwarded before the panic -> 1 output token.
	if u.Status != maas.StatusInterrupted || u.ErrorCode != "internal_error" || !u.Estimated || u.Cost != in+2 {
		t.Fatalf("usage %+v (in %d)", u, in)
	}
	if a := e.account("A"); a.Reserved != 0 {
		t.Fatalf("account %+v", a)
	}
	e.reconcile("A")
}

// Review 7: the non-stream response cap and the stream line cap; the model
// rewrite keeps the upstream bytes (formatting, nested keys) intact.
func TestResponseCapsAndModelRewrite(t *testing.T) {
	e := newEnv(t, func(c *config.MaasConfig) { c.MaxResponseBytes = 4096; c.MaxStreamLineBytes = 4096 })
	e.fund("A", 100000)
	key := e.key("A")
	r := e.do("POST", "/v1/chat/completions", key, chatBody("big", ""))
	if r.status != 502 || r.code(t) != "upstream_error" {
		t.Fatalf("big: %d %s", r.status, r.body)
	}
	if u := e.usage("A", e.waitRows("A", 1)[0].ID); u.Status != maas.StatusFailed || u.ErrorCode != "upstream_too_large" || u.Cost != 0 {
		t.Fatalf("big usage %+v", u)
	}
	body := chatBody("bigline", `,"stream":true`)
	r = e.do("POST", "/v1/chat/completions", key, body)
	if !strings.Contains(string(r.body), "abcdefgh") || !strings.Contains(string(r.body), `"code":"upstream_error"`) {
		t.Fatalf("bigline: %s", r.body)
	}
	if u := e.usage("A", r.hdr.Get("X-Usage-Id")); u.Status != maas.StatusInterrupted || !u.Estimated || u.OutputTokens != 2 {
		t.Fatalf("bigline usage %+v", u)
	}
	r = e.do("POST", "/v1/chat/completions", key, chatBody("pretty", ""))
	want := "{\n  \"id\" : \"x\",\n  \"choices\" : [ {\"message\": {\"content\": \"Hello!\", \"model\": \"nested\"}} ],\n  \"model\":\"pretty\" ,\n  \"usage\": {\"prompt_tokens\": 10, \"completion_tokens\": 5}\n}\n"
	if r.status != 200 || string(r.body) != want || r.hdr.Get("Content-Length") != fmt.Sprint(len(want)) {
		t.Fatalf("pretty: %d %q", r.status, r.body)
	}
	if u := e.usage("A", r.hdr.Get("X-Usage-Id")); u.Cost != 20 {
		t.Fatalf("pretty usage %+v", u)
	}
	e.reconcile("A")
}

// Review 9: every forwarded chunk has a choices array; a usage chunk without
// choices is forwarded with "choices":[] when the client asked for usage and
// dropped otherwise.
func TestStreamChunksAlwaysHaveChoices(t *testing.T) {
	e := newEnv(t, nil)
	e.fund("A", 100000)
	key := e.key("A")
	for _, wantUsage := range []bool{true, false} {
		extra := `,"stream":true`
		if wantUsage {
			extra += `,"stream_options":{"include_usage":true}`
		}
		r := e.do("POST", "/v1/chat/completions", key, chatBody("nochoices", extra))
		ev := readSSE(t, strings.NewReader(string(r.body)))
		sawUsage := false
		for _, s := range ev[:len(ev)-1] {
			var c map[string]json.RawMessage
			if err := json.Unmarshal([]byte(s), &c); err != nil {
				t.Fatal(err)
			}
			if len(c["choices"]) == 0 || c["choices"][0] != '[' {
				t.Fatalf("chunk without choices array: %s", s)
			}
			sawUsage = sawUsage || c["usage"] != nil
		}
		if sawUsage != wantUsage {
			t.Fatalf("usage forwarded=%v want %v: %s", sawUsage, wantUsage, r.body)
		}
		if u := e.usage("A", r.hdr.Get("X-Usage-Id")); u.Cost != 20 || u.Estimated {
			t.Fatalf("usage %+v", u)
		}
	}
}
