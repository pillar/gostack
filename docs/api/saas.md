# SaaSKit API

Package `kits/saas`, enabled with `kits: [saas]`. Migration `0022_saas.sql`
(SQLite and PostgreSQL twins). SaaSKit builds multi-tenant SaaS primitives on
`modules/webauth` (users, cookie sessions, CSRF) and `modules/billing`
(prepaid balances). Configuration validation rejects `kits: [saas]` unless
`auth.web.enabled: true` and `billing.enabled: true`. Standard library only.

## Model

- **Organization = tenant.** `org.id` (`org_...`) is the tenant id used by
  billing (`tenant_id`), org API keys (`api_keys.tenant_id`) and any other kit
  that takes a tenant (e.g. WebKit or AgentKit with an org key). `slug` is a
  globally unique display handle (3-64 chars `[a-z0-9-]`); routes use the id.
- **Users** are webauth users (`web_users`); memberships reference the user id.
- **Roles**: `owner` > `admin` > `member`.

| Action | member | admin | owner |
|---|---|---|---|
| Read org, members, plans, subscription, entitlements | yes | yes | yes |
| Leave the org | yes | yes | yes (not the last owner) |
| Rename org; list/create/revoke invites (role member/admin) | – | yes | yes |
| Change roles / remove members among admin & member | – | yes | yes |
| Grant `owner`, change or remove an owner, invite an owner | – | – | yes |
| Org API keys (create/list/revoke) | – | yes | yes |
| Subscribe / change plan / cancel / resume | – | yes | yes |
| Audit log, billing balances (read) | – | yes | yes |

- **Last-owner invariant**: demoting, removing or leaving as the last owner
  fails with `409 last_owner`. The check runs in the write transaction after
  bumping `saas_orgs.version`; SQLite serializes writers, PostgreSQL
  (SERIALIZABLE) turns concurrent membership changes of one org into a
  serialization failure that `WriteTx` retries, so concurrent demotions cannot
  leave an org without an owner (tested with concurrent operations on both).
- **Tenant isolation**: every `/v1/orgs/{org}/...` request checks the caller's
  membership; non-members get `404 not_found` (org ids do not leak).

## Go API (`saas.Kit`)

```go
k.CreateOrg(ctx, userID, name, slug) (Org, error)
k.Orgs(ctx, userID) / k.Org(ctx, userID, orgID) / k.RenameOrg(...)
k.Members(ctx, userID, orgID) / k.SetRole(ctx, userID, orgID, target, role) / k.RemoveMember(ctx, userID, orgID, target)
k.CreateInvite(ctx, userID, orgID, email, role) (Invite, token string, error)
k.Invites / k.RevokeInvite / k.AcceptInvite(ctx, userID, sessionEmail, token) (Org, error)
k.CreateAPIKey(ctx, userID, orgID, name, scopes, ttl) (auth.APIKey, secret string, error)
k.APIKeys / k.RevokeAPIKey
k.Plans() / k.Plan(id)
k.Subscription / k.Subscribe / k.ChangePlan / k.Cancel / k.Resume
k.Entitlements(ctx, orgID) (map[string]int64, error)
k.Entitled(ctx, orgID, key) (value int64, ok bool, err error)
k.Balances(ctx, userID, orgID) ([]billing.Account, error)
k.TopUp(ctx, orgID, currency, amount, idempotencyKey, note) (billing.Result, error)
k.Audit(ctx, userID, orgID, beforeSeq, limit)
k.Maintain(ctx) // reschedules lost renewal jobs (app maintenance loop)
```

`Entitled` returns an error separately (a database failure is not reported as
"not entitled"); `Entitlements`/`Entitled` perform no membership check — they
are for server-side feature gates. In an app, the kit is `app.App.SaaS`.

**Invite delivery hook.** GoStack sends no email. `Kit.OnInvite` (set by the
app from `app.Hooks.SaaSInvite`) is called after the invite transaction
commits with the plaintext token; an error is logged and the invite stays
valid. The token is also returned once to the inviting admin.

## HTTP API

All routes require the webauth session cookie; unsafe methods also need
`X-CSRF-Token` and pass the webauth Origin / `Sec-Fetch-Site` check (same as
`/v1/auth/*` and WebKit editor sessions). `OPTIONS /v1/orgs` and `OPTIONS /v1/orgs/*` answer CORS
preflights for `auth.web.allowed_origins`. Body limit 16 KiB. Responses carry
`Cache-Control: no-store`.

