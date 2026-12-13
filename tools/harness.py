#!/usr/bin/env python3
"""Arran's explicit, non-formatting check entry point (Python stdlib only)."""

import argparse
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

from mobile_architecture import check_mobile_architecture
from server_architecture import check_server_architecture

ROOT = Path(__file__).resolve().parent.parent
SCOPES = ("docs", "mobile", "server", "infra", "postgres", "postgres-roles", "all", "mobile-architecture", "deletion-restore", "recovery-roles", "deletion-dynamo")


def commands(scope):
    if scope == "deletion-dynamo":
        return [(".", [sys.executable, "tools/check_deletion_dynamo.py"])]
    if scope == "deletion-restore":
        return [(".", [sys.executable, "tools/check_deletion_restore.py"])]
    if scope == "mobile":
        return [("mobile", command) for command in (
            ["fvm", "dart", "format", "--output=none", "--set-exit-if-changed", "lib", "test"],
            ["fvm", "flutter", "analyze"],
            ["fvm", "flutter", "test"],
        )]
    if scope == "server":
        return [(directory, ["go", operation, "-tags=evidence_test", "./..."])
                for directory in ("server", "server/agent")
                for operation in ("vet", "test")] + [("server", ["go", "build", "./..."])]
    if scope == "infra":
        return [("infra", ["npm", "run", operation])
                for operation in ("build", "lint", "test")] + [
                    (".", ["python3", "-m", "unittest", "infra/test/release_workflow_test.py", "infra/test/restore_workflow_test.py", "infra/test/deletion_maintenance_test.py"])]
    if scope == "postgres":
        return [("server", ["go", "test", "-tags=evidence_test", "-count=1", "-v", "-run",
                            "^(TestEraseAccountRows|TestAIConsentGeneration|TestAIConsentPostgres|TestAIConsentIsolation|TestPostgresOwnershipAndSessions|TestWithdrawalCSVGate|TestWithdrawalLegacyAdmission|TestWithdrawalNotificationFence|TestWithdrawalNotificationRace|TestWithdrawalNotificationNotSent|TestWithdrawalNotificationMigration|TestSyncConsultationReservation|TestSyncConsultationReservationConcurrent|TestSyncConsultationContinuationFence|TestSyncConsultationConflictRollback|TestUsageOperationReceipt|TestUsageOperationNoUsage|TestUsageOperationSendAdmissionRace|TestUsageSendAdapter|TestTrackedConsentUsage|TestTrackedConsentAdmissionSuppressedInsert|TestWithdrawalChatCleanup|TestWithdrawalFailedChatReservedBlocks|TestEvidenceOwnerMigration|TestWithdrawalEvidenceV2Persistence|TestWithdrawalV2AttemptPersistence|TestWithdrawalV2CancellationFencesAttempt|TestWithdrawalV2CancellationConcurrentBind|TestWithdrawalV2CancellationContradictionsFailClosed|TestWithdrawalV2CancellationSuppressedInsert|TestAdmissionV3HeadAdvancedAfterBind|TestAdmissionConfirmationCandidateCrossesJSTMidnight|TestWithdrawalMaterializationCandidateAndBatch|TestAdmissionConfirmationCandidate|TestAdmissionV3JournalResume|TestRestoreCandidateReapply|TestIsolatedRecovery|TestConsentWithdrawalCandidate|TestConsentWithdrawalBridgeCandidate|TestConsentWithdrawalBridgeRestoreCandidate|TestConsentExternalIntentCandidate|TestAdmissionV3JournalBridgeFake|TestEvidenceWriterCandidateIdentityRetryAndLease|TestEvidenceWriterCandidateWithdrawalRetry|TestEvidenceWriterCandidateSharedConsentLease|TestEvidenceWriterCandidateSendDrainAndOtherOwner|TestEvidenceWriterCandidateGuardRaceUnresolved|TestWithdrawalAdmissionCandidateRejectsClockReversal|TestWithdrawalAdmissionCandidate|TestWithdrawalAdmissionOperationRace|TestWithdrawalNamespaceMigrationWaitsForOldWriter|TestWithdrawalV2AdmissionPreparation|TestWithdrawalV2PreparedGate|TestWithdrawalV2PreparationSendRace|TestWithdrawalV2PreparationOwnerLockRace|TestWithdrawalV2ReminderOwnersDoNotStarve|TestWithdrawalV2PreparedPreviewCleanup|TestWithdrawalV2AdmissionRejectsLegacyAndBusy|TestWithdrawalV2AdmissionCommitFailureRollsBack|TestWithdrawalV2AdmissionModifiedTimeRollsBack|TestWithdrawalV2PreparationSourceMigration|TestWithdrawalV2JournalResume|TestWithdrawalV2CompletionParentMismatch|TestWithdrawalV2JournalBridgeFake|TestEvidenceIntentPreparation|TestEvidenceWitnessReadback|TestEvidenceJournalResumeAfterLostExternalResponse|TestEvidenceSendAdmissionRace|TestEvidenceUnfinishedSendBlocksBatch|TestEvidenceJournalBridgeEndToEndFake)$",
                            "./internal/infrastructure/persistence/postgres"]),
                ("server", ["go", "test", "-tags=evidence_test", "-count=1", "-v", "-run",
                            "^TestWithdrawalIntakeDisabledInAppComposition$",
                            "./internal/app"])]
    if scope == "recovery-roles":
        return [(".", [sys.executable, "tools/check_recovery_roles.py"])]
    if scope == "postgres-roles":
        return [("server", ["go", "test", "-tags=evidence_test", "-count=1", "-v", "-run",
                            "^TestRuntimeRoleChecksMigrationsWithoutDDL$",
                            "./internal/infrastructure/persistence/postgres"]),
                ("server", ["go", "test", "-tags=evidence_test", "-count=1", "-v", "-run",
                            "^TestOpenAIAccountingInRuntimeApp$", "./internal/app"])]
    return []


