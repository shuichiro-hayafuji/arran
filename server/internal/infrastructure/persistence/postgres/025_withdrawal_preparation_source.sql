-- Legacy v2 records may contain caller-supplied times and must not be
-- mistaken for times captured under the batch boundary lock.
ALTER TABLE evidence_intents ADD COLUMN preparation_source TEXT NOT NULL DEFAULT 'legacy';
ALTER TABLE evidence_intents ADD CONSTRAINT evidence_preparation_source_valid CHECK (
  preparation_source = 'legacy' OR
  (preparation_source = 'db_boundary' AND format_version = 2 AND kind = 'withdrawal_requested')
);
INSERT INTO schema_migrations(version, applied_at) VALUES (25, CURRENT_TIMESTAMP);
