"""Checks for false success, side effects and module coverage in the runner."""

import contextlib
import io
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import harness


class HarnessTests(unittest.TestCase):
    def setUp(self):
        output = contextlib.redirect_stdout(io.StringIO())
        output.__enter__()
        self.addCleanup(output.__exit__, None, None, None)

    def test_exit_status_preserves_failure_and_blocked(self):
        self.assertEqual(harness.exit_code(["PASS"]), 0)
        self.assertEqual(harness.exit_code(["PASS", "BLOCKED"]), 2)
        self.assertEqual(harness.exit_code(["FAIL", "BLOCKED"]), 1)

    def test_broken_document_link_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "AGENTS.md").write_text("[bad](missing.md)")
            self.assertEqual(harness.check_docs(root), "FAIL")

    def test_missing_executable_is_blocked(self):
        with patch("harness.shutil.which", return_value=None):
            self.assertEqual(harness.run_command(Path.cwd(), ["missing"], {}), "BLOCKED")

    def test_nonzero_command_fails(self):
        with patch("harness.shutil.which", return_value="tool"), \
                patch("harness.subprocess.run", return_value=SimpleNamespace(returncode=1)):
            self.assertEqual(harness.run_command(Path.cwd(), ["tool"], {}), "FAIL")

    def test_gofmt_output_fails_without_writing(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "server/internal").mkdir(parents=True)
            source = root / "server/internal/example.go"
            source.write_text("package example\n")
            result = SimpleNamespace(returncode=0, stdout=str(source), stderr="")
            with patch("harness.shutil.which", return_value="gofmt"), \
                    patch("harness.subprocess.run", return_value=result) as run:
                self.assertEqual(harness.check_go_format(root), "FAIL")
                self.assertEqual(run.call_args.args[0][:2], ["gofmt", "-l"])
                self.assertEqual(source.read_text(), "package example\n")

    def test_server_includes_agent_and_clears_database(self):
        with patch("harness.run_command", return_value="PASS") as run, \
                patch("harness.check_server_architecture", return_value="PASS") as architecture, \
                patch("harness.check_go_format", return_value="PASS"), \
                patch.dict("os.environ", {"ARRAN_TEST_DATABASE_URL": "test-only", "GOFLAGS": "-tags=evidence_test"}):
            self.assertEqual(harness.main(["check", "server"]), 0)
            architecture.assert_called_once()
            self.assertEqual(run.call_count, 5)
            self.assertTrue(any(call.args[0].name == "agent" for call in run.call_args_list))
            self.assertTrue(all("ARRAN_TEST_DATABASE_URL" not in call.args[2]
                                for call in run.call_args_list))
            self.assertTrue(all(call.args[2].get("GOFLAGS") == "" and call.args[2].get("GOENV") == "off" for call in run.call_args_list))

    def test_postgres_go_environment_is_isolated(self):
        for scope, key in (("postgres", "ARRAN_TEST_DATABASE_URL"), ("postgres-roles", "ARRAN_ROLE_TEST_DATABASE_URL")):
            with self.subTest(scope=scope), patch.dict("os.environ", {key: "test-only", "GOENV": "/tmp/unsafe-go-env", "GOFLAGS": "-tags=evidence_test"}), patch("harness.run_command", return_value="PASS") as run:
                self.assertEqual(harness.main(["check", scope]), 0)
                self.assertTrue(all(call.args[2].get("GOENV") == "off" and call.args[2].get("GOFLAGS") == "" for call in run.call_args_list))

    def test_evidence_test_tag_is_mandatory_and_build_is_untagged(self):
        for scope in ("postgres", "postgres-roles"):
            for _, command in harness.commands(scope):
                self.assertIn("-tags=evidence_test", command)
        server = harness.commands("server")
        self.assertTrue(all("-tags=evidence_test" in command for _, command in server if "test" in command or "vet" in command))
        self.assertEqual(server[-1], ("server", ["go", "build", "./..."]))

    def test_dry_run_never_executes(self):
        with patch("harness.subprocess.run") as run, patch("harness.check_docs") as docs, \
                patch("harness.check_server_architecture") as architecture:
            self.assertEqual(harness.main(["check", "all", "--dry-run"]), 0)
            run.assert_not_called()
            docs.assert_not_called()
            architecture.assert_not_called()

    def test_server_architecture_failure_propagates(self):
        for scope in ("server", "all"):
            with self.subTest(scope=scope), \
                    patch("harness.check_server_architecture", return_value="FAIL"), \
                    patch("harness.check_mobile_architecture", return_value="PASS"), \
                    patch("harness.check_docs", return_value="PASS"), \
                    patch("harness.check_go_format", return_value="PASS"), \
                    patch("harness.run_command", return_value="PASS"):
                self.assertEqual(harness.main(["check", scope]), 1)

    def test_postgres_missing_configuration_is_not_success(self):
        with patch.dict("os.environ", {}, clear=True), patch("harness.run_command") as run:
            self.assertEqual(harness.main(["check", "postgres"]), 2)
            run.assert_not_called()

    def test_postgres_includes_app_composition_and_fails_on_either(self):
        with patch.dict("os.environ", {"ARRAN_TEST_DATABASE_URL": "test-only"}), \
                patch("harness.run_command", side_effect=["PASS", "FAIL"]) as run:
            self.assertEqual(harness.main(["check", "postgres"]), 1)
            self.assertEqual(run.call_count, 2)
            self.assertIn("^TestWithdrawalIntakeDisabledInAppComposition$", run.call_args_list[1].args[1])


if __name__ == "__main__":
    unittest.main()
