# MaaS kit API (`kits: [maas]`)

An OpenAI-compatible gateway that sells metered access to model upstreams.
Every request is charged against the caller tenant's prepaid balance in
`modules/billing` (reserve before the upstream call, settle the actual usage
afterwards). Requires `billing.enabled: true` (configuration validation rejects
`kits: [maas]` otherwise). Standard library only; no provider SDK.

**Not verified against any real model provider.** All behaviour is tested with
an `httptest` fake OpenAI-compatible upstream (see Tests).

## Go API

```go
k := &maas.Kit{DB: db, Billing: billingSvc, Keys: auth.APIKeys{DB: db}, Limits: factory, Log: log}
k.Init(cfg.Maas)           // builds the per-key limiter and the upstream client
mux.Handle("/", k.Handler()) // or k.Routes(mux)
k.SetConfig(newCfg.Maas)   // reload: model catalog and rate_per_minute
k.Maintain(ctx)            // marks stale pending usage rows abandoned
k.Usage(ctx, tenant, maas.Filter{...}); k.Summary(...); k.Get(ctx, tenant, id)
maas.AccountID("USD")      // "maas-USD"
maas.Cost(in, out, inPricePerMTok, outPricePerMTok) // ceil((in*pi + out*po)/1e6)
```

`app` wires all of this for `kits: [maas]`: `App.Maas`, maintenance every
10 minutes, reload of `maas.models` / `maas.rate_per_minute` on SIGHUP.

## Accounts and tenants

- The tenant is the API key's tenant (`gostack apikey create --scope maas --tenant <customer>`).
- The account charged is `maas-<CURRENCY>` of that tenant (fixed naming, no
  configuration). The model's currency selects the account.
- Operators create and top up the account through the existing billing API with
  an **operator-held** key of scope `billing` for the same tenant:

```bash
app apikey create --name ops-billing --scope billing --tenant customer1   # keep this key yourself
app apikey create --name customer1 --scope maas --tenant customer1        # give this one to the customer
curl -XPOST -H "Authorization: Bearer $OPS" -H "Idempotency-Key: c1-create" \
  -d '{"id":"maas-USD","currency":"USD"}' http://127.0.0.1:8080/v1/billing/accounts
curl -XPOST -H "Authorization: Bearer $OPS" -H "Idempotency-Key: c1-topup-1" \
  -d '{"amount":100000,"note":"prepaid"}' http://127.0.0.1:8080/v1/billing/accounts/maas-USD/credit
```

Never give customers a key with scope `billing`: billing keys can credit
their own tenant's accounts.

## HTTP API

All routes need `Authorization: Bearer gsk_...` with scope `maas`. The client
key is never forwarded upstream.

| Route | Purpose |
|---|---|
| `GET /v1/models` | `{"object":"list","data":[{id, object:"model", owned_by, kind, max_output_tokens, pricing:{currency,input_per_mtok,output_per_mtok,billing_account}}]}`; disabled models are hidden. |
| `POST /v1/chat/completions` | OpenAI chat completion, `stream` true/false. Response header `X-Usage-Id`. |
| `POST /v1/embeddings` | OpenAI embeddings (no streaming). Header `X-Usage-Id`. |
| `GET /v1/maas/usage?model=&from=&to=&before=&limit=` | The tenant's usage rows, newest first; `from`/`to` unix ms `[from,to)`; cursor `next_before`; limit ≤ 200 (default 50). |
| `GET /v1/maas/usage/summary?model=&from=&to=` | Totals per UTC day, model and currency (`requests`, `input_tokens`, `output_tokens`, `cost`); default last 30 days, range ≤ 400 days. |

These paths are served outside the generic `http.request_timeout` /
`http.max_body_bytes` chain (like local object storage): proxy calls are bounded by
`maas.upstream_timeout` and `maas.max_request_bytes`; the listener read/write
deadline is extended to `upstream_timeout + 30s`. Request ids, access logs, panic
recovery and `http.max_concurrent` still apply. Usage queries use
`http.request_timeout`.

```bash
curl -H "Authorization: Bearer $KEY" http://127.0.0.1:8080/v1/models
curl -N -H "Authorization: Bearer $KEY" -d '{"model":"example-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}' \
  http://127.0.0.1:8080/v1/chat/completions
```

### Request handling

