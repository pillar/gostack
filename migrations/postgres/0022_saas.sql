-- PostgreSQL twin of migrations/sqlite/0022_saas.sql (INTEGER -> BIGINT).
-- SaaSKit (kits: [saas]): organizations (tenants), memberships with roles,
-- email invites, an append-only org audit log and plan subscriptions charged
-- against the org's billing balance. The org id is the tenant id used by
-- billing, API keys and other kits. Users are modules/webauth users.

CREATE TABLE saas_orgs (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL,
  slug        TEXT NOT NULL UNIQUE,
  created_by  TEXT NOT NULL,
  version     BIGINT NOT NULL DEFAULT 1,      -- bumped by every membership change (serializes owner checks)
  created_at  BIGINT NOT NULL,
  updated_at  BIGINT NOT NULL
);
CREATE INDEX saas_orgs_creator ON saas_orgs(created_by, created_at);

CREATE TABLE saas_memberships (
  org_id      TEXT NOT NULL REFERENCES saas_orgs(id),
  user_id     TEXT NOT NULL,
  role        TEXT NOT NULL CHECK (role IN ('owner','admin','member')),
  created_at  BIGINT NOT NULL,
  updated_at  BIGINT NOT NULL,
  PRIMARY KEY (org_id, user_id)
);
CREATE INDEX saas_memberships_user ON saas_memberships(user_id, org_id);

-- Invites: only the SHA-256 of the token is stored; email is normalized as
-- modules/webauth does. Single use: accepted_at / revoked_at end it.
CREATE TABLE saas_invites (
  id           TEXT PRIMARY KEY,
  org_id       TEXT NOT NULL REFERENCES saas_orgs(id),
  email        TEXT NOT NULL,
  role         TEXT NOT NULL CHECK (role IN ('owner','admin','member')),
  token_hash   TEXT NOT NULL UNIQUE,
  expires_at   BIGINT NOT NULL,
  accepted_at  BIGINT,
  accepted_by  TEXT NOT NULL DEFAULT '',
  revoked_at   BIGINT,
  created_by   TEXT NOT NULL,
  created_at   BIGINT NOT NULL
);
CREATE INDEX saas_invites_org ON saas_invites(org_id, created_at);

-- Append-only audit log per org; seq is dense per org.
CREATE TABLE saas_audit (
  org_id      TEXT NOT NULL,
  seq         BIGINT NOT NULL,
  actor       TEXT NOT NULL,       -- user:<id> | system
  action      TEXT NOT NULL,
  target      TEXT NOT NULL DEFAULT '',
  detail      TEXT NOT NULL DEFAULT '{}',
  created_at  BIGINT NOT NULL,
  PRIMARY KEY (org_id, seq)
);
CREATE TRIGGER saas_audit_immutable_update BEFORE UPDATE ON saas_audit
  FOR EACH ROW EXECUTE FUNCTION gostack_append_only();
CREATE TRIGGER saas_audit_immutable_delete BEFORE DELETE ON saas_audit
  FOR EACH ROW EXECUTE FUNCTION gostack_append_only();
CREATE TRIGGER saas_audit_immutable_truncate BEFORE TRUNCATE ON saas_audit
  FOR EACH STATEMENT EXECUTE FUNCTION gostack_append_only();

-- Subscriptions; at most one non-canceled row per org (enforced in the write
-- transaction). period_n counts charged/started periods and keys the billing
-- debit (saas-sub:<id>:<period_n>), so a repeated renewal never charges twice.
CREATE TABLE saas_subscriptions (
  id                    TEXT PRIMARY KEY,
  org_id                TEXT NOT NULL REFERENCES saas_orgs(id),
  plan_id               TEXT NOT NULL,
  state                 TEXT NOT NULL CHECK (state IN ('trialing','active','past_due','canceled')),
  period_n              BIGINT NOT NULL,
  anchor_at             BIGINT NOT NULL,   -- billing anchor; period ends are anchor + k periods
  cycle                 BIGINT NOT NULL,   -- periods since anchor_at
  period_start          BIGINT NOT NULL,
  period_end            BIGINT NOT NULL,
  trial_end             BIGINT,
  cancel_at_period_end  BIGINT NOT NULL DEFAULT 0,
  past_due_since        BIGINT,
  retries               BIGINT NOT NULL DEFAULT 0,
  canceled_at           BIGINT,
  cancel_reason         TEXT NOT NULL DEFAULT '',
  version               BIGINT NOT NULL DEFAULT 1,
  created_at            BIGINT NOT NULL,
  updated_at            BIGINT NOT NULL
);
CREATE INDEX saas_subscriptions_org ON saas_subscriptions(org_id, state, created_at);
