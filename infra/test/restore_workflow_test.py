"""Script-level restore isolation tests; all Docker calls are local doubles."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

OPERATIONS = Path(__file__).resolve().parents[1] / "operations"
DOCKER = r'''#!/usr/bin/env python3
import json, os, pathlib, sys
args=sys.argv[1:]
assert args[0]=='compose',args
args=args[args.index('-f')+2:]
assert args[:3]==['exec','-T','db'],args
cmd=args[3:]
root=pathlib.Path(os.environ['TEST_ROOT']); log=root/'calls.jsonl'
with log.open('a') as f: f.write(json.dumps(cmd)+'\n')
stage=''
if cmd[0]=='psql' and '-c' in cmd:
 query=cmd[cmd.index('-c')+1]
 if query.startswith('CREATE DATABASE'): stage='create'
 elif 'pg_terminate_backend' in query: stage='cleanup'
 elif 'ALTER DATABASE' in query: stage='guard'
 elif 'has_database_privilege' in query: stage='verify'
elif cmd[0]=='pg_restore': stage='restore';sys.stdin.buffer.read()
elif cmd[0]=='psql': stage='grants';sys.stdin.buffer.read()
if stage and (stage==os.environ.get('FAIL_STAGE') or (stage=='cleanup' and os.environ.get('FAIL_CLEANUP')=='1')): sys.exit(1)
'''

class RestoreWorkflowTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        for name in ("common.sh", "restore.sh", "grant-runtime.sql", "compose.yaml"):
            shutil.copy(OPERATIONS / name, self.root / name)
        (self.root / "deploy.env").write_text("API_IMAGE=x\nPOSTGRES_IMAGE=x\nCADDY_IMAGE=x\nDOMAIN=api.arran-test.net\nBACKUP_BUCKET=x\n")
        self.backup = self.root / "backup"
        self.backup.mkdir()
        data = b"synthetic archive"
        (self.backup / "database.dump").write_bytes(data)
        (self.backup / "database.sha256").write_text(hashlib.sha256(data).hexdigest()+"  database.dump\n")
        self.bin = self.root / "bin"
        self.bin.mkdir()
        for name, content in (("docker", DOCKER), ("id", "#!/bin/sh\necho 0\n")):
            path = self.bin / name
            path.write_text(content)
            path.chmod(0o755)
        replay = self.root / "account-deletion"
        replay.write_text("""#!/bin/bash
[[ $1 == replay && $2 == arran_restore_fixture && $ARRAN_DELETION_RESTORE_TOKEN =~ ^[0-9a-f]{32}$ ]] || exit 1
[[ $FAIL_STAGE != replay ]]
""")
        replay.chmod(0o755)
        self.env = dict(os.environ, TEST_ROOT=str(self.root), PATH=str(self.bin)+":"+os.environ["PATH"])

    def run_restore(self, fail_stage=""):
        return subprocess.run(["bash", str(self.root/"restore.sh"), str(self.backup), "arran_restore_fixture"],
                              env=dict(self.env, FAIL_STAGE=fail_stage), capture_output=True, text=True, timeout=15)

    def calls(self):
        path = self.root / "calls.jsonl"
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def test_isolation_is_established_before_restore(self):
        result = self.run_restore()
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = self.calls()
        self.assertGreaterEqual(len(calls), 6)
        create = calls[0][calls[0].index("-c")+1]
        guard = calls[1][calls[1].index("-c")+1]
        self.assertIn("-d", calls[0]); self.assertIn("postgres", calls[0])
        self.assertIn("ALLOW_CONNECTIONS false", create)
        self.assertIn("REVOKE ALL ON DATABASE arran_restore_fixture FROM PUBLIC", guard)
        self.assertIn("REVOKE CONNECT ON DATABASE arran_restore_fixture FROM arran_runtime", guard)
        self.assertLess(guard.index("has_database_privilege"), guard.index("ALLOW_CONNECTIONS true"))
        self.assertIn("ALTER SCHEMA public OWNER TO arran_migrator", calls[2])
        self.assertEqual(calls[3][0], "pg_restore")
        self.assertIn("--no-acl", calls[3])
        self.assertFalse(any("GRANT CONNECT ON DATABASE arran_restore_fixture TO arran_runtime" in arg for call in calls for arg in call))
        self.assertTrue(any("RESET arran.restore_token" in str(c) and "SET arran.recovery_candidate_id" in str(c) for c in calls))
        self.assertIn("OWNER postgres", create)
        self.assertIn("migrator has unsafe privileges", guard)

    def test_replay_failure_isolates_candidate_before_grants(self):
        self.assertNotEqual(self.run_restore("replay").returncode, 0)
        calls = self.calls()
        self.assertTrue(any("SET arran.restore_token" in str(c) for c in calls))
        self.assertFalse(any("SET arran.recovery_candidate_id" in str(c) for c in calls))
        self.assertTrue(any("ALLOW_CONNECTIONS false" in str(c) for c in calls[-2:]))
        self.assertFalse(any(c[0] == "psql" and "-c" not in c for c in calls))

    def test_manifest_must_cover_the_actual_dump(self):
        (self.backup / "other").write_bytes(b"other")
        (self.backup / "database.sha256").write_text(hashlib.sha256(b"other").hexdigest()+"  other\n")
        self.assertNotEqual(self.run_restore().returncode, 0)
        self.assertEqual(self.calls(), [])

    def test_guard_failure_never_runs_restore(self):
        self.assertNotEqual(self.run_restore("guard").returncode, 0)
        self.assertEqual(len(self.calls()), 4)
        self.assertTrue(all(call[0] != "pg_restore" for call in self.calls()))

    def test_cleanup_failure_is_reported(self):
        result = subprocess.run(["bash", str(self.root/"restore.sh"), str(self.backup), "arran_restore_fixture"],
                                env=dict(self.env, FAIL_STAGE="restore", FAIL_CLEANUP="1"), capture_output=True, text=True, timeout=15)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Failed to terminate candidate sessions", result.stderr)

    def test_restore_failure_never_applies_grants(self):
        self.assertNotEqual(self.run_restore("restore").returncode, 0)
        self.assertEqual(len(self.calls()), 6)
        self.assertEqual(self.calls()[3][0], "pg_restore")

if __name__ == "__main__":
    unittest.main()