1. Per-key rate limit (`maas.rate_per_minute`, limiter `maas_key` from the app's
   factory: Valkey-global when `rate_limit.driver: valkey`, else per process).
2. Per-tenant in-flight slot (`maas.max_concurrent_per_tenant`, **per
   process**), taken **before** the body is read and held until the call is
   finalized. The body must arrive within `maas.body_read_timeout` (default 10 s,
   `408 body_read_timeout`), so a slow sender only blocks its own tenant's slots;
   afterwards the connection's read deadline is extended for the upstream phase.
3. Body ≤ `maas.max_request_bytes`, a JSON object with **allowlisted fields
   only** (anything else: `400 unsupported_parameter`, `error.param` names it):
   - chat: `model, messages, max_tokens, max_completion_tokens, temperature,
     top_p, n (1 only), stop, presence_penalty, frequency_penalty, logit_bias,
     logprobs, top_logprobs, seed, response_format, tools, tool_choice,
     parallel_tool_calls, user, stream, stream_options`;
   - messages: fields `role, content, name, tool_calls, tool_call_id, refusal`;
     `content` is a string, null or an array of `{"type":"text","text":...}`
     parts. Other part types (image, audio, file) and message fields are refused
     unless the model sets `allow_non_text_input: true` — their token cost is not
     bounded by the request size, so enabling it can under-charge (capped);
   - embeddings: `model, input, encoding_format, dimensions, user`.
   `max_tokens` / `max_completion_tokens` are clamped to the model's
   `max_output_tokens`; when neither is set `max_tokens =
   default_max_output_tokens` is sent. `model` is replaced by `upstream_model`.
4. Reservation: `Cost(request body bytes, max output tokens)` on `maas-<CUR>`
   with TTL `maas.reservation_ttl`. With the allowlist, body bytes are an upper
   bound of input tokens (text: each BPE token is at least one byte; the JSON
   framing covers per-message overhead; token-id arrays for embeddings use ≥ 2
   bytes per token). Free models (both prices 0) reserve nothing. Reserve and the
   `pending` usage row are written on a context **detached from the client**
   (bounded 15 s), so a disconnect never leaves a reservation without its row.
5. The upstream is called outside any transaction. The upstream request carries
   only `Content-Type`, `Accept`, `User-Agent: gostack-maas` and `Authorization:
   Bearer <api_key_ref value>`: no client header is forwarded and redirects are
   not followed. A **non-stream** call runs detached from the client (bounded by
   `maas.upstream_timeout`): if the client leaves, the call still completes and
   is charged from its exact usage. A **stream** stays tied to the client: a
   disconnect closes the upstream body.
6. Responses: a 2xx non-stream body is read up to `maas.max_response_bytes`
   (default 4 MiB, max 16 MiB) and scanned once for `model`, `usage`, `error`,
   `choices`; only the `model` value is replaced in the original bytes (no
   decode/re-encode). A 2xx whose body is an `{"error":...}` object, or a stream
   request answered with anything but `text/event-stream`, is an upstream failure
   (`502 upstream_error`, released). Streams: `stream_options.include_usage=true`
   is forced upstream; every SSE `data:` chunk is re-emitted and flushed as it
   arrives (lines up to `maas.max_stream_line_bytes`, default 1 MiB; a longer
   line breaks the stream); every forwarded chunk has a `choices` array (`[]` if
   the upstream omitted it); `model` is rewritten; the usage chunk is forwarded
   only when the client itself asked for `include_usage`.
7. Settlement and the usage row:

| Situation | Charge | Row |
|---|---|---|
| Upstream returned `usage` | `Cost(prompt_tokens, completion_tokens)`, capped at the reservation | `succeeded`; `capped` if the cap applied |
| 2xx without usage (or stream ended without a usage chunk) | estimate: input `ceil(body bytes/4)`, output `ceil(delivered content bytes/4)` | `succeeded`, `estimated` |
| Stream accepted (2xx event stream), then the client disconnected — even before any output | estimate: input estimate + output delivered so far (exact if usage was already seen) | `interrupted`, `estimated`, `client_closed` |
| Stream accepted, then upstream timeout / broken stream / in-stream error **after** output | estimate as above | `interrupted`, `estimated`, `upstream_timeout`/`upstream_error`/`upstream_stream_error` |
| Same upstream failures **before** any output | nothing: released | `failed` |
| Non-stream: client left while waiting | the call completes detached; exact usage charged | `succeeded` |
| Failure before the upstream accepted (transport error, timeout, non-2xx, 200 error body, non-SSE stream answer, too large/invalid body, missing credential; stream client gone before the upstream answered) | nothing: released | `failed` |
| Panic while relaying | deferred guard: stream already accepted → estimate as above; else released | `interrupted`/`failed`, `internal_error` |
| Settle keeps failing (store overload, database errors) | reservation → billing `reconciling` (`MarkUncertain`): never expires, nothing charged until an operator resolves it | `reconciling`, `billing_state: uncertain`; tokens recorded |
| Process crash between reserve and settle | see Maintain | `pending` → finalized by `Maintain` |

