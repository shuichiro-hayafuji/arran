-- A legacy withdrawal never authorizes deletion. The old completion path
-- must roll back if it tries to complete a combined request.
ALTER TABLE withdrawal_requests
  ADD COLUMN deletion_requested BOOLEAN NOT NULL DEFAULT FALSE,
  ADD CONSTRAINT deletion_requires_separate_completion
    CHECK (NOT deletion_requested OR completed_at IS NULL);
INSERT INTO schema_migrations(version, applied_at) VALUES (38, CURRENT_TIMESTAMP);
