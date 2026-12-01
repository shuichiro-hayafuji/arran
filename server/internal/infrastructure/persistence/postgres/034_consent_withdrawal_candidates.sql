-- Local candidates only. An intent is not an external receipt.
CREATE TABLE consent_withdrawal_candidates (
 user_id BIGINT NOT NULL,
 operation_id TEXT NOT NULL UNIQUE CHECK (operation_id ~ '^[0-9a-f]{32}$'),
 owner_id TEXT NOT NULL CHECK (owner_id ~ '^[0-9a-f]{32}$'),
 ledger_id TEXT NOT NULL CHECK (ledger_id ~ '^[0-9a-f]{32}$'),
 policy_version TEXT NOT NULL CHECK (length(trim(policy_version)) > 0),
 requested_policy_version TEXT NOT NULL CHECK (length(trim(requested_policy_version)) > 0),
 PRIMARY KEY(user_id,operation_id),
 FOREIGN KEY(user_id,operation_id) REFERENCES evidence_intents(user_id,operation_id),
 FOREIGN KEY(user_id,owner_id) REFERENCES users(id,evidence_owner_id)
);
CREATE TRIGGER consent_withdrawal_candidates_immutable BEFORE UPDATE OR DELETE ON consent_withdrawal_candidates FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
CREATE FUNCTION protect_consent_withdrawal_candidate_intent() RETURNS trigger AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM consent_withdrawal_candidates c WHERE c.user_id=OLD.user_id AND c.operation_id=OLD.operation_id) THEN
  IF TG_OP='DELETE' THEN RAISE EXCEPTION 'consent withdrawal intent is immutable'; END IF;
  IF NEW.user_id IS DISTINCT FROM OLD.user_id OR NEW.operation_id IS DISTINCT FROM OLD.operation_id OR NEW.owner_id IS DISTINCT FROM OLD.owner_id OR NEW.ledger_id IS DISTINCT FROM OLD.ledger_id OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.policy_version IS DISTINCT FROM OLD.policy_version OR NEW.related_operation_id IS DISTINCT FROM OLD.related_operation_id OR NEW.format_version IS DISTINCT FROM OLD.format_version OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
   RAISE EXCEPTION 'consent withdrawal intent identity is immutable';
  END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER protect_consent_withdrawal_candidate_intent BEFORE UPDATE OR DELETE ON evidence_intents FOR EACH ROW EXECUTE FUNCTION protect_consent_withdrawal_candidate_intent();
-- Mirrors restoreevidence.Digest: UTF-8 bytes with 64-bit big-endian lengths.
CREATE FUNCTION consent_candidate_event_digest(ledger TEXT, owner_id TEXT, operation TEXT, policy TEXT, previous TEXT, generation BIGINT) RETURNS TEXT LANGUAGE SQL IMMUTABLE STRICT AS $$
 SELECT encode(sha256(
  int8send(octet_length(convert_to(ledger,'UTF8'))::bigint)||convert_to(ledger,'UTF8')||
  int8send(octet_length(convert_to(owner_id,'UTF8'))::bigint)||convert_to(owner_id,'UTF8')||
  int8send(octet_length(convert_to(operation,'UTF8'))::bigint)||convert_to(operation,'UTF8')||
  int8send(0::bigint)||
  int8send(octet_length(convert_to(policy,'UTF8'))::bigint)||convert_to(policy,'UTF8')||
  int8send(octet_length(convert_to('consent_withdrawn','UTF8'))::bigint)||convert_to('consent_withdrawn','UTF8')||
  int8send(octet_length(convert_to(previous,'UTF8'))::bigint)||convert_to(previous,'UTF8')||int8send(generation)
 ),'hex')
$$;
CREATE FUNCTION consent_has_unverified_candidate(uid BIGINT) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM consent_withdrawal_candidates c
 LEFT JOIN evidence_intents i ON i.user_id=c.user_id AND i.operation_id=c.operation_id
 LEFT JOIN evidence_operation_namespace n ON n.operation_id=c.operation_id
 WHERE c.user_id=uid AND NOT COALESCE(
 i.state='witnessed' AND i.owner_id=c.owner_id AND i.ledger_id=c.ledger_id AND i.kind='consent_withdrawn' AND i.policy_version=c.policy_version AND i.format_version=1 AND i.related_operation_id IS NULL
 AND i.attempt_generation>0 AND ((i.attempt_generation=1 AND i.attempt_previous='') OR (i.attempt_generation>1 AND i.attempt_previous ~ '^[0-9a-f]{64}$'))
 AND i.event_generation=i.attempt_generation AND i.event_digest=i.attempt_digest AND i.attempt_digest ~ '^[0-9a-f]{64}$'
 AND n.operation_id=c.operation_id AND n.owner_user_id=c.user_id AND n.source='intent' AND n.request_operation_id=''
 AND i.attempt_digest=consent_candidate_event_digest(c.ledger_id,c.owner_id,c.operation_id,c.policy_version,i.attempt_previous,i.attempt_generation),FALSE));
$$;
CREATE FUNCTION protect_unwitnessed_consent_withdrawal() RETURNS trigger AS $$
DECLARE uid BIGINT; blocked BOOLEAN;
BEGIN
 IF TG_OP='DELETE' THEN uid:=OLD.user_id; ELSE uid:=NEW.user_id; END IF;
 blocked := consent_has_unverified_candidate(uid);
 IF blocked AND (TG_OP='DELETE' OR NEW.granted_version IS NOT NULL OR NOT NEW.withdrawal_pending) THEN RAISE EXCEPTION 'consent withdrawal awaits evidence'; END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER protect_unwitnessed_consent_withdrawal BEFORE INSERT OR UPDATE OR DELETE ON ai_user_consents FOR EACH ROW EXECUTE FUNCTION protect_unwitnessed_consent_withdrawal();
CREATE FUNCTION protect_unwitnessed_consent_send() RETURNS trigger AS $$
BEGIN
 IF consent_has_unverified_candidate(NEW.user_id) THEN RAISE EXCEPTION 'consent withdrawal awaits evidence'; END IF;
 RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER protect_unwitnessed_consent_send BEFORE INSERT ON ai_consent_inflight FOR EACH ROW EXECUTE FUNCTION protect_unwitnessed_consent_send();
INSERT INTO schema_migrations(version,applied_at) VALUES (34,CURRENT_TIMESTAMP);