"Delivered content bytes" counts UTF-8 bytes of `content`, `reasoning_content`,
`refusal` and tool-call names/arguments. A non-stream response is charged once
the upstream produced it, before it is written.

**Finalization.** Settle / Release run on a context detached from the client
with retry and exponential backoff (25 ms → 2 s) on transient errors, for at most
`Kit.SettleTimeout` (30 s) and never past the reservation's expiry minus 5 s
(`reservation_ttl ≥ upstream_timeout + 1m` leaves room). Definitive billing
answers (e.g. `reservation_expired`) are not retried. If Settle still failed, the
reservation is read first (an earlier attempt may have committed: the row then
records it as settled); if it is still `reserved` it is moved to billing
reconciliation with `MarkUncertain` (key `maas:<usage_id>:uncertain`, note with the
intended amount) and the row becomes `reconciling`. The operator resolves it with
`billing.ResolveReconciliation` (`settle` with the amount, or `release`); the next
`Maintain` finalizes the row (settled → `succeeded`/`interrupted` with the settled
cost; released → `failed`). The row update is retried the same way; if it still
fails the row stays `pending` for `Maintain`. Idempotency keys:
`maas:<usage_id>:reserve|settle|release|uncertain`.

**Maintain** (every 10 minutes in the app) looks at rows `pending` for longer than
`reservation_ttl` and rows `reconciling`, reads each reservation and records the
billing truth: settled → `succeeded` with `cost = settled_amount`, tokens 0,
`error_code: finalized_by_maintenance`; released → `failed`; expired →
`abandoned` (released, not charged); still `reserved` (sweeper not yet run) →
`abandoned` (it will expire: not charged); `reconciling` → waits for the
operator. **Under-charge window:** a process crash after the upstream answered
but before Settle committed leaves the reservation to expire (released): that
request is not charged.

**Write load.** A paid request makes 4 write transactions (reserve, insert
row, settle, finalize row) plus retries under overload. billing exposes no
transaction-level API to merge reserve with the row insert, so they stay
separate; the row insert is idempotent (`ON CONFLICT DO NOTHING`).

**Memory (1C1G sizing).** Per in-flight non-stream request: the request body
(≤ `max_request_bytes`, 512 KiB default) plus the upstream body (≤
`max_response_bytes`, 4 MiB default) and the JSON scanner's buffer (≈ the body
again in the worst case). Per stream: one line buffer (≤ `max_stream_line_bytes`,
1 MiB) plus one decoded chunk. With 1 GiB RAM keep `max_concurrent_per_tenant ×
tenants × (max_request_bytes + 2 × max_response_bytes)` well under the memory left
to the process (e.g. 40 concurrent non-stream calls at the defaults ≈ 340 MiB);
`http.max_concurrent` bounds the total. Not measured on a 1C1G machine.

### Errors

OpenAI-compatible envelope on all MaaS routes:
`{"error":{"message":"...","type":"...","code":"...","param":null},"request_id":"req_..."}`.
`type` is derived from the status (`invalid_request_error`, `authentication_error`,
`permission_error`, `insufficient_quota`, `rate_limit_error`, `api_error`, `server_error`);
`param` names the offending parameter for `unsupported_parameter`, else null.

