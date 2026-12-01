-- Local record of an exact externally observed owner-state drain. Not authority.
CREATE TABLE consent_withdrawal_drains (
 user_id BIGINT NOT NULL,
 operation_id TEXT NOT NULL,
 owner_id TEXT NOT NULL,
 ledger_id TEXT NOT NULL,
 event_generation BIGINT NOT NULL CHECK(event_generation>0),
 event_digest TEXT NOT NULL CHECK(event_digest ~ '^[0-9a-f]{64}$'),
 PRIMARY KEY(user_id,operation_id),
 FOREIGN KEY(user_id,operation_id) REFERENCES consent_withdrawal_candidates(user_id,operation_id)
);
CREATE TRIGGER consent_withdrawal_drains_immutable BEFORE UPDATE OR DELETE ON consent_withdrawal_drains FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
-- Extend the old-binary guard: a valid witness alone cannot finish until the
-- same event has a durable, exact drain confirmation.
-- DynamoDB lease and PostgreSQL commits cannot be made atomic here. Until a
-- trusted exclusive boundary is established, even a matching drain receipt is
-- unconfirmed and cannot release pending via current or old binary SQL.
CREATE OR REPLACE FUNCTION consent_has_unverified_candidate(uid BIGINT) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM consent_withdrawal_candidates c WHERE c.user_id=uid);
$$;
INSERT INTO schema_migrations(version,applied_at) VALUES (35,CURRENT_TIMESTAMP);
