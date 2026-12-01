-- Local pending evidence only; this does not establish external authority.
ALTER TABLE evidence_operation_namespace DROP CONSTRAINT evidence_operation_namespace_source_check;
ALTER TABLE evidence_operation_namespace ADD CONSTRAINT evidence_operation_namespace_source_check CHECK (source IN ('intent','admission_confirmation','withdrawal_completion'));
CREATE UNIQUE INDEX evidence_one_withdrawal_completion ON evidence_operation_namespace(owner_user_id,request_operation_id) WHERE source='withdrawal_completion';
CREATE TABLE withdrawal_completion_candidates (
 user_id BIGINT PRIMARY KEY REFERENCES withdrawal_materialization_candidates(user_id),
 request_operation_id TEXT NOT NULL,
 confirmation_operation_id TEXT NOT NULL,
 completion_operation_id TEXT NOT NULL UNIQUE CHECK (completion_operation_id ~ '^[0-9a-f]{32}$'),
 owner_id TEXT NOT NULL CHECK (owner_id ~ '^[0-9a-f]{32}$'),
 ledger_id TEXT NOT NULL CHECK (ledger_id ~ '^[0-9a-f]{32}$'),
 admission_generation BIGINT NOT NULL CHECK (admission_generation > 1),
 admission_digest TEXT NOT NULL CHECK (admission_digest ~ '^[0-9a-f]{64}$'),
 processed_at TIMESTAMPTZ NOT NULL,
 FOREIGN KEY (user_id,request_operation_id) REFERENCES withdrawal_admission_confirmations(user_id,request_operation_id)
);
CREATE TRIGGER withdrawal_completion_candidates_immutable BEFORE UPDATE OR DELETE ON withdrawal_completion_candidates FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
INSERT INTO schema_migrations(version,applied_at) VALUES (31,CURRENT_TIMESTAMP);
