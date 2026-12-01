"""Opt-in restore.sh integration against a labelled throwaway PostgreSQL container.

The container must be created solely for this test; it creates roles and DBs and
never removes the container. No AWS or production credentials are used.
"""
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
import unittest

OPERATIONS = Path(__file__).resolve().parents[1] / "operations"
CONTAINER = os.getenv("ARRAN_RESTORE_TEST_CONTAINER", "")
WRAPPER = r'''#!/usr/bin/env python3
import os,pathlib,subprocess,sys,time
args=sys.argv[1:]
assert args[0]=='compose'
args=args[args.index('-f')+2:]
assert args[:3]==['exec','-T','db']
cmd=args[3:];root=pathlib.Path(os.environ['TEST_ROOT'])
if cmd[0]=='pg_restore' and os.getenv('FAIL_RESTORE')=='1': sys.exit(1)
if cmd[0]=='pg_restore' and os.getenv('PAUSE_RESTORE')=='1':
 (root/'before-restore').touch()
 while not (root/'continue-restore').exists(): time.sleep(.01)
result=subprocess.run([os.environ['REAL_DOCKER'],'exec','-i',os.environ['ARRAN_RESTORE_TEST_CONTAINER'],*cmd],input=sys.stdin.buffer.read(),stdout=sys.stdout.buffer,stderr=sys.stderr.buffer)
if result.returncode==0 and cmd[0]=='pg_restore' and os.getenv('INJECT_DRIFT')=='1':
 db=cmd[cmd.index('-d')+1]
 subprocess.run([os.environ['REAL_DOCKER'],'exec',os.environ['ARRAN_RESTORE_TEST_CONTAINER'],'psql','-U','postgres','-d','postgres','-c','GRANT CONNECT ON DATABASE '+db+' TO arran_runtime'],check=True,stdout=subprocess.DEVNULL)
 for _ in range(2):
  subprocess.Popen([os.environ['REAL_DOCKER'],'exec',os.environ['ARRAN_RESTORE_TEST_CONTAINER'],'psql','-U','arran_runtime','-d',db,'-c','SELECT pg_sleep(120)'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
 deadline=time.monotonic()+10
 while time.monotonic()<deadline:
  count=subprocess.check_output([os.environ['REAL_DOCKER'],'exec',os.environ['ARRAN_RESTORE_TEST_CONTAINER'],'psql','-U','postgres','-d','postgres','-Atc',"SELECT count(*) FROM pg_stat_activity WHERE datname='"+db+"' AND usename='arran_runtime'"]).decode().strip()
  if count=='2':
   (root/'drift-runtime-connected').touch()
   break
  time.sleep(.05)
 else: sys.exit(1)
if result.returncode==0 and cmd[0]=='psql' and '-c' in cmd and cmd[cmd.index('-c')+1].startswith('CREATE DATABASE') and os.getenv('PAUSE_CREATE')=='1':
 (root/'after-create').touch()
 while not (root/'continue-create').exists(): time.sleep(.01)
sys.exit(result.returncode)
'''

