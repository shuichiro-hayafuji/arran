"""Check the recovery command's DB boundary on fresh, isolated PostgreSQL hosts."""
from contextlib import ExitStack
import os
import subprocess

from check_deletion_restore import ROOT, cluster, sql


def main():
    with ExitStack() as stack:
        host, target = cluster(stack)
        journal, ledger = cluster(stack)
        sql(journal, "postgres", (ROOT / "infra/operations/deletion-journal.sql").read_text(),
            "-v", "ledger_id=" + "a" * 32)
        sql(journal, "postgres", """
            BEGIN;
            SELECT pg_advisory_xact_lock(1634890337,140);
            INSERT INTO deletion_journal_entries SELECT 1,repeat('f',32),
              encode(sha256(convert_to(digest||':1:'||repeat('f',32),'UTF8')),'hex')
              FROM deletion_journal_head;
            COMMIT;
        """)
        subprocess.run(["go", "test", "-tags=evidence_test", "-count=1", "-v", "-run",
                        "^TestRecoveryMigrator$", "./internal/infrastructure/persistence/postgres"],
                       cwd=ROOT / "server", check=True,
                       env={**os.environ, "GOFLAGS": "", "GOENV": "off",
                            "ARRAN_RECOVERY_ROLE_TEST_CONTAINER": host,
                            "ARRAN_RECOVERY_ROLE_TEST_DATABASE_URL": target + "postgres?sslmode=disable",
                            "ARRAN_RECOVERY_ROLE_TEST_JOURNAL_URL": ledger + "postgres?sslmode=disable"})


if __name__ == "__main__":
    main()
