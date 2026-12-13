-- Run as postgres after every successful migrate. Runtime never owns objects
-- or inherits the migrator role. The ledger stays SELECT-only.
BEGIN;
GRANT USAGE ON SCHEMA public TO arran_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO arran_runtime;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO arran_runtime;
-- Users are provisioned by an operator, not by the runtime API. Runtime may
-- neither inject evidence identities nor physically remove accounts.
REVOKE INSERT, DELETE ON public.users FROM arran_runtime;
REVOKE INSERT, UPDATE, DELETE ON public.schema_migrations FROM arran_runtime;
GRANT SELECT ON public.schema_migrations TO arran_runtime;
-- Old binaries cannot grant without the generation-aware function. Withdrawal
-- and pending cleanup remain available through the narrow functions/columns.
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass('public.ai_user_consents') AND attname='consent_generation' AND NOT attisdropped) THEN
    IF to_regprocedure('public.ai_consent_grant_generation(bigint,text,bigint)') IS NULL OR to_regprocedure('public.ai_consent_begin_withdrawal(bigint)') IS NULL OR to_regprocedure('public.ai_consent_finish_withdrawal(bigint)') IS NULL THEN
      RAISE EXCEPTION 'consent generation functions are incomplete';
    END IF;
    -- A restore uses pg_restore --no-acl, which otherwise reinstates the
    -- default PUBLIC EXECUTE privilege on SECURITY DEFINER functions.
    REVOKE EXECUTE ON FUNCTION public.ai_consent_grant_generation(BIGINT,TEXT,BIGINT), public.ai_consent_begin_withdrawal(BIGINT), public.ai_consent_finish_withdrawal(BIGINT) FROM PUBLIC;
    REVOKE INSERT, UPDATE, DELETE ON public.ai_user_consents FROM arran_runtime;
    GRANT EXECUTE ON FUNCTION public.ai_consent_grant_generation(BIGINT,TEXT,BIGINT), public.ai_consent_begin_withdrawal(BIGINT), public.ai_consent_finish_withdrawal(BIGINT) TO arran_runtime;
  END IF;
END $$;
-- Policy text and its history are installed only by a privileged operator.
REVOKE INSERT, UPDATE, DELETE ON public.ai_consent_policy, public.ai_consent_policy_versions FROM arran_runtime;
REVOKE INSERT, DELETE ON public.ai_consent_policy_lock FROM arran_runtime;

DO $$ BEGIN
  IF to_regclass('public.account_deletion_receipts') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.account_deletion_receipts FROM arran_runtime;
  END IF;
  IF to_regclass('public.account_deletion_binding') IS NOT NULL THEN
    REVOKE ALL ON public.account_deletion_binding FROM arran_runtime;
  END IF;
  IF to_regclass('public.withdrawal_requests') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_requests FROM arran_runtime;
    GRANT INSERT (user_id) ON public.withdrawal_requests TO arran_runtime;
    IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass('public.withdrawal_requests') AND attname='deletion_requested' AND NOT attisdropped) THEN
      GRANT INSERT (deletion_requested) ON public.withdrawal_requests TO arran_runtime;
    END IF;
    GRANT UPDATE (completed_at) ON public.withdrawal_requests TO arran_runtime;
  END IF;
  IF to_regclass('public.withdrawal_batch_health') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_batch_health FROM arran_runtime;
    -- A table-level REVOKE alone does not remove the old column grant.
    REVOKE UPDATE (checked_at) ON public.withdrawal_batch_health FROM arran_runtime;
    UPDATE public.withdrawal_batch_health SET checked_at='epoch' WHERE singleton;
  END IF;
  IF to_regclass('public.withdrawal_v2_cancellations') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_v2_cancellations FROM arran_runtime;
  END IF;
  IF to_regclass('public.withdrawal_admission_candidates') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_admission_candidates FROM arran_runtime;
  END IF;
  IF to_regclass('public.evidence_operation_namespace') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.evidence_operation_namespace FROM arran_runtime;
  END IF;
  IF to_regclass('public.consent_withdrawal_drains') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.consent_withdrawal_drains FROM arran_runtime;
  END IF;
  IF to_regclass('public.consent_withdrawal_candidates') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.consent_withdrawal_candidates FROM arran_runtime;
  END IF;
  IF to_regclass('public.consent_external_intents') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.consent_external_intents FROM arran_runtime;
  END IF;
  IF to_regclass('public.restore_candidate_runs') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.restore_candidate_runs FROM arran_runtime;
  END IF;
  IF to_regclass('public.withdrawal_completion_attempts') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_completion_attempts FROM arran_runtime;
  END IF;
  IF to_regclass('public.withdrawal_completion_candidates') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_completion_candidates FROM arran_runtime;
  END IF;
  IF to_regclass('public.withdrawal_materialization_candidates') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_materialization_candidates FROM arran_runtime;
  END IF;
  IF to_regclass('public.withdrawal_admission_confirmations') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_admission_confirmations FROM arran_runtime;
  END IF;
  IF to_regclass('public.withdrawal_admission_attempts') IS NOT NULL THEN
    REVOKE INSERT, UPDATE, DELETE ON public.withdrawal_admission_attempts FROM arran_runtime;
  END IF;
  IF to_regclass('public.evidence_intents') IS NOT NULL THEN
    -- The outbox protocol is not connected or audited yet.
    REVOKE INSERT, UPDATE, DELETE ON public.evidence_intents FROM arran_runtime;
  END IF;
END $$;
COMMIT;
