-- Revocation generation binds a grant to the state shown to its owner.
ALTER TABLE ai_user_consents ADD COLUMN consent_generation BIGINT NOT NULL DEFAULT 0 CHECK (consent_generation >= 0);

-- A fresh withdrawal invalidates every previously displayed generation. This
-- trigger also covers older withdrawal binaries and direct pending writes.
CREATE FUNCTION ai_consent_advance_generation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
   IF NEW.withdrawal_pending THEN NEW.consent_generation=1; END IF;
 ELSIF NEW.withdrawal_pending IS DISTINCT FROM OLD.withdrawal_pending THEN
   IF OLD.consent_generation=9223372036854775807 THEN RAISE EXCEPTION 'consent generation exhausted'; END IF;
   NEW.consent_generation=OLD.consent_generation+1;
 ELSIF NEW.consent_generation IS DISTINCT FROM OLD.consent_generation THEN
   RAISE EXCEPTION 'consent generation is managed by withdrawal';
 END IF;
 RETURN NEW;
END;
$$;
CREATE TRIGGER ai_consent_advance_generation BEFORE INSERT OR UPDATE ON ai_user_consents FOR EACH ROW EXECUTE FUNCTION ai_consent_advance_generation();

-- SECURITY DEFINER bodies are schema-qualified at migration time so callers
-- cannot redirect object resolution through a writable search_path.
DO $migration$
DECLARE schema_name TEXT := current_schema();
BEGIN
 EXECUTE format($sql$
 CREATE FUNCTION %1$I.ai_consent_grant_generation(uid BIGINT, policy TEXT, expected BIGINT)
 RETURNS BOOLEAN LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,%1$I AS $body$
 DECLARE current_generation BIGINT; pending BOOLEAN; active BOOLEAN; current_policy TEXT; description TEXT;
 BEGIN
   IF expected IS NULL OR expected<0 OR policy IS NULL OR length(trim(policy))=0 THEN RETURN FALSE; END IF;
   SELECT is_active INTO active FROM %1$I.users WHERE id=uid FOR UPDATE;
   IF NOT FOUND OR NOT active THEN RETURN FALSE; END IF;
   SELECT version,p.description INTO current_policy,description FROM %1$I.ai_consent_policy p WHERE singleton=TRUE;
   IF NOT FOUND OR current_policy IS DISTINCT FROM policy OR description IS NULL THEN RETURN FALSE; END IF;
   SELECT consent_generation,withdrawal_pending INTO current_generation,pending FROM %1$I.ai_user_consents WHERE user_id=uid;
   IF NOT FOUND THEN current_generation:=0; pending:=FALSE; END IF;
   IF pending OR current_generation<>expected OR EXISTS(SELECT 1 FROM %1$I.withdrawal_requests WHERE user_id=uid AND completed_at IS NULL) THEN RETURN FALSE; END IF;
   INSERT INTO %1$I.ai_user_consents(user_id,granted_version) VALUES(uid,policy)
    ON CONFLICT(user_id) DO UPDATE SET granted_version=EXCLUDED.granted_version,updated_at=CURRENT_TIMESTAMP;
   RETURN TRUE;
 END;
 $body$
 $sql$,schema_name);
 EXECUTE format('REVOKE ALL ON FUNCTION %I.ai_consent_grant_generation(BIGINT,TEXT,BIGINT) FROM PUBLIC',schema_name);
 EXECUTE format($sql$
 CREATE FUNCTION %1$I.ai_consent_begin_withdrawal(uid BIGINT)
 RETURNS VOID LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,%1$I AS $body$
 BEGIN
   PERFORM id FROM %1$I.users WHERE id=uid FOR UPDATE;
   IF NOT FOUND THEN RAISE EXCEPTION 'unknown user'; END IF;
   INSERT INTO %1$I.ai_user_consents(user_id,granted_version,withdrawal_pending) VALUES(uid,NULL,TRUE)
    ON CONFLICT(user_id) DO UPDATE SET granted_version=NULL,withdrawal_pending=TRUE,updated_at=CURRENT_TIMESTAMP;
 END;
 $body$
 $sql$,schema_name);
 EXECUTE format('REVOKE ALL ON FUNCTION %I.ai_consent_begin_withdrawal(BIGINT) FROM PUBLIC',schema_name);
 EXECUTE format($sql$
 CREATE FUNCTION %1$I.ai_consent_finish_withdrawal(uid BIGINT)
 RETURNS BOOLEAN LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,%1$I AS $body$
 DECLARE pending BOOLEAN; grant_version TEXT;
 BEGIN
   PERFORM id FROM %1$I.users WHERE id=uid FOR UPDATE;
   IF NOT FOUND THEN RETURN FALSE; END IF;
   SELECT withdrawal_pending,granted_version INTO pending,grant_version FROM %1$I.ai_user_consents WHERE user_id=uid FOR UPDATE;
   IF NOT FOUND OR NOT pending OR grant_version IS NOT NULL OR %1$I.consent_has_unverified_candidate(uid)
      OR EXISTS(SELECT 1 FROM %1$I.ai_consent_inflight WHERE user_id=uid) THEN RETURN FALSE; END IF;
   UPDATE %1$I.ai_user_consents SET withdrawal_pending=FALSE,updated_at=CURRENT_TIMESTAMP WHERE user_id=uid;
   RETURN FOUND;
 END;
 $body$
 $sql$,schema_name);
 EXECUTE format('REVOKE ALL ON FUNCTION %I.ai_consent_finish_withdrawal(BIGINT) FROM PUBLIC',schema_name);
END;
$migration$;
INSERT INTO schema_migrations(version,applied_at) VALUES (37,CURRENT_TIMESTAMP);
