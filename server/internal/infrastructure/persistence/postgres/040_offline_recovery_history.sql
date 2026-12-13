-- Keep every pre-existing receipt and the legacy path's singleton rule.
-- The offline command verifies candidate_id against the target database's
-- own administrator-set identity. candidate_id and run_id remain unique.
ALTER TABLE restore_candidate_runs ADD COLUMN offline_recovery BOOLEAN NOT NULL DEFAULT FALSE;
DROP INDEX restore_candidate_runs_singleton;
CREATE UNIQUE INDEX restore_candidate_runs_singleton ON restore_candidate_runs ((TRUE)) WHERE NOT offline_recovery;
INSERT INTO schema_migrations(version,applied_at) VALUES(40,CURRENT_TIMESTAMP);
