-- Run once in a dedicated database, never on restore. Keep its owner separate
-- from the job login. Do not include this database in application restores.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path = pg_catalog;
DO $$ BEGIN
  IF to_regclass('public.users') IS NOT NULL THEN
    RAISE EXCEPTION 'application database is not a deletion journal';
  END IF;
END $$;
CREATE TABLE public.deletion_journal_head (
  singleton boolean PRIMARY KEY CHECK (singleton),
  ledger_id text NOT NULL CHECK (ledger_id ~ '^[0-9a-f]{32}$'),
  position bigint NOT NULL CHECK (position >= 0),
  digest text NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$')
);
CREATE TABLE public.deletion_journal_entries (
  position bigint PRIMARY KEY CHECK (position > 0),
  owner_id text NOT NULL UNIQUE CHECK (owner_id ~ '^[0-9a-f]{32}$'),
  digest text NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$')
);
REVOKE ALL ON public.deletion_journal_head, public.deletion_journal_entries FROM PUBLIC;
INSERT INTO public.deletion_journal_head VALUES
  (true, :'ledger_id', 0, encode(sha256(convert_to('arran-deletions-v1:' || :'ledger_id','UTF8')), 'hex'));

-- Appending is the sole mutation granted to the deletion job. Advance the
-- head in the same transaction, without granting UPDATE on either table.
CREATE FUNCTION public.advance_deletion_journal() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
  IF NOT EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid()
    AND classid=1634890337 AND objid=140 AND objsubid=2 AND mode='ExclusiveLock' AND granted)
  THEN RAISE EXCEPTION 'missing journal lock'; END IF;
  UPDATE public.deletion_journal_head
    SET position = NEW.position, digest = NEW.digest
    WHERE singleton AND position + 1 = NEW.position
      AND NEW.digest = encode(sha256(convert_to(digest || ':' || NEW.position::text || ':' || NEW.owner_id,'UTF8')), 'hex');
  IF NOT FOUND THEN RAISE EXCEPTION 'unexpected deletion journal head'; END IF;
  RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION public.advance_deletion_journal() FROM PUBLIC;
CREATE TRIGGER deletion_journal_advance AFTER INSERT ON public.deletion_journal_entries
  FOR EACH ROW EXECUTE FUNCTION public.advance_deletion_journal();
COMMIT;
-- Grant the separate job login SELECT on both tables and INSERT only on
-- public.deletion_journal_entries. The runtime API must have no access.
