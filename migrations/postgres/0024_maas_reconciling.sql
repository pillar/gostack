-- PostgreSQL twin of migrations/sqlite/0024_maas_reconciling.sql.
-- MaaS: a usage row whose settlement could not be written (persistent store
-- overload) is parked as status 'reconciling' with billing_state 'uncertain'.
ALTER TABLE maas_usage DROP CONSTRAINT maas_usage_status_check;
ALTER TABLE maas_usage ADD CONSTRAINT maas_usage_status_check
  CHECK (status IN ('pending','succeeded','interrupted','failed','abandoned','reconciling'));
ALTER TABLE maas_usage DROP CONSTRAINT maas_usage_billing_state_check;
ALTER TABLE maas_usage ADD CONSTRAINT maas_usage_billing_state_check
  CHECK (billing_state IN ('none','reserved','settled','released','error','uncertain'));
DROP TRIGGER maas_usage_finalize_once ON maas_usage;
CREATE TRIGGER maas_usage_finalize_once BEFORE UPDATE ON maas_usage
  FOR EACH ROW WHEN (OLD.status NOT IN ('pending','reconciling')) EXECUTE FUNCTION gostack_append_only();
