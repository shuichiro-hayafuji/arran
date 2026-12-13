-- A backup must retain its original journal identity. Migrating an older
-- backup creates a distinct identity and cannot authorize replay.
CREATE TABLE account_deletion_binding (
 singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
 ledger_id TEXT NOT NULL DEFAULT replace(gen_random_uuid()::text,'-','') CHECK(ledger_id ~ '^[0-9a-f]{32}$'),
 applied_count BIGINT NOT NULL DEFAULT 0 CHECK (applied_count >= 0),
 applied_digest TEXT NOT NULL DEFAULT ''
);
INSERT INTO account_deletion_binding DEFAULT VALUES;
INSERT INTO schema_migrations(version,applied_at) VALUES(39,CURRENT_TIMESTAMP);
