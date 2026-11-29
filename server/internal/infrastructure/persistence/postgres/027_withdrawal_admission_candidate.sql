-- This is an unconfirmed reservation, not an accepted withdrawal. Runtime
-- cannot create it; external authority and release boundaries are unresolved.
-- Freeze old writers before the snapshot used for the backfill. The lock is
-- retained through trigger installation and the enclosing migration commit.
LOCK TABLE evidence_intents IN SHARE ROW EXCLUSIVE MODE;
CREATE TABLE evidence_operation_namespace (
  operation_id TEXT PRIMARY KEY CHECK (operation_id ~ '^[0-9a-f]{32}$'),
  owner_user_id BIGINT NOT NULL,
  source TEXT NOT NULL CHECK (source IN ('intent','admission_confirmation')),
  request_operation_id TEXT NOT NULL DEFAULT ''
);
INSERT INTO evidence_operation_namespace(operation_id,owner_user_id,source)
  SELECT operation_id,user_id,'intent' FROM evidence_intents;
CREATE OR REPLACE FUNCTION reserve_evidence_intent_operation() RETURNS trigger AS $$
DECLARE valid_reservation BOOLEAN;
BEGIN
  EXECUTE format('INSERT INTO %I.evidence_operation_namespace(operation_id,owner_user_id,source) VALUES($1,$2,''intent'') ON CONFLICT DO NOTHING', TG_TABLE_SCHEMA) USING NEW.operation_id, NEW.user_id;
  EXECUTE format('SELECT EXISTS(SELECT 1 FROM %I.evidence_operation_namespace WHERE operation_id=$1 AND owner_user_id=$2 AND source=''intent'')', TG_TABLE_SCHEMA) INTO valid_reservation USING NEW.operation_id, NEW.user_id;
  IF NOT valid_reservation THEN
    RAISE EXCEPTION 'operation ID is reserved';
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql SET search_path=pg_catalog;
CREATE TRIGGER evidence_intent_reserve_operation AFTER INSERT ON evidence_intents
  FOR EACH ROW EXECUTE FUNCTION reserve_evidence_intent_operation();
CREATE OR REPLACE FUNCTION reject_evidence_operation_change() RETURNS trigger AS $$
BEGIN
  IF NEW.operation_id IS DISTINCT FROM OLD.operation_id OR NEW.user_id IS DISTINCT FROM OLD.user_id THEN
    RAISE EXCEPTION 'evidence operation identity is immutable';
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER evidence_intent_identity_immutable BEFORE UPDATE OF user_id,operation_id ON evidence_intents
  FOR EACH ROW EXECUTE FUNCTION reject_evidence_operation_change();
CREATE TABLE withdrawal_admission_candidates (
  user_id BIGINT NOT NULL,
  request_operation_id TEXT NOT NULL,
  confirmation_operation_id TEXT NOT NULL UNIQUE CHECK (confirmation_operation_id ~ '^[0-9a-f]{32}$'),
  owner_id TEXT NOT NULL CHECK (owner_id ~ '^[0-9a-f]{32}$'),
  ledger_id TEXT NOT NULL CHECK (ledger_id ~ '^[0-9a-f]{32}$'),
  attempt_generation BIGINT NOT NULL CHECK (attempt_generation > 0),
  attempt_digest TEXT NOT NULL CHECK (attempt_digest ~ '^[0-9a-f]{64}$'),
  logical_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (user_id, request_operation_id),
  FOREIGN KEY (user_id, request_operation_id) REFERENCES evidence_intents(user_id, operation_id),
  CHECK (confirmation_operation_id <> request_operation_id)
);
CREATE OR REPLACE FUNCTION reserve_admission_confirmation_operation() RETURNS trigger AS $$
DECLARE valid_reservation BOOLEAN;
BEGIN
  EXECUTE format('INSERT INTO %I.evidence_operation_namespace(operation_id,owner_user_id,source,request_operation_id) VALUES($1,$2,''admission_confirmation'',$3) ON CONFLICT DO NOTHING', TG_TABLE_SCHEMA) USING NEW.confirmation_operation_id, NEW.user_id, NEW.request_operation_id;
  EXECUTE format('SELECT EXISTS(SELECT 1 FROM %I.evidence_operation_namespace WHERE operation_id=$1 AND owner_user_id=$2 AND source=''admission_confirmation'' AND request_operation_id=$3)', TG_TABLE_SCHEMA) INTO valid_reservation USING NEW.confirmation_operation_id, NEW.user_id, NEW.request_operation_id;
  IF NOT valid_reservation THEN
    RAISE EXCEPTION 'operation ID is reserved';
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql SET search_path=pg_catalog;
CREATE TRIGGER admission_confirmation_reserve_operation AFTER INSERT ON withdrawal_admission_candidates
  FOR EACH ROW EXECUTE FUNCTION reserve_admission_confirmation_operation();
CREATE OR REPLACE FUNCTION reject_withdrawal_admission_candidate_mutation() RETURNS trigger AS $$
BEGIN
  RAISE EXCEPTION 'withdrawal admission candidates are immutable';
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER withdrawal_admission_candidates_immutable
  BEFORE UPDATE OR DELETE ON withdrawal_admission_candidates
  FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
CREATE TRIGGER evidence_operation_namespace_immutable
  BEFORE UPDATE OR DELETE ON evidence_operation_namespace
  FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
INSERT INTO schema_migrations(version, applied_at) VALUES (27, CURRENT_TIMESTAMP);
