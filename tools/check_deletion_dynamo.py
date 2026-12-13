"""Run real PostgreSQL and DynamoDB Local without using cloud credentials."""
from contextlib import ExitStack
import os
import hashlib
import sys
from unittest.mock import patch
import secrets
import socket
import subprocess
import tempfile
import time
from pathlib import Path
from check_deletion_restore import ROOT, check, cluster, run, sql

sys.path.insert(0, str(ROOT))
from infra.operations import deletion_admission as admission

IMAGE = "amazon/dynamodb-local@sha256:6ada631ec7aa5fc83446855eb17233e3dad184fec47477e8140c6c569cfe0c86"


def main():
    with ExitStack() as stack:
        binary = Path(stack.enter_context(tempfile.TemporaryDirectory())) / "api"
        run("go", "build", "-o", binary, "./cmd/api", cwd=ROOT / "server")
        dynamo = run("docker", "run", "-d", "--rm", "-p", "127.0.0.1::8000", IMAGE,
                     "-jar", "DynamoDBLocal.jar", "-inMemory", "-sharedDb").decode().strip()
        stack.callback(run, "docker", "stop", "-t", "2", dynamo)
        address = run("docker", "port", dynamo, "8000/tcp").decode().strip()
        host, url = cluster(stack)
        token = secrets.token_hex(16)
        sql(host, "postgres", f"""
          CREATE ROLE arran_runtime LOGIN;
          CREATE DATABASE arran_batch;
          CREATE DATABASE arran_restore_dynamo;
          REVOKE CONNECT ON DATABASE arran_batch, arran_restore_dynamo FROM PUBLIC;
          ALTER DATABASE arran_restore_dynamo SET arran.restore_token='{token}';
        """)
        # pg_isready inside the container can precede Docker Desktop's port forwarding.
        # Retry only an initial connection failure against this disposable cluster.
        for attempt in range(10):
            migrated = subprocess.run([binary, "migrate"], capture_output=True,
                                      env={**os.environ, "DATABASE_URL": url+"arran_batch?sslmode=disable",
                                           "USE_MOCK_LLM": "true", "OPENAI_API_KEY": ""})
            if migrated.returncode == 0:
                break
            if b"unable to connect to PostgreSQL" not in migrated.stderr or attempt == 9:
                raise RuntimeError("disposable cluster migration failed")
            time.sleep(1)
        sql(host, "arran_batch", """
          INSERT INTO users(id,username,password_hash) VALUES (1,'sample1','x'),(2,'sample2','y');
          INSERT INTO auth_sessions SELECT username,id,password_hash,now()+interval '1 day' FROM users;
          INSERT INTO transactions(user_id,transaction_date,description,normalized_merchant,amount,transaction_type,
          category,source,source_account_name,fingerprint,imported_at,raw_data_json)
          SELECT id,'2026-01-01','sample','sample',100,'expense','test','file','account','same','now','{}' FROM users;
        """)
        dump = run("docker", "exec", host, "pg_dump", "-Fc", "-U", "postgres", "arran_batch")
        run("docker", "exec", "-i", host, "pg_restore", "--no-owner", "--no-acl", "--exit-on-error",
            "--single-transaction", "-U", "postgres", "-d", "arran_restore_dynamo", input=dump)
        sql(host, "arran_batch", """INSERT INTO withdrawal_requests(user_id,requested_at,deletion_requested)
             VALUES (1,now()-interval '2 days',true),(2,now()-interval '2 days',false)""")
        # The first commit fails only after the independent journal is durable.
        sql(host, "arran_batch", """CREATE SEQUENCE fault_counter;
             CREATE FUNCTION abort_once() RETURNS trigger LANGUAGE plpgsql AS $$
             BEGIN IF nextval('fault_counter')=1 THEN RAISE EXCEPTION 'commit failure'; END IF;
             RETURN NEW; END $$;
             CREATE CONSTRAINT TRIGGER interrupt AFTER UPDATE ON account_deletion_binding
             DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION abort_once()""")
        for _ in range(60):
            try:
                with socket.create_connection(("127.0.0.1", int(address.split(":")[1])), timeout=1) as sock:
                    sock.sendall(b"GET / HTTP/1.0\r\n\r\n")
                    if sock.recv(16).startswith(b"HTTP/"):
                        break
            except OSError:
                pass
            time.sleep(0.5)
        else:
            raise RuntimeError("DynamoDB Local did not start")
        ledger = sql(host, "arran_batch", "SELECT ledger_id FROM account_deletion_binding")
        # Run the production host query only against the disposable cluster.
        real_run = subprocess.run

        def local_query(args, **kwargs):
            check(args[:4] == ["docker", "exec", "-i", "arran-production-db-1"], "unexpected command")
            return real_run([*args[:3], host, *args[4:-3], "postgres", "-d", "arran_batch"], **kwargs)

        with patch.object(admission.subprocess, "run", side_effect=local_query):
            rows = admission.pending(ledger)
            check(len(rows) == 1 and rows == admission.pending(ledger, "1") and
                  not admission.pending(ledger, "2"), "admission owner mismatch")
            request = " ".join(rows[0][1:])
        sql(host, "arran_batch", "UPDATE users SET is_active=false WHERE id=1")
        with patch.object(admission.subprocess, "run", side_effect=local_query):
            for user in (None, "1"):
                try:
                    admission.pending(ledger, user)
                except ValueError:
                    pass
                else:
                    raise RuntimeError("inactive owner skipped in preflight")
        sql(host, "arran_batch", "UPDATE users SET is_active=true WHERE id=1")
        env = {**os.environ, "ARRAN_DELETION_TEST_SEALED": hashlib.sha256((request+"\n").encode()).hexdigest(),
               "ARRAN_DELETION_TEST_ENDPOINT": "http://"+address,
               "ARRAN_DELETION_TEST_PG": url, "ARRAN_DELETION_TEST_TOKEN": token,
               "ARRAN_DELETION_TEST_ID": sql(host, "arran_batch", "SELECT ledger_id FROM account_deletion_binding"),
               "ARRAN_DELETION_TEST_OWNER": sql(host, "arran_batch", "SELECT evidence_owner_id FROM users WHERE id=1")}
        subprocess.run(["go", "test", "-v", "-count=1", "-run", "^(TestDynamoLocalDeletionJournal|TestDeletionReplayLocal)$",
                        "./internal/deletionledger", "./internal/app"], cwd=ROOT / "server", env=env, check=True)
        for db in ("arran_batch", "arran_restore_dynamo"):
            for table, col in (("users", "id"), ("transactions", "user_id"), ("auth_sessions", "user_id")):
                check(sql(host, db, f"SELECT array_agg({col}) FROM {table}") == "{2}", "owner isolation "+table)
            check(sql(host, db, "SELECT applied_count FROM account_deletion_binding") == "1", "prefix")
            check(sql(host, db, "SELECT has_database_privilege('arran_runtime',current_database(),'CONNECT')") == "f",
                  "unexpected public access")
        print("PASS: DynamoDB journal, physical deletion and pre-request dump replay")


if __name__ == "__main__":
    main()
