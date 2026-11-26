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
2. Body ≤ `maas.max_request_bytes`; must be a JSON object. Chat: `model`,
   non-empty `messages`, `n` absent or 1, `stream` boolean. `max_tokens` /
   `max_completion_tokens` must be positive integers and are clamped to the
   model's `max_output_tokens`; when neither is set `max_tokens =
   default_max_output_tokens` is sent. Embeddings: `model`, `input`. Unknown
   fields are forwarded unchanged; `model` is replaced by `upstream_model`.
3. Per-tenant in-flight cap (`maas.max_concurrent_per_tenant`, **per process**).
4. Reservation: `Cost(request body bytes, max output tokens)` on `maas-<CUR>`
   with TTL `maas.reservation_ttl`. Body bytes are an upper bound of input tokens
   for text (each BPE token is at least one byte, and the JSON framing covers the
   per-message overhead). Free models (both prices 0) reserve nothing.
5. A `pending` usage row is written (own transaction), then the upstream is
   called outside any transaction with `maas.upstream_timeout`. The upstream
   request carries only `Content-Type`, `Accept`, `User-Agent: gostack-maas` and
   `Authorization: Bearer <api_key_ref value>`: no client header (Authorization,
   cookies, hop-by-hop headers) is forwarded and redirects are not followed.
6. Streams: `stream_options.include_usage=true` is forced upstream; every SSE
   `data:` chunk is re-emitted and flushed as it arrives (no whole-stream
   buffering; lines up to 4 MiB); `model` in each chunk is rewritten to the
   public id; the usage-only chunk is forwarded only when the client itself asked
   for `include_usage`. Non-stream responses are bounded by
   `maas.max_response_bytes`.
7. Settlement and the usage row:

| Situation | Charge | Row |
|---|---|---|
| Upstream returned `usage` | `Cost(prompt_tokens, completion_tokens)`, capped at the reservation | `succeeded`; `capped` if the cap applied |
| 2xx without usage (or stream ended without a usage chunk) | estimate: input `ceil(body bytes/4)`, output `ceil(delivered content bytes/4)` | `succeeded`, `estimated` |
| Stream cut after output was delivered (client disconnect, upstream timeout, broken stream, in-stream error) | estimate as above (exact if usage was already seen) | `interrupted`, `estimated`, `error_code` `client_closed`/`upstream_timeout`/`upstream_error`/`upstream_stream_error` |
| Failure before any output (transport error, timeout, non-2xx, invalid response, missing credential, client gone while waiting) | nothing: reservation released | `failed` |
| Process crash between reserve and settle | nothing: billing expiry releases the reservation | `pending` → `abandoned` by `Maintain` after `reservation_ttl` |

"Delivered content bytes" counts UTF-8 bytes of `content`, `reasoning_content`,
`refusal` and tool-call names/arguments. Settlement and row finalization run on a
context detached from the client, so a disconnect does not skip them. Settle
uses idempotency keys `maas:<usage_id>:settle|release|reserve`. A non-stream
response is charged once the upstream produced it, before it is written.

### Errors

OpenAI-compatible envelope on all MaaS routes:
`{"error":{"message":"...","type":"...","code":"...","param":null},"request_id":"req_..."}`.
`type` is derived from the status (`invalid_request_error`, `authentication_error`,
`permission_error`, `insufficient_quota`, `rate_limit_error`, `api_error`, `server_error`).

| Status | `code` | When |
|---|---|---|
| 400 | `invalid_request` | Body validation |
| 400 | `upstream_invalid_request` | Upstream 400/404/413/422 (message passed through, upstream key redacted, ≤ 500 bytes) |
| 401 | `unauthorized` | Missing/invalid/revoked key |
| 402 | `insufficient_balance` | Available balance below the reservation |
| 402 | `billing_account_missing` | No `maas-<CUR>` account in the tenant (or wrong currency) |
| 403 | `forbidden` | Key without scope `maas` or without tenant |
| 404 | `model_not_found` | Unknown or disabled model, or wrong kind for the endpoint |
| 404 | `not_found` | Unknown `/v1/maas/*` route |
| 413 | `payload_too_large` | Body > `maas.max_request_bytes` |
| 429 | `rate_limited` | Per-key rate limit (`Retry-After`) |
| 429 | `concurrency_limit_exceeded` | Per-tenant in-flight cap (`Retry-After: 1`) |
| 429 | `upstream_rate_limited` | Upstream 429 (its numeric `Retry-After` is passed through) |
| 502 | `upstream_error` | Upstream 5xx, 401/403 (gateway credential rejected — reported as a gateway error), transport error, invalid/too large response, unresolvable `api_key_ref` |
| 503 | `overloaded` | Write queue full / `http.max_concurrent` |
| 504 | `upstream_timeout` | No answer within `maas.upstream_timeout` |

After a stream has started, errors are sent as a last SSE event
`data: {"error":{"message","type":"api_error","code"}}`.

## Configuration

```yaml
kits: [maas]
billing:
  enabled: true
maas:
  rate_per_minute: 60          # per API key; hot-reloadable
  max_concurrent_per_tenant: 4 # per process
  max_request_bytes: 524288    # [1KiB, 16MiB]
  max_response_bytes: 16777216 # non-stream upstream body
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
      disabled: false
```

`api_key_ref` is resolved on every request (file rotation applies without a
reload); the value is never logged, stored or returned, and is replaced by
`[REDACTED]` in upstream error messages. A reload replaces the model list
atomically; requests in flight keep the entry they started with.

## Table

`maas_usage` (migration 0021): tenant, id, key id, request id, model, upstream
model, kind, stream, status (`pending|succeeded|interrupted|failed|abandoned`),
`estimated`, `capped`, tokens in/out, currency, price snapshot (per 1M tokens),
reserved, cost, reservation id, billing state
(`none|reserved|settled|released|error`), upstream status, error code, latency
ms, created/finished. Indexes `(tenant_id, created_at, id)`,
`(tenant_id, model, created_at)`, `(status, created_at)`. A row can be updated
only while `pending` and never deleted (triggers; TRUNCATE also blocked on
PostgreSQL). No retention purge.

`billing_state = error` means settle/release failed (logged); the reservation
then expires through billing's sweeper and is released (an under-charge the
operator can find by that state).

## Tests (`kits/maas/maas_test.go`, SQLite and PostgreSQL)

Fake upstream (`httptest`): non-stream and stream success with exact billing
(`billing.Reconcile` clean, balance = credit − cost), forwarded headers (only
the upstream key; client `Authorization`/`Cookie`/custom/hop-by-hop not sent),
`max_tokens` clamping, forced `include_usage` and usage-chunk filtering;
insufficient balance and missing account (402, upstream not called); free
model; upstream 500 and timeout → released, not charged; missing usage →
estimated (stream and non-stream, exact amounts); client disconnect
mid-stream → `interrupted`, estimated, settled, reserved = 0; cost above the
reservation → capped; embeddings; per-key rate limit; per-tenant concurrency
cap (other tenant unaffected, slot released); tenant isolation of usage list,
cursor and summary; unknown/disabled/wrong-kind model; validation (n, max_tokens,
body size); scope and auth; upstream key redaction (response, usage rows, logs);
missing credential → 502 not charged; `Maintain` marks stale pending rows
abandoned; finalized rows immutable; model reload. `app/kits_test.go` runs a
stream longer than `http.request_timeout` through the real listener and checks
charging and reload; `core/config/kits_test.go` checks validation.

## 不提供 / 未验证

- **未对接任何真实模型提供商**：只用 httptest 假上游验证 OpenAI 兼容协议；各家
  "OpenAI 兼容"实现的差异（usage 字段位置、错误格式、SSE 细节）未逐一验证。
- 无 tokenizer：不做精确的输入 token 预计数。预留用"请求体字节数 ≥ token 数"的上界；
  `image_url` 等按 URL 引用的多模态输入可能远超该上界，此时按预留额封顶结算并标记
  `capped`（少收费）。估算（缺 usage 或流被中断）按字节/4，是近似值。
- 无多上游故障转移、负载均衡、按权重路由、重试；每个模型只有一个 `base_url`。
- 并发上限按实例计数：scale 多实例下每租户最多 N × `max_concurrent_per_tenant`。
  速率限制在 `rate_limit.driver: valkey` 时为全局，否则按实例。
- 崩溃窗口：Reserve 后、Settle 前进程崩溃 → 预留到期释放，该请求不收费（上游成本由运营方承担）；
  usage 行在 `reservation_ttl` 后被标为 `abandoned`。客户端在上游返回前断开、或流在输出前失败，同样不收费。
- 不支持 `n > 1`、`/v1/completions`（旧接口）、图像/音频/文件/Assistants/Responses API、
  `GET /v1/models/{id}`、Batch、微调。
- 不提供客户自助充值、发票、价格分级/折扣、按 key 配额或预算上限（只有租户余额）；
  无管理后台 UI；usage 无保留期清理。
- 非流式响应在写给客户端前结算；写入失败（客户端已断开）仍收费。
- 只转发上游的响应体，不转发上游响应头（如上游 request id、限流头）。
- 性能（代理开销、并发流数量、1C1G 下的流数上限）未压测。
