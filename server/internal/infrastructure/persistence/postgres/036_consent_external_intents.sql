-- Unconnected external-first preparation. This is neither an accepted request
-- nor authority to update consent or run any user-facing operation.
CREATE TABLE consent_external_intents (
 user_id BIGINT PRIMARY KEY,
 operation_id TEXT NOT NULL UNIQUE CHECK (operation_id ~ '^[0-9a-f]{32}$'),
 owner_id TEXT NOT NULL CHECK (owner_id ~ '^[0-9a-f]{32}$'),
 ledger_id TEXT NOT NULL CHECK (ledger_id ~ '^[0-9a-f]{32}$'),
 policy_version TEXT NOT NULL CHECK (length(trim(policy_version)) > 0),
 requested_policy_version TEXT NOT NULL CHECK (length(trim(requested_policy_version)) > 0),
 FOREIGN KEY(user_id,operation_id) REFERENCES evidence_intents(user_id,operation_id),
 FOREIGN KEY(user_id,owner_id) REFERENCES users(id,evidence_owner_id)
);
CREATE TRIGGER consent_external_intents_immutable BEFORE UPDATE OR DELETE ON consent_external_intents FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
CREATE FUNCTION protect_consent_external_intent() RETURNS trigger AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM consent_external_intents c WHERE c.user_id=OLD.user_id AND c.operation_id=OLD.operation_id) THEN
  IF TG_OP='DELETE' THEN RAISE EXCEPTION 'external consent intent is immutable'; END IF;
  IF NEW.user_id IS DISTINCT FROM OLD.user_id OR NEW.operation_id IS DISTINCT FROM OLD.operation_id OR NEW.owner_id IS DISTINCT FROM OLD.owner_id OR NEW.ledger_id IS DISTINCT FROM OLD.ledger_id OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.policy_version IS DISTINCT FROM OLD.policy_version OR NEW.related_operation_id IS DISTINCT FROM OLD.related_operation_id OR NEW.format_version IS DISTINCT FROM OLD.format_version OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
   RAISE EXCEPTION 'external consent intent identity is immutable';
  END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER protect_consent_external_intent BEFORE UPDATE OR DELETE ON evidence_intents FOR EACH ROW EXECUTE FUNCTION protect_consent_external_intent();
INSERT INTO schema_migrations(version,applied_at) VALUES (36,CURRENT_TIMESTAMP);