def check_docs(root):
    paths = [root / "AGENTS.md"]
    for directory in (root / "docs/harness", root / "tools"):
        paths.extend(sorted(directory.rglob("*.md")))
    errors = []
    for path in paths:
        if not path.is_file():
            errors.append(f"missing: {path.relative_to(root)}")
            continue
        for target in re.findall(r"\[[^\]]*\]\(([^)]+)\)", path.read_text()):
            if target.startswith(("https://", "http://", "#", "mailto:")):
                continue
            target = target.split("#", 1)[0]
            if target and not (path.parent / target).exists():
                errors.append(f"{path.relative_to(root)}: missing link {target}")
    for error in errors:
        print(error)
    return "FAIL" if errors else "PASS"


def run_command(directory, command, env):
    if not directory.is_dir() or shutil.which(command[0]) is None:
        return "BLOCKED"
    try:
        result = subprocess.run(command, cwd=directory, env=env, check=False)
    except OSError as error:
        print(f"cannot start {command[0]}: {error.strerror}")
        return "BLOCKED"
    return "PASS" if result.returncode == 0 else "FAIL"


def check_go_format(root):
    if shutil.which("gofmt") is None:
        return "BLOCKED"
    # Explicit source roots exclude runtime data, configuration and build artifacts.
    roots = [root / "server" / name for name in ("cmd", "internal", "migrations", "agent")]
    files = sorted(path for source in roots for path in source.rglob("*.go")
                   if not path.is_symlink() and ".git" not in path.parts)
    if not files:
        return "BLOCKED"
    result = subprocess.run(["gofmt", "-l", *map(str, files)], capture_output=True, text=True)
    if result.stdout:
        print(result.stdout, end="")
    if result.stderr:
        print(result.stderr, end="", file=sys.stderr)
    return "PASS" if result.returncode == 0 and not result.stdout.strip() else "FAIL"


def exit_code(results):
    if "FAIL" in results:
        return 1
    return 2 if "BLOCKED" in results else 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("check",))
    parser.add_argument("scope", choices=SCOPES)
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args(argv)
    scopes = SCOPES[:4] if args.scope == "all" else (args.scope,)
    results = []

    def record(label, status):
        results.append(status)
        print(f"[{status}] {label}", flush=True)

    for scope in scopes:
        if scope in ("mobile", "mobile-architecture"):
            if args.dry_run:
                print("[PLAN] mobile architecture: shared HTTP construction (A-M07)")
            else:
                record("mobile architecture", check_mobile_architecture(ROOT))
            if scope == "mobile-architecture":
                continue
        if scope == "docs":
            if args.dry_run:
                print("[PLAN] docs: local Markdown link existence")
            else:
                record("docs", check_docs(ROOT))
            continue
        if scope == "server":
            if args.dry_run:
                print("[PLAN] server architecture: Go package and Agent boundaries (A-S01-A-S05)")
                print("[PLAN] server: gofmt -l (server and Agent source files)")
            else:
                record("server architecture", check_server_architecture(ROOT))
                record("server format", check_go_format(ROOT))
            print("[NOT RUN] PostgreSQL integration; use postgres scope", flush=True)
        env = os.environ.copy()
        # Ignore both inherited and go env -w persisted build tags.
        if scope in ("server", "postgres", "postgres-roles", "deletion-dynamo"):
            env["GOENV"] = "off"
            env["GOFLAGS"] = ""
        required_url = {"postgres": "ARRAN_TEST_DATABASE_URL",
                        "postgres-roles": "ARRAN_ROLE_TEST_DATABASE_URL"}.get(scope)
        for key in ("ARRAN_TEST_DATABASE_URL", "ARRAN_ROLE_TEST_DATABASE_URL", "ARRAN_RECOVERY_ROLE_TEST_DATABASE_URL", "ARRAN_RECOVERY_ROLE_TEST_JOURNAL_URL", "ARRAN_RECOVERY_ROLE_TEST_CONTAINER",
                    "ARRAN_DELETION_TEST_ENDPOINT", "ARRAN_DELETION_TEST_PG", "ARRAN_DELETION_TEST_ID",
                    "ARRAN_DELETION_TEST_OWNER", "ARRAN_DELETION_TEST_TOKEN"):
            if key != required_url:
                env.pop(key, None)
        if required_url and not args.dry_run and not env.get(required_url):
            record(f"{scope}: {required_url} is required", "BLOCKED")
            continue
        for cwd, command in commands(scope):
            label = f"{cwd}: {' '.join(command)}"
            if args.dry_run:
                print(f"[PLAN] {label}")
            else:
                print(f"[RUN] {label}", flush=True)
                record(label, run_command(ROOT / cwd, command, env))
    return exit_code(results)


if __name__ == "__main__":
    sys.exit(main())