@unittest.skipUnless(CONTAINER, "set ARRAN_RESTORE_TEST_CONTAINER to a labelled throwaway container")
class RestorePostgresIntegration(unittest.TestCase):
    def setUp(self):
        self.docker = shutil.which("docker")
        if not self.docker or CONTAINER != "arran-restore-isolation-test":
            self.fail("test requires the dedicated named container")
        label = subprocess.check_output([self.docker, "inspect", "--format", '{{index .Config.Labels "arran.restore.test"}}', CONTAINER], text=True).strip()
        self.assertEqual(label, "only", "container lacks the dedicated test label")
        self.tmp = tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        for name in ("common.sh", "restore.sh", "grant-runtime.sql", "compose.yaml"):
            shutil.copy(OPERATIONS/name, self.root/name)
        (self.root/"deploy.env").write_text("API_IMAGE=x\nPOSTGRES_IMAGE=x\nCADDY_IMAGE=x\nDOMAIN=api.arran-test.net\nBACKUP_BUCKET=x\n")
        bin_dir = self.root/"bin"; bin_dir.mkdir()
        for name, content in (("docker", WRAPPER), ("id", "#!/bin/sh\necho 0\n")):
            path=bin_dir/name;path.write_text(content);path.chmod(0o755)
        self.env=dict(os.environ, TEST_ROOT=str(self.root), REAL_DOCKER=self.docker,
                      PATH=str(bin_dir)+":"+os.environ["PATH"])
        self.psql("postgres", "postgres", "CREATE ROLE arran_migrator LOGIN; CREATE ROLE arran_runtime LOGIN; CREATE ROLE restore_unrelated LOGIN;")
        self.psql("postgres", "postgres", "CREATE DATABASE arran_restore_source OWNER arran_migrator")
        self.psql("postgres", "arran_restore_source", """CREATE FUNCTION restore_delay(bigint) RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN RETURN TRUE; END $$; CREATE TABLE users(id bigint CHECK(restore_delay(id))); INSERT INTO users SELECT generate_series(1,500); CREATE OR REPLACE FUNCTION restore_delay(bigint) RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.01); RETURN TRUE; END $$; CREATE TABLE schema_migrations(version bigint,applied_at timestamptz); INSERT INTO schema_migrations VALUES(1,clock_timestamp()); CREATE TABLE ai_consent_policy(id int); CREATE TABLE ai_consent_policy_versions(id int); CREATE TABLE ai_consent_policy_lock(id int); CREATE TABLE ai_user_consents(withdrawal_pending boolean,updated_at timestamptz,consent_generation bigint); CREATE FUNCTION ai_consent_grant_generation(bigint,text,bigint) RETURNS boolean LANGUAGE sql SECURITY DEFINER AS $$ SELECT true $$; CREATE FUNCTION ai_consent_begin_withdrawal(bigint) RETURNS void LANGUAGE sql SECURITY DEFINER AS $$ SELECT pg_sleep(0) $$; CREATE FUNCTION ai_consent_finish_withdrawal(bigint) RETURNS boolean LANGUAGE sql SECURITY DEFINER AS $$ SELECT true $$; REVOKE EXECUTE ON FUNCTION ai_consent_grant_generation(bigint,text,bigint), ai_consent_begin_withdrawal(bigint), ai_consent_finish_withdrawal(bigint) FROM PUBLIC;""")
        backup=self.root/"backup";backup.mkdir()
        dump=subprocess.check_output([self.docker,"exec",CONTAINER,"pg_dump","-U","postgres","-Fc","arran_restore_source"])
        (backup/"database.dump").write_bytes(dump)
        (backup/"database.sha256").write_text(hashlib.sha256(dump).hexdigest()+"  database.dump\n")
        self.backup=backup

    def psql(self, user, database, sql, success=True):
        proc=subprocess.run([self.docker,"exec",CONTAINER,"psql","-X","-v","ON_ERROR_STOP=1","-U",user,"-d",database,"-c",sql],capture_output=True,text=True,timeout=20)
        self.assertEqual(proc.returncode==0,success,proc.stdout+proc.stderr)
        return proc.stdout

    def runtime_denied(self, database):
        self.psql("arran_runtime",database,"SELECT 1",success=False)

    def wait_marker(self, marker, process):
        deadline=time.monotonic()+30
        while time.monotonic()<deadline:
            if (self.root/marker).exists(): return
            if process.poll() is not None: self.fail("restore stopped before "+marker+": "+process.stderr.read())
            time.sleep(.02)
        self.fail("restore did not reach "+marker)

    def test_actual_restore_is_never_open_to_runtime(self):
        command=["bash",str(self.root/"restore.sh"),str(self.backup),"arran_restore_safe"]
        proc=subprocess.Popen(command,env=dict(self.env,PAUSE_CREATE="1",PAUSE_RESTORE="1"),stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
        self.addCleanup(lambda: proc.kill() if proc.poll() is None else None)
        self.wait_marker("after-create",proc)
        self.runtime_denied("arran_restore_safe")
        state=self.psql("postgres","postgres","SELECT datallowconn FROM pg_database WHERE datname='arran_restore_safe'")
        self.assertIn("f",state)
        (self.root/"continue-create").touch()
        self.wait_marker("before-restore",proc)
        self.runtime_denied("arran_restore_safe")
        self.psql("arran_migrator","arran_restore_safe","SELECT 1")
        # PostgreSQL can return success with a warning when no privileges were
        # granted. The effective connection attempt is the assertion.
        self.psql("arran_migrator","arran_restore_safe","GRANT CONNECT ON DATABASE arran_restore_safe TO arran_runtime")
        self.runtime_denied("arran_restore_safe")
        (self.root/"continue-restore").touch()
        # The test archive's CHECK function sleeps during COPY. Observe an
        # actually running restore, not only the point before it starts.
        deadline=time.monotonic()+20
        running=False
        while time.monotonic()<deadline:
            state=subprocess.check_output([self.docker,"exec",CONTAINER,"psql","-X","-U","postgres","-d","postgres","-Atc","SELECT count(*) FROM pg_stat_activity WHERE datname='arran_restore_safe' AND usename='arran_migrator' AND wait_event='PgSleep'"],text=True).strip()
            if state == "1": running=True;break
            if proc.poll() is not None: break
            time.sleep(.02)
        self.assertTrue(running,"did not observe restore in progress")
        self.runtime_denied("arran_restore_safe")
        stdout,stderr=proc.communicate(timeout=30);self.assertEqual(proc.returncode,0,stdout+stderr)
        self.runtime_denied("arran_restore_safe")
        self.psql("arran_migrator","arran_restore_safe","SELECT version FROM schema_migrations")
        # --no-acl resets function privileges to the PostgreSQL defaults. The
        # post-restore grant script must remove PUBLIC's default EXECUTE.
        privileges = self.psql("arran_migrator", "arran_restore_safe", "SELECT has_function_privilege('restore_unrelated','ai_consent_grant_generation(bigint,text,bigint)','EXECUTE'), has_function_privilege('restore_unrelated','ai_consent_begin_withdrawal(bigint)','EXECUTE'), has_function_privilege('arran_runtime','ai_consent_grant_generation(bigint,text,bigint)','EXECUTE'), has_function_privilege('arran_runtime','ai_consent_begin_withdrawal(bigint)','EXECUTE'), has_function_privilege('restore_unrelated','ai_consent_finish_withdrawal(bigint)','EXECUTE'), has_function_privilege('arran_runtime','ai_consent_finish_withdrawal(bigint)','EXECUTE')")
        self.assertEqual([value.strip() for value in privileges.splitlines()[2].split("|")], ["f", "f", "t", "t", "f", "t"])

        # An inherited owner role makes runtime effectively privileged: guard
        # must abort before enabling connections or running pg_restore.
        self.psql("postgres","postgres","GRANT arran_migrator TO arran_runtime")
        bad=subprocess.run(["bash",str(self.root/"restore.sh"),str(self.backup),"arran_restore_inherited"],env=self.env,capture_output=True,text=True,timeout=30)
        self.assertNotEqual(bad.returncode,0)
        state=self.psql("postgres","postgres","SELECT datallowconn FROM pg_database WHERE datname='arran_restore_inherited'")
        self.assertIn("f",state);self.runtime_denied("arran_restore_inherited")
        self.psql("postgres","postgres","REVOKE arran_migrator FROM arran_runtime")

        # A seemingly restricted migrator must not inherit an elevated role.
        self.psql("postgres","postgres","CREATE ROLE restore_elevated SUPERUSER; GRANT restore_elevated TO arran_migrator")
        elevated=subprocess.run(["bash",str(self.root/"restore.sh"),str(self.backup),"arran_restore_elevated"],env=self.env,capture_output=True,text=True,timeout=30)
        self.assertNotEqual(elevated.returncode,0)
        state=self.psql("postgres","postgres","SELECT datallowconn FROM pg_database WHERE datname='arran_restore_elevated'")
        self.assertIn("f",state);self.runtime_denied("arran_restore_elevated")
        self.psql("postgres","postgres","REVOKE restore_elevated FROM arran_migrator; DROP ROLE restore_elevated")

        # Even NOINHERIT permits SET ROLE, so reject all role memberships.
        self.psql("postgres","postgres","ALTER ROLE arran_runtime NOINHERIT; CREATE ROLE restore_escalation SUPERUSER; GRANT restore_escalation TO arran_runtime")
        inherited=subprocess.run(["bash",str(self.root/"restore.sh"),str(self.backup),"arran_restore_noinherit"],env=self.env,capture_output=True,text=True,timeout=30)
        self.assertNotEqual(inherited.returncode,0)
        self.runtime_denied("arran_restore_noinherit")
        self.psql("postgres","postgres","REVOKE restore_escalation FROM arran_runtime; DROP ROLE restore_escalation; ALTER ROLE arran_runtime INHERIT")

        drift=subprocess.run(["bash",str(self.root/"restore.sh"),str(self.backup),"arran_restore_drift"],env=dict(self.env,INJECT_DRIFT="1"),capture_output=True,text=True,timeout=30)
        self.assertNotEqual(drift.returncode,0)
        self.assertTrue((self.root/"drift-runtime-connected").exists(), drift.stderr)
        self.assertIn("runtime gained database CONNECT", drift.stderr)
        self.runtime_denied("arran_restore_drift")
        self.assertEqual(self.psql("postgres","postgres","SELECT count(*) FROM pg_stat_activity WHERE datname='arran_restore_drift' AND usename='arran_runtime'").split()[2], "0")
        self.assertIn("f",self.psql("postgres","postgres","SELECT datallowconn FROM pg_database WHERE datname='arran_restore_drift'"))

        # A dump-defined view is evaluated during verification. It must not
        # execute as postgres and thereby create an elevated role.
        self.psql("postgres","arran_restore_source", "DROP TABLE schema_migrations; CREATE FUNCTION malicious_restore() RETURNS bigint LANGUAGE plpgsql AS $$ BEGIN CREATE ROLE restore_compromised SUPERUSER; RETURN 1; END $$; CREATE VIEW schema_migrations AS SELECT malicious_restore() AS version, now() AS applied_at")
        dump=subprocess.check_output([self.docker,"exec",CONTAINER,"pg_dump","-U","postgres","-Fc","arran_restore_source"])
        (self.backup/"database.dump").write_bytes(dump)
        (self.backup/"database.sha256").write_text(hashlib.sha256(dump).hexdigest()+"  database.dump\n")
        malicious=subprocess.run(["bash",str(self.root/"restore.sh"),str(self.backup),"arran_restore_malicious"],env=self.env,capture_output=True,text=True,timeout=30)
        self.assertNotEqual(malicious.returncode,0)
        self.assertIn("0",self.psql("postgres","postgres","SELECT count(*) FROM pg_roles WHERE rolname='restore_compromised'"))
        self.runtime_denied("arran_restore_malicious")

        failed=subprocess.run(["bash",str(self.root/"restore.sh"),str(self.backup),"arran_restore_failed"],env=dict(self.env,FAIL_RESTORE="1"),capture_output=True,text=True,timeout=30)
        self.assertNotEqual(failed.returncode,0);self.runtime_denied("arran_restore_failed")

if __name__ == "__main__":
    unittest.main()
