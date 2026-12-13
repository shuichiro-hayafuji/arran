-- Candidate only. A DB attempt is not external confirmation or restore authority.
CREATE TABLE withdrawal_completion_attempts (
 user_id BIGINT PRIMARY KEY REFERENCES withdrawal_completion_candidates(user_id),
 completion_operation_id TEXT NOT NULL CHECK (completion_operation_id ~ '^[0-9a-f]{32}$'),
 generation BIGINT NOT NULL CHECK (generation > 1),
 previous TEXT NOT NULL CHECK (previous ~ '^[0-9a-f]{64}$'),
 digest TEXT NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$')
);
CREATE TRIGGER withdrawal_completion_attempts_immutable BEFORE UPDATE OR DELETE ON withdrawal_completion_attempts FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
INSERT INTO schema_migrations(version,applied_at) VALUES (32,CURRENT_TIMESTAMP);
