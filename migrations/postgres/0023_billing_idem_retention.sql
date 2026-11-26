-- PostgreSQL twin of migrations/sqlite/0023_billing_idem_retention.sql.
-- Retention of billing idempotency records (billing.idempotency_retention):
-- Service.Maintain deletes records older than the retention in bounded batches.
CREATE INDEX billing_idempotency_created ON billing_idempotency(created_at);