| Status | `code` | When |
|---|---|---|
| 400 | `invalid_request` | Body validation |
| 400 | `unsupported_parameter` | Field outside the allowlist, non-text content part, extra message field (`param` set) |
| 400 | `upstream_invalid_request` | Upstream 400/404/413/422 (message passed through, upstream key redacted, ≤ 500 bytes) |
| 401 | `unauthorized` | Missing/invalid/revoked key |
| 402 | `insufficient_balance` | Available balance below the reservation |
| 402 | `billing_account_missing` | No `maas-<CUR>` account in the tenant (or wrong currency) |
| 403 | `forbidden` | Key without scope `maas` or without tenant |
| 404 | `model_not_found` | Unknown or disabled model, or wrong kind for the endpoint |
| 404 | `not_found` | Unknown `/v1/maas/*` route |
| 408 | `body_read_timeout` | Body not received within `maas.body_read_timeout` |
| 413 | `payload_too_large` | Body > `maas.max_request_bytes` |
| 429 | `rate_limited` | Per-key rate limit (`Retry-After`) |
| 429 | `concurrency_limit_exceeded` | Per-tenant in-flight cap (`Retry-After: 1`) |
| 429 | `upstream_rate_limited` | Upstream 429 (its numeric `Retry-After` is passed through) |
| 502 | `upstream_error` | Upstream 5xx, 401/403 (gateway credential rejected — reported as a gateway error), transport error, 200 with an error body, non-SSE answer to a stream request, invalid/too large response, unresolvable `api_key_ref` |
| 503 | `overloaded` | Write queue full / `http.max_concurrent` |
| 504 | `upstream_timeout` | No answer within `maas.upstream_timeout` |

After a stream has started, errors are sent as a last SSE event
`data: {"error":{"message","type":"api_error","code"}}`.

## Configuration

```yaml
kits: [maas]
billing:
  enabled: true
  idempotency_retention: 720h  # > 168h; see docs/api/billing.md
maas:
  rate_per_minute: 60          # per API key; hot-reloadable
  max_concurrent_per_tenant: 4 # per process
  max_request_bytes: 524288    # [1KiB, 16MiB]
  max_response_bytes: 4194304  # non-stream upstream body, [1KiB, 16MiB]
  max_stream_line_bytes: 1048576 # one SSE line, [4KiB, 16MiB]
  body_read_timeout: 10s       # [100ms, 5m]
  upstream_timeout: 2m         # [1s, 1h], whole call including a stream
  reservation_ttl: 15m         # >= upstream_timeout + 1m, <= 168h
  models:                      # hot-reloadable as a whole
    - id: example-chat         # public name, [A-Za-z0-9._:/-@]{1,128}, unique
      kind: chat               # chat (default) | embeddings
      base_url: https://api.example.com/v1   # http(s), no credentials/query; production: https or loopback
      upstream_model: provider-model-name    # default: id
      api_key_ref: env:UPSTREAM_API_KEY      # env:NAME | file:/path | empty (no Authorization)
      currency: USD
      input_price_per_mtok: 50               # integer minor units per 1M tokens, [0, 1e10]
      output_price_per_mtok: 150
      default_max_output_tokens: 1024        # 0 = max_output_tokens
      max_output_tokens: 4096                # required for chat, [1, 1e7]
      allow_non_text_input: false            # true: image/audio/file parts accepted, cost NOT bounded (under-charge risk)
      disabled: false
```

`api_key_ref` is resolved on every request (file rotation applies without a
reload); the value is never logged, stored or returned, and is replaced by
`[REDACTED]` in upstream error messages. A reload replaces the model list
atomically; requests in flight keep the entry they started with.

## Table

`maas_usage` (migration 0021, CHECKs widened by 0024): tenant, id, key id,
request id, model, upstream model, kind, stream, status
(`pending|succeeded|interrupted|failed|abandoned|reconciling`), `estimated`,
`capped`, tokens in/out, currency, price snapshot (per 1M tokens), reserved,
cost, reservation id, billing state
(`none|reserved|settled|released|error|uncertain`), upstream status, error
code, latency ms, created/finished. Indexes `(tenant_id, created_at, id)`,
`(tenant_id, model, created_at)`, `(status, created_at)`. A row can be updated
only while `pending` or `reconciling` and never deleted (triggers; TRUNCATE also
blocked on PostgreSQL). No retention purge.