| Method & path | Role | Notes |
|---|---|---|
| `POST /v1/orgs` `{name, slug}` | any user | caller becomes owner; `409 slug_taken`, `409 org_limit` |
| `GET /v1/orgs` | – | orgs of the caller with their role |
| `GET /v1/orgs/{org}` / `PATCH {name}` | member / admin | |
| `GET /v1/orgs/{org}/members` | member | with emails |
| `PATCH /v1/orgs/{org}/members/{user}` `{role}` | admin (owner rules above) | `409 last_owner` |
| `DELETE /v1/orgs/{org}/members/{user}` | self or admin | `409 last_owner` |
| `POST /v1/orgs/{org}/invites` `{email, role=member}` | admin | `201 {invite, token}`; `400 invalid_email`, `409 already_member`, `409 invite_limit` |
| `GET /v1/orgs/{org}/invites` / `DELETE .../invites/{id}` | admin | status pending/accepted/revoked/expired |
| `POST /v1/orgs/invites/accept` `{token}` | logged-in user | session email must match (normalized, case-insensitive); `404`, `409 invite_used|invite_revoked|invite_expired|already_member`, `403 invite_email_mismatch` |
| `POST /v1/orgs/{org}/api-keys` `{name, scopes, ttl_seconds}` | admin | `201 {key, secret}`; `403 scope_not_allowed` |
| `GET /v1/orgs/{org}/api-keys` / `DELETE .../api-keys/{id}` | admin | revocation is immediate |
| `GET /v1/orgs/{org}/plans` | member | `saas.plans` |
| `GET /v1/orgs/{org}/subscription` | member | current, else latest canceled; `404` if never subscribed |
| `POST /v1/orgs/{org}/subscription` `{plan}` | admin | `409 subscription_exists`, `409 insufficient_funds` |
| `POST /v1/orgs/{org}/subscription/change` `{plan}` | admin | `409 same_plan`, `409 insufficient_funds` |
| `POST /v1/orgs/{org}/subscription/cancel` / `resume` | admin | `409 invalid_state` (resume without scheduled cancel) |
| `GET /v1/orgs/{org}/entitlements` | member | `{plan_id, state, entitlements}` |
| `GET /v1/orgs/{org}/audit?before=&limit=` | admin | newest first |
| `GET /v1/orgs/{org}/billing` | admin | billing accounts of tenant = org (read-only) |

Contract: `docs/openapi/gostack.yaml` (tag `saas`).

## Invites

- Token `gsi_` + 256 random bits; only its SHA-256 is stored. Email is
  normalized exactly like webauth account emails (`webauth.NormalizeEmail`).
- Single use (`accepted_at`), revocable (`revoked_at`), expires after
  `saas.invite_ttl`. Only an owner can create an owner invite. At most 500
  pending invites per org. Inviting the email of an existing member is refused.
- An invite is only as good as its creator's current role: when the creator is
  demoted, their pending invites for roles they can no longer grant are revoked
  (all of them when they are removed or leave), in the same transaction and
  audited (`invite.revoked`, reason `creator_role_changed`). Accepting also
  re-checks that the creator is still a member who may grant the invited role
  (`409 invite_revoked` otherwise).

## Org API keys

Keys are ordinary `core/auth` keys with `tenant_id = org id`; every scope must
be listed in `saas.api_key_scopes` (`403 scope_not_allowed` otherwise).
Configuration refuses `billing` in that list: an org key with scope `billing`
could credit the org's own balance through `/v1/billing/*`. Listing shows all
keys of the org tenant, including ones an operator created with
`apikey create --tenant <org id>`; admins can revoke those too. Creation and
revocation are audited in the same transaction (`auth.APIKeys.CreateTx`).
Keys belong to the org, not to the member who created them: removing or
demoting that member does **not** revoke them. Find them in the audit log
(`api_key.created` with the member as actor) or the key list and revoke them
with `DELETE /v1/orgs/{org}/api-keys/{id}` when the member should lose access.

## Plans and subscriptions

Plans come from `saas.plans` (`id`, `name`, `price` integer minor units,
`currency`, `period` month|year, `trial_days`, `entitlements` map of int64).
Plan ids are stored in subscriptions; removing a plan from the config cancels
its subscriptions at their next renewal (`cancel_reason: plan_removed`).

- **Billing account**: each org is charged from billing account
  `saas:<CURRENCY>` with tenant = org id. It is created (zero balance) on the
  first subscribe/change to a paid plan or by `Kit.TopUp`. Funds come from the
  application's payment integration (`Kit.TopUp`, idempotent by key) or an
  operator billing key — never from org API keys.
- **States**: `trialing → active → past_due → canceled`. One non-canceled
  subscription per org (enforced in the write transaction).
- **Subscribe**: a plan with `trial_days` starts `trialing` (period = trial)
  if the org never had a trial; otherwise the first period is charged
  immediately in the same transaction as the subscription row (`409
  insufficient_funds` changes nothing). Free plans (`price: 0`) are never
  charged.
