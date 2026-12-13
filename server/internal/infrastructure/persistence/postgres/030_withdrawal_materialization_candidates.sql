-- Candidate only: acceptance/replay authority is not established.
CREATE TABLE withdrawal_materialization_candidates (
 user_id BIGINT PRIMARY KEY REFERENCES users(id),
 request_operation_id TEXT NOT NULL,
 confirmation_operation_id TEXT NOT NULL UNIQUE,
 owner_id TEXT NOT NULL,
 ledger_id TEXT NOT NULL,
 generation BIGINT NOT NULL CHECK (generation > 1),
 digest TEXT NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
 logical_at TIMESTAMPTZ NOT NULL,
 materialized_at TIMESTAMPTZ NOT NULL,
 eligible_at TIMESTAMPTZ NOT NULL,
 FOREIGN KEY (user_id,request_operation_id) REFERENCES withdrawal_admission_confirmations(user_id,request_operation_id),
 CHECK (eligible_at > materialized_at)
);
CREATE TRIGGER withdrawal_materialization_candidates_immutable BEFORE UPDATE OR DELETE ON withdrawal_materialization_candidates FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
INSERT INTO schema_migrations(version,applied_at) VALUES (30,CURRENT_TIMESTAMP);