`billing_state = error` means Release failed (the reservation expires through
billing's sweeper: released) or MarkUncertain itself failed after Settle failed
(logged; the reservation then expires — an under-charge the operator can find
by that state).

## Tests (`kits/maas/maas_test.go`, `kits/maas/review_fixes_test.go`, SQLite and PostgreSQL)

Fake upstream (`httptest`) and a fault-injecting `Ledger` wrapper: non-stream
and stream success with exact billing (`billing.Reconcile` clean, balance =
credit − cost), forwarded headers (only the upstream key), `max_tokens`
clamping, forced `include_usage` and usage-chunk filtering; insufficient
balance and missing account (402, upstream not called); free model; upstream
500 and timeout → released; missing usage → estimated; client disconnect
mid-stream → `interrupted`, estimated; cost above the reservation → capped;
embeddings; rate limit; concurrency cap; tenant isolation; unknown/disabled/
wrong-kind model; validation; scope and auth; key redaction; missing
credential; finalized rows immutable; model reload. Review regressions:
`TestSettleRetriesOnOverload`, `TestSettlePersistentFailureReconciles`,
`TestMaintainFinalizesFromReservation`, `TestNonStreamClientDisconnectStillCharged`,
`TestStreamDisconnectBeforeOutputChargesInput`, `TestRequestAllowlist`,
`TestSlowBodyHoldsTenantSlotAndTimesOut`, `TestUpstream200ErrorAndNonSSEReleased`,
`TestReserveDetachedFromClient`, `TestPanicMidStreamStillFinalizes`,
`TestResponseCapsAndModelRewrite`, `TestStreamChunksAlwaysHaveChoices`.
`app/kits_test.go` runs a stream longer than `http.request_timeout` through the
real listener; `core/config/kits_test.go` checks validation;
`modules/billing` `TestIdempotencyRetention` checks the retention purge.

## 不提供 / 未验证

- **未对接任何真实模型提供商**：只用 httptest 假上游验证 OpenAI 兼容协议；各家
  "OpenAI 兼容"实现的差异（usage 字段位置、错误格式、SSE 细节）未逐一验证。
- 无 tokenizer：不做精确的输入 token 预计数。预留用"请求体字节数 ≥ token 数"的上界，
  靠字段白名单 + 仅文本内容保证；模型开启 `allow_non_text_input` 后（图像/音频/文件），
  实际 token 可能远超该上界，此时按预留额封顶结算并标记 `capped`（少收费）。
  估算（缺 usage 或流被中断）按字节/4，是近似值。
- 不支持白名单以外的参数（如 `modalities`/`audio`、`prediction`、`functions`、
  `web_search_options`、`store`/`metadata`、`service_tier`、`reasoning_effort`），一律 400。
- 无多上游故障转移、负载均衡、按权重路由、上游重试；每个模型只有一个 `base_url`。
- 并发上限按实例计数：scale 多实例下每租户最多 N × `max_concurrent_per_tenant`。
  速率限制在 `rate_limit.driver: valkey` 时为全局，否则按实例。慢请求体只占用发送方租户的槽位，
  但跨租户的连接总数只受 `http.max_concurrent` 限制。
- 崩溃窗口：上游已返回、Settle 提交前进程崩溃 → 预留到期释放，该请求不收费（上游成本由运营方承担）；
  usage 行由 `Maintain` 按预留状态收尾（`abandoned`）。流式请求在上游返回 2xx 之前客户端断开 → 释放，不收费；
  流式请求在上游失败且尚无输出时 → 释放，不收费。
- Settle 在重试预算内持续失败 → 预留进入计费人工对账（`reconciling`），需要运营方
  `ResolveReconciliation`；在此之前该请求的金额处于冻结状态，不计入已收费。
- 非流式调用与客户端解耦：客户端离开后上游仍完成并按 usage 收费；响应写入失败仍收费。
- 每个付费请求 4 个写事务（预留、插入用量行、结算、更新用量行），未与 billing 合并为一个事务。
- 不支持 `n > 1`、`/v1/completions`（旧接口）、图像/音频/文件/Assistants/Responses API、
  `GET /v1/models/{id}`、Batch、微调。
- 不提供客户自助充值、发票、价格分级/折扣、按 key 配额或预算上限（只有租户余额）；
  无管理后台 UI；usage 无保留期清理。
- 只转发上游的响应体，不转发上游响应头（如上游 request id、限流头）。
- 性能（代理开销、并发流数量、1C1G 下的内存与流数上限）未压测；上面的内存估算是按配置推算，不是实测。
