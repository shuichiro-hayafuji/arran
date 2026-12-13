-- Local idempotency only: neither candidate ID nor receipt proves authority.
CREATE TABLE restore_candidate_runs (
 run_id TEXT PRIMARY KEY CHECK (run_id ~ '^[0-9a-f]{32}$'),
 candidate_id TEXT NOT NULL UNIQUE CHECK (candidate_id ~ '^[0-9a-f]{32}$'),
 ledger_id TEXT NOT NULL CHECK (ledger_id ~ '^[0-9a-f]{32}$'),
 head_generation BIGINT NOT NULL CHECK (head_generation > 0),
 head_digest TEXT NOT NULL CHECK (head_digest ~ '^[0-9a-f]{64}$'),
 plan_digest TEXT NOT NULL CHECK (plan_digest ~ '^[0-9a-f]{64}$')
);
CREATE UNIQUE INDEX restore_candidate_runs_singleton ON restore_candidate_runs ((TRUE));
CREATE TRIGGER restore_candidate_runs_immutable BEFORE UPDATE OR DELETE ON restore_candidate_runs FOR EACH ROW EXECUTE FUNCTION reject_withdrawal_admission_candidate_mutation();
INSERT INTO schema_migrations(version,applied_at) VALUES (33,CURRENT_TIMESTAMP);
