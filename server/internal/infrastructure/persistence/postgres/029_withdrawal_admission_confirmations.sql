-- Unconnected observation candidate, not an accepted withdrawal. External
-- authority and exclusive writer fencing must be proven independently.
CREATE TABLE withdrawal_admission_confirmations (
 user_id BIGINT NOT NULL,
 request_operation_id TEXT NOT NULL,
 confirmation_operation_id TEXT NOT NULL,
 generation BIGINT NOT NULL CHECK (generation > 1),
 digest TEXT NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
 confirmed_at TIMESTAMPTZ NOT NULL,
 eligible_at TIMESTAMPTZ NOT NULL,
 PRIMARY KEY (user_id,request_operation_id),
 FOREIGN KEY (user_id,request_operation_id) REFERENCES withdrawal_admission_attempts(user_id,request_operation_id),
 CHECK (eligible_at > confirmed_at)
);
CREATE TRIGGER withdrawal_admission_confirmations_immutable BEFORE UPDATE OR DELETE ON withdrawal_admission_confirmations FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
INSERT INTO schema_migrations(version,applied_at) VALUES (29,CURRENT_TIMESTAMP);
