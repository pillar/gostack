-- PostgreSQL twin of migrations/sqlite/0021_maas.sql (INTEGER -> BIGINT).
-- MaaS kit (kits/maas): metered access to OpenAI-compatible model upstreams,
-- charged against prepaid billing accounts (modules/billing).
--
-- One row per proxied request. A row is inserted as 'pending' after the
-- billing reservation is committed and finalized exactly once (pending ->
-- succeeded|interrupted|failed|abandoned); afterwards it is immutable and rows
-- are never deleted (triggers).
CREATE TABLE maas_usage (
  tenant_id        TEXT NOT NULL,
  id               TEXT NOT NULL,
  key_id           TEXT NOT NULL,
  request_id       TEXT NOT NULL,
  model            TEXT NOT NULL,
  upstream_model   TEXT NOT NULL,
  kind             TEXT NOT NULL CHECK (kind IN ('chat','embeddings')),
  stream           BIGINT NOT NULL DEFAULT 0,
  status           TEXT NOT NULL CHECK (status IN ('pending','succeeded','interrupted','failed','abandoned')),
  estimated        BIGINT NOT NULL DEFAULT 0,
  capped           BIGINT NOT NULL DEFAULT 0,
  input_tokens     BIGINT NOT NULL DEFAULT 0,
  output_tokens    BIGINT NOT NULL DEFAULT 0,
  currency         TEXT NOT NULL,
  input_price      BIGINT NOT NULL,
  output_price     BIGINT NOT NULL,
  reserved         BIGINT NOT NULL DEFAULT 0,
  cost             BIGINT NOT NULL DEFAULT 0,
  reservation_id   TEXT NOT NULL DEFAULT '',
  billing_state    TEXT NOT NULL CHECK (billing_state IN ('none','reserved','settled','released','error')),
  upstream_status  BIGINT NOT NULL DEFAULT 0,
  error_code       TEXT NOT NULL DEFAULT '',
  latency_ms       BIGINT NOT NULL DEFAULT 0,
  created_at       BIGINT NOT NULL,
  finished_at      BIGINT,
  PRIMARY KEY (tenant_id, id)
);
CREATE INDEX maas_usage_tenant_time ON maas_usage(tenant_id, created_at, id);
CREATE INDEX maas_usage_tenant_model_time ON maas_usage(tenant_id, model, created_at);
CREATE INDEX maas_usage_pending ON maas_usage(status, created_at);

CREATE TRIGGER maas_usage_finalize_once BEFORE UPDATE ON maas_usage
  FOR EACH ROW WHEN (OLD.status <> 'pending') EXECUTE FUNCTION gostack_append_only();
CREATE TRIGGER maas_usage_immutable_delete BEFORE DELETE ON maas_usage
  FOR EACH ROW EXECUTE FUNCTION gostack_append_only();
CREATE TRIGGER maas_usage_immutable_truncate BEFORE TRUNCATE ON maas_usage
  FOR EACH STATEMENT EXECUTE FUNCTION gostack_append_only();