- **Change plan**: immediate. While trialing, switching to a plan that has
  `trial_days` keeps trialing (no charge) with trial end = min(current trial
  end, trial start + the new plan's `trial_days`). Switching to a plan without
  trial, or one whose trial would already be over, ends the trial. Otherwise a new period starts now and the full price
  of the new plan is charged; **no proration** — unused time of the old period
  is not credited, and the billing anchor moves to now.
- **Cancel**: scheduled for the end of the current period (`cancel_at_period_end`),
  entitlements stay until then; `resume` undoes it. A `past_due` subscription is
  canceled immediately.
- **Periods**: calendar months/years in UTC from an anchor; the day is clamped
  to the month's end (anchor Jan 31 → Feb 28 → Mar 31). The anchor is the
  subscribe/change time, or the trial end for the first paid period after a
  trial (also when that payment comes late from `past_due`, so the period is
  exactly one plan period long). Recovery from `past_due` keeps the anchor (the
  paid period starts at the old period end).
- **Renewal** (`saas.renew` job, enqueued in the same transaction as each
  state change, run at period end): debits `price` with billing idempotency key
  `saas-sub:<subscription id>:<period n>` via `billing.Service.DebitTx`, in the
  **same transaction** as the period advance. A crash rolls back both; a
  repeated or concurrent job finds the period already advanced (or the
  idempotency row) and charges nothing. Jobs carry the period number and retry
  counter; stale jobs (plan changed, canceled, already retried) are no-ops.
- **Insufficient funds**: the subscription becomes `past_due` (entitlements are
  **kept** during grace), and a retry is scheduled every `saas.retry_interval`
  until `period_end + saas.grace_period`. A top-up is picked up by the next
  retry (or by changing plan, which charges immediately). If still unpaid at
  the end of grace the subscription is `canceled` (`payment_failed`) and
  entitlements are empty. `grace_period: 0` cancels on the first failure.
- **Free time by design**: an org gets at most one trial (any earlier
  subscription with a trial blocks another), but an unpaid trial still keeps
  its entitlements through the grace period, so the maximum unpaid use is
  `trial_days + grace_period`. Set `grace_period` accordingly.
- **Entitlements**: the current plan's map while `trialing`, `active` or
  `past_due`; empty when there is no current subscription.

## Audit log

`saas_audit` is append-only (SQLite `RAISE(ABORT)` triggers, PostgreSQL
`gostack_append_only()` triggers incl. TRUNCATE), with a dense per-org `seq`.
Actions: `org.created`, `org.renamed`, `member.joined|left|removed|role_changed`,
`invite.created|revoked`, `api_key.created|revoked`,
`subscription.created|plan_changed|cancel_scheduled|resumed|renewed|payment_failed|canceled`.
Actor is `user:<id>` or `system` (renewal jobs). Entries are written in the
same transaction as the change.

## Configuration

```yaml
kits: [saas]
auth: {web: {enabled: true}}
billing: {enabled: true}
saas:
  api_key_scopes: [web]   # allowlist for org API keys ("billing" refused)
  grace_period: 168h      # [0, 2160h]
  retry_interval: 24h     # [1m, 168h]
  invite_ttl: 168h        # [1h, 720h]
  max_orgs_per_user: 20   # orgs a user can create
  plans:
    - {id: free, name: Free, price: 0, currency: USD, period: month, entitlements: {seats: 3}}
    - {id: pro, name: Pro, price: 1900, currency: USD, period: month, trial_days: 14, entitlements: {seats: 25}}
```

All keys are restart-only.

## Failure semantics

- All writes use `store.DB.WriteTx`; no network IO inside transactions (the
  invite hook runs after commit). Overload → `503 overloaded`.
- Charges and subscription state commit atomically; double job execution
  never double-charges (verified with billing ledger reconciliation).
- Renewal jobs have 20 attempts; a job that keeps failing (e.g. a long
  database outage) ends dead. `Kit.Maintain` (run by the app's maintenance
  loop every 10 minutes) finds due non-canceled subscriptions without a live
  renewal job and enqueues a new one (dedupe key counts the dead jobs, at most
  100 per pass), so a lost job delays renewal by at most one pass after the
  outage; `jobs replay` remains available.
- The job runs at `period_end`; with a busy queue renewal happens late, never
  early (an early run returns an error and is retried).

## Tests (`kits/saas`, SQLite and PostgreSQL)

Role matrix; last-owner invariant under concurrent demote/leave; invite
expiry, reuse, revocation, email mismatch, case-insensitive match; tenant
isolation (404s, keys of another org); key scope allowlist and immediate
revocation; renewal success, month clamping, insufficient funds → past_due →
top-up recovery, past_due through grace → canceled; concurrent/double renewal
job runs charge once (ledger count + `billing.Reconcile`); trial, plan change
without proration, cancel/resume, no second trial; audit append-only; HTTP
flow with real webauth sessions and CSRF. Review regressions
(`review_fixes_test.go`): first paid period after a late-paid trial is one
plan period (monthly and yearly); trial switch to a plan without trial
charges; invites of demoted/removed members are revoked and re-checked on
accept; `Maintain` reschedules a dead renewal job; `OPTIONS /v1/orgs`. `core/config` validation cases,
`app` wiring and OpenAPI coverage.

## Not provided (不提供)

- No real payment channel (Stripe, Paddle, app stores …): balances are topped
  up by the application (`Kit.TopUp`) or an operator billing key.
- No proration or refunds of unused time on plan changes; no taxes/invoices.
- No admin UI.
- No email delivery (invite tokens go to `OnInvite` / the API response).
- No SSO/SAML/SCIM, no per-seat metering or usage-based billing, no org
  deletion or ownership-transfer workflow beyond role changes.
