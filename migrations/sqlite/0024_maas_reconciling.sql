-- MaaS: a usage row whose settlement could not be written (persistent store
-- overload) is parked as status 'reconciling' with billing_state 'uncertain'
-- (the billing reservation was moved to reconciling with MarkUncertain).
-- Maintain finalizes it once an operator resolved the reservation.
-- SQLite cannot alter CHECK constraints: rebuild the table (no data change).
CREATE TABLE maas_usage_v2 (
  tenant_id        TEXT NOT NULL,
  id               TEXT NOT NULL,
  key_id           TEXT NOT NULL,
  request_id       TEXT NOT NULL,
  model            TEXT NOT NULL,
  upstream_model   TEXT NOT NULL,
  kind             TEXT NOT NULL CHECK (kind IN ('chat','embeddings')),
  stream           INTEGER NOT NULL DEFAULT 0,
  status           TEXT NOT NULL CHECK (status IN ('pending','succeeded','interrupted','failed','abandoned','reconciling')),
  estimated        INTEGER NOT NULL DEFAULT 0,
  capped           INTEGER NOT NULL DEFAULT 0,
  input_tokens     INTEGER NOT NULL DEFAULT 0,
  output_tokens    INTEGER NOT NULL DEFAULT 0,
  currency         TEXT NOT NULL,
  input_price      INTEGER NOT NULL,
  output_price     INTEGER NOT NULL,
  reserved         INTEGER NOT NULL DEFAULT 0,
  cost             INTEGER NOT NULL DEFAULT 0,
  reservation_id   TEXT NOT NULL DEFAULT '',
  billing_state    TEXT NOT NULL CHECK (billing_state IN ('none','reserved','settled','released','error','uncertain')),
  upstream_status  INTEGER NOT NULL DEFAULT 0,
  error_code       TEXT NOT NULL DEFAULT '',
  latency_ms       INTEGER NOT NULL DEFAULT 0,
  created_at       INTEGER NOT NULL,
  finished_at      INTEGER,
  PRIMARY KEY (tenant_id, id)
) STRICT, WITHOUT ROWID;
INSERT INTO maas_usage_v2 SELECT tenant_id,id,key_id,request_id,model,upstream_model,kind,stream,status,estimated,capped,
  input_tokens,output_tokens,currency,input_price,output_price,reserved,cost,reservation_id,billing_state,upstream_status,
  error_code,latency_ms,created_at,finished_at FROM maas_usage;
DROP TABLE maas_usage;
ALTER TABLE maas_usage_v2 RENAME TO maas_usage;
CREATE INDEX maas_usage_tenant_time ON maas_usage(tenant_id, created_at, id);
CREATE INDEX maas_usage_tenant_model_time ON maas_usage(tenant_id, model, created_at);
CREATE INDEX maas_usage_pending ON maas_usage(status, created_at);

CREATE TRIGGER maas_usage_finalize_once BEFORE UPDATE ON maas_usage WHEN OLD.status NOT IN ('pending','reconciling')
BEGIN SELECT RAISE(ABORT, 'maas_usage rows are immutable once finalized'); END;
CREATE TRIGGER maas_usage_immutable_delete BEFORE DELETE ON maas_usage
BEGIN SELECT RAISE(ABORT, 'maas_usage is append-only'); END;
