-- Maintained only by the isolated deletion transaction. No user information,
-- raw receipt or timestamps are needed to answer a possession-based query.
CREATE TABLE account_deletion_receipts (
 lookup_hash TEXT PRIMARY KEY CHECK (lookup_hash ~ '^[0-9a-f]{64}$')
);
REVOKE ALL ON account_deletion_receipts FROM PUBLIC;
INSERT INTO schema_migrations(version,applied_at) VALUES(41,CURRENT_TIMESTAMP);
