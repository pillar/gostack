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
  key_id           TEXT NOT NULL,                 -- API key that made the request
  request_id       TEXT NOT NULL,                 -- X-Request-ID of the proxied request
  model            TEXT NOT NULL,                 -- public model id
  upstream_model   TEXT NOT NULL,
  kind             TEXT NOT NULL CHECK (kind IN ('chat','embeddings')),
  stream           INTEGER NOT NULL DEFAULT 0,
  status           TEXT NOT NULL CHECK (status IN ('pending','succeeded','interrupted','failed','abandoned')),
  estimated        INTEGER NOT NULL DEFAULT 0,    -- 1: tokens estimated (usage missing or stream cut)
  capped           INTEGER NOT NULL DEFAULT 0,    -- 1: actual cost exceeded the reservation; charged the reservation
  input_tokens     INTEGER NOT NULL DEFAULT 0,
  output_tokens    INTEGER NOT NULL DEFAULT 0,
  currency         TEXT NOT NULL,
  input_price      INTEGER NOT NULL,              -- minor units per 1M input tokens (snapshot)
  output_price     INTEGER NOT NULL,              -- minor units per 1M output tokens (snapshot)
  reserved         INTEGER NOT NULL DEFAULT 0,    -- amount reserved before the upstream call
  cost             INTEGER NOT NULL DEFAULT 0,    -- amount charged (settled)
  reservation_id   TEXT NOT NULL DEFAULT '',
  billing_state    TEXT NOT NULL CHECK (billing_state IN ('none','reserved','settled','released','error')),
  upstream_status  INTEGER NOT NULL DEFAULT 0,
  error_code       TEXT NOT NULL DEFAULT '',
  latency_ms       INTEGER NOT NULL DEFAULT 0,
  created_at       INTEGER NOT NULL,
  finished_at      INTEGER,
  PRIMARY KEY (tenant_id, id)
) STRICT, WITHOUT ROWID;
CREATE INDEX maas_usage_tenant_time ON maas_usage(tenant_id, created_at, id);
CREATE INDEX maas_usage_tenant_model_time ON maas_usage(tenant_id, model, created_at);
CREATE INDEX maas_usage_pending ON maas_usage(status, created_at);

CREATE TRIGGER maas_usage_finalize_once BEFORE UPDATE ON maas_usage WHEN OLD.status <> 'pending'
BEGIN SELECT RAISE(ABORT, 'maas_usage rows are immutable once finalized'); END;
CREATE TRIGGER maas_usage_immutable_delete BEFORE DELETE ON maas_usage
BEGIN SELECT RAISE(ABORT, 'maas_usage is append-only'); END;
