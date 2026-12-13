-- The exact proposed v3 append is immutable and remains unconfirmed. Runtime
-- cannot insert it, and no row here grants admission or batch permission.
CREATE TABLE withdrawal_admission_attempts (
 user_id BIGINT NOT NULL,
 request_operation_id TEXT NOT NULL,
 confirmation_operation_id TEXT NOT NULL CHECK (confirmation_operation_id ~ '^[0-9a-f]{32}$'),
 generation BIGINT NOT NULL CHECK (generation > 1),
 previous TEXT NOT NULL CHECK (previous ~ '^[0-9a-f]{64}$'),
 digest TEXT NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
 PRIMARY KEY (user_id,request_operation_id),
 FOREIGN KEY (user_id,request_operation_id) REFERENCES withdrawal_admission_candidates(user_id,request_operation_id)
);
CREATE TRIGGER withdrawal_admission_attempts_immutable BEFORE UPDATE OR DELETE ON withdrawal_admission_attempts FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
INSERT INTO schema_migrations(version,applied_at) VALUES (28,CURRENT_TIMESTAMP);
