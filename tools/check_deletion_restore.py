"""Exercise real dumps and deletion replay in disposable PostgreSQL 16 containers."""
from pathlib import Path
import hashlib
import os
import shutil
import secrets
import subprocess
import tempfile
import time
from contextlib import ExitStack

ROOT = Path(__file__).resolve().parents[1]


def run(*args, **kwargs):
    return subprocess.run(args, check=True, stdout=subprocess.PIPE, **kwargs).stdout


def cluster(stack):
    password = secrets.token_hex(24)
    name = run("docker", "run", "-d", "--rm", "-p", "127.0.0.1::5432",
               "-e", "POSTGRES_PASSWORD", "postgres:16",
               env={**os.environ, "POSTGRES_PASSWORD": password}).decode().strip()
    stack.callback(run, "docker", "stop", "-t", "2", name)
    port = run("docker", "port", name, "5432/tcp").decode().strip()
    for _ in range(60):
        if not subprocess.run(["docker", "exec", name, "pg_isready", "-h", "127.0.0.1", "-U", "postgres"],
                              stdout=subprocess.DEVNULL).returncode:
            return name, f"postgres://postgres:{password}@{port}/"
        time.sleep(0.5)
    raise RuntimeError("disposable PostgreSQL unavailable")


def sql(host, db, query, *args):
    return run("docker", "exec", "-i", host, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
               "-U", "postgres", "-d", db, *args, input=query.encode()).decode().strip()


def check(ok, message):
    if not ok:
        raise RuntimeError(message)


