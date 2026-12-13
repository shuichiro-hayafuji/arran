-- A cancellation records that no attempt was bound. It never erases an intent.
CREATE TABLE withdrawal_v2_cancellations (
  user_id BIGINT NOT NULL,
  operation_id TEXT NOT NULL,
  cancelled_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (user_id, operation_id),
  FOREIGN KEY (user_id, operation_id) REFERENCES evidence_intents(user_id, operation_id)
);
INSERT INTO schema_migrations(version, applied_at) VALUES (26, CURRENT_TIMESTAMP);