def main():
    with ExitStack() as stack:
        tmp = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        for cmd in ("api", "account-deletion"):
            run("go", "build", "-o", tmp / cmd, "./cmd/" + cmd, cwd=ROOT / "server",
                env={**os.environ, "GOFLAGS": "", "GOENV": "off"})
        db, url = cluster(stack)
        journal, jurl = cluster(stack)
        source, target = "arran_test", "arran_restore_test"
        sql(db, "postgres", "CREATE ROLE arran_runtime LOGIN; CREATE DATABASE arran_test;")
        job_password, migrator_password = secrets.token_hex(24), secrets.token_hex(24)
        sql(db, "postgres", f"CREATE ROLE arran_migrator LOGIN PASSWORD '{migrator_password}'; GRANT CONNECT ON DATABASE arran_test TO arran_migrator")
        sql(db, source, "ALTER SCHEMA public OWNER TO arran_migrator")
        migrator_url = "postgres://arran_migrator:"+migrator_password+"@"+url.split("@")[1]
        run(tmp / "api", "migrate", env={**os.environ, "DATABASE_URL": migrator_url+source+"?sslmode=disable",
                                        "USE_MOCK_LLM": "true", "OPENAI_API_KEY": ""})
        ledger = sql(db, source, "SELECT ledger_id FROM account_deletion_binding")
        sql(journal, "postgres", (ROOT / "infra/operations/deletion-journal.sql").read_text(),
            "-v", "ledger_id="+ledger)
        sql(journal, "postgres", f"""CREATE ROLE deletion_job LOGIN PASSWORD '{job_password}';
            GRANT SELECT ON deletion_journal_head, deletion_journal_entries TO deletion_job;
            GRANT INSERT ON deletion_journal_entries TO deletion_job;""")
        job_url = "postgres://deletion_job:"+job_password+"@"+jurl.split("@")[1]
        env = {"ARRAN_DELETION_JOURNAL_URL": job_url+"postgres?sslmode=disable",
               "ARRAN_DELETION_LEDGER_ID": ledger}

        def job(name, success=True, **updates):
            result = subprocess.run([tmp / "account-deletion", "batch" if name == source else "replay", name],
                                    env={**env, "ARRAN_DELETION_DATABASE_URL": migrator_url+name+"?sslmode=disable", **updates},
                                    capture_output=True)
            check(result.returncode == (0 if success else 1), "unexpected deletion outcome for "+name)

        sql(db, source, """
            INSERT INTO users(id,username,password_hash) VALUES (1,'first','x'),(2,'second','y'),(3,'third','z');
            INSERT INTO auth_sessions SELECT username,id,password_hash,now()+interval '1 day' FROM users;
            INSERT INTO transactions(user_id,transaction_date,description,normalized_merchant,amount,transaction_type,
              category,source,source_account_name,fingerprint,imported_at,raw_data_json)
              SELECT id,'2026-01-01','sample','sample',100,'expense','test','file','account','same','now','{}' FROM users;
            INSERT INTO consultations(id,user_id,created_at,user_message,inferred_category,ai_recommendation,
              ai_reasoning_summary,current_situation,alternative,final_question,budget_snapshot_json,status,response_source)
              SELECT id,id,'time','message','category','answer','reason','situation','','','{}','done','source' FROM users;
            INSERT INTO consultation_messages(consultation_id,user_id,role,content,created_at)
              SELECT id,id,'user','message','now' FROM users;
        """)
        dump = run("docker", "exec", db, "pg_dump", "-Fc", "-U", "postgres", source)
        sql(db, source, """
            INSERT INTO withdrawal_requests(user_id,requested_at,deletion_requested) VALUES
            (1,now()-interval '2 days',true),(2,now()-interval '2 days',false),(3,now(),true);
        """)
        job(source, False)  # runtime still has CONNECT
        sql(db, "postgres", "REVOKE CONNECT ON DATABASE arran_test FROM PUBLIC")
        job(source, False, ARRAN_DELETION_LEDGER_ID="0"*32)
        sql(db, source, "CREATE TABLE unreviewed(user_id bigint)")
        job(source, False)
        sql(db, source, "DROP TABLE unreviewed")
        check(sql(journal, "postgres", "SELECT position FROM deletion_journal_head") == "0", "unexpected entry")
        # Simulate a failure after the journal commits, before the target commits.
        sql(db, source, """CREATE FUNCTION interrupt_commit() RETURNS trigger LANGUAGE plpgsql AS $$
            BEGIN RAISE EXCEPTION 'simulated commit failure'; END $$;
            CREATE CONSTRAINT TRIGGER interrupt_commit AFTER UPDATE ON account_deletion_binding
            DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION interrupt_commit();""")
        job(source, False)
        check(sql(db, source, "SELECT count(*) FROM users") == "3", "partial primary commit")
        check(sql(journal, "postgres", "SELECT position FROM deletion_journal_head") == "1", "missing intent")
        sql(db, source, "DROP TRIGGER interrupt_commit ON account_deletion_binding; DROP FUNCTION interrupt_commit()")
        job(source)
        job(source)

        def verify(name):
            for table, key in (("users","id"), ("auth_sessions","user_id"), ("transactions","user_id"),
                               ("consultations","user_id"), ("consultation_messages","user_id")):
                check(sql(db, name, f"SELECT array_agg({key} ORDER BY {key}) FROM {table}") == "{2,3}", table)
            check(sql(db, name, "SELECT applied_count FROM account_deletion_binding") == "1", "watermark")

        verify(source)
        sql(db, "postgres", "CREATE DATABASE arran_restore_test; REVOKE CONNECT ON DATABASE arran_restore_test FROM PUBLIC; GRANT CONNECT ON DATABASE arran_restore_test TO arran_migrator;")
        sql(db, target, "ALTER SCHEMA public OWNER TO arran_migrator")
        run("docker", "exec", "-i", db, "pg_restore", "--no-owner", "--no-acl", "--exit-on-error",
            "--single-transaction", "-U", "arran_migrator", "-d", target, input=dump)
        check(sql(db, target, "SELECT count(*) FROM users") == "3", "pre-request backup not restored")
        token = secrets.token_hex(16)
        sql(db, "postgres", f"ALTER DATABASE arran_restore_test SET arran.restore_token='{token}'")
        env["ARRAN_DELETION_RESTORE_TOKEN"] = token
        job(target, False)  # no trusted head
        env["ARRAN_DELETION_EXPECTED_HEAD"] = sql(journal, "postgres", "SELECT digest FROM deletion_journal_head")
        job(target, False, ARRAN_DELETION_RESTORE_TOKEN="0"*32)
        job(target, False, ARRAN_DELETION_EXPECTED_HEAD="0"*64)
        job(target)
        job(target)
        verify(target)
        sql(db, target, "INSERT INTO users(id,username,password_hash) VALUES (1,'first','new')")
        job(target)
        check(sql(db, target, "SELECT password_hash FROM users WHERE id=1") == "new", "reused name erased")
        # Test the operations script and restricted DB roles. Only replace the
        # host-specific Compose transport with docker exec on our own container.
        for filename in ("restore.sh", "grant-runtime.sql"):
            shutil.copy(ROOT / "infra/operations" / filename, tmp)
        (tmp / "common.sh").write_text("""cd "$(dirname "${BASH_SOURCE[0]}")"
dc() {
  [[ $1 == exec && $2 == -T && $3 == db ]] || return 1
  shift 3
  docker exec -i "$TEST_CONTAINER" "$@"
}
""")
        (tmp / "database.dump").write_bytes(dump)
        (tmp / "database.sha256").write_text(hashlib.sha256(dump).hexdigest()+"  database.dump\n")

        def restore(candidate, expected):
            result = subprocess.run(["bash", tmp / "restore.sh", tmp, candidate],
                env={**os.environ, **env, "TEST_CONTAINER": db,
                     "ARRAN_DELETION_DATABASE_URL": migrator_url+candidate+"?sslmode=disable"},
                stdout=subprocess.DEVNULL)
            check((result.returncode == 0) == expected, "unexpected restore script outcome")
            check(sql(db, "postgres", f"SELECT has_database_privilege('arran_runtime','{candidate}','CONNECT')") == "f",
                  "runtime access granted")
        restore("arran_restore_script", True)
        verify("arran_restore_script")
        sql(journal, "postgres", "DELETE FROM deletion_journal_entries")
        restore("arran_restore_corrupt", False)
        check(sql(db, "postgres", "SELECT datallowconn FROM pg_database WHERE datname='arran_restore_corrupt'") == "f",
              "failure cleanup did not block connections")
        job(target, False)
        check(sql(db, target, "SELECT has_database_privilege('arran_runtime',current_database(),'CONNECT')") == "f",
              "candidate exposed")
        print("PASS: physical deletion, interrupted commit, pre-request dump replay, isolation and corruption")


if __name__ == "__main__":
    main()
