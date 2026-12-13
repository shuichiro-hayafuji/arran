"""Run the host job with no Docker daemon, AWS identity, or real database."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from infra.operations import deletion_job as job


OPS = Path(__file__).resolve().parents[1] / 'operations'
DOUBLE = r"""#!/bin/bash
set -eu
name=${0##*/}
echo "$name $*" >> calls
case $name in
  id) echo 0 ;;
  python3)
    if [[ $3 = batch || $3 = recover ]]; then
      [[ $FAIL != job && -e state/deletion-blocked ]] || exit 1
    fi
    [[ $FAIL != credentials ]] || exit 1
    echo 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee 0' ;;
  systemctl)
    if [[ $1 = is-active ]]; then [[ $FAIL != timer ]]
    elif [[ $3 = --property=Result ]]; then echo success
    else echo inactive; fi ;;
  docker)
    case "$*" in
      *"SET checked_at="*) echo 1 ;;
      *"applied_count"*) echo 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee 0' ;;
      *"system_identifier"*) [[ $FAIL = different ]] && echo '2:3:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee' || echo '1:3:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee' ;;
      *"SELECT has_database_privilege"*) echo t ;;
      *"SELECT NOT EXISTS (SELECT FROM ai_consent_inflight"*)
        if [[ $FAIL = known || ( $FAIL = inflight && -e state/deletion-blocked ) ]]; then echo f; else echo t; fi ;;
      *"SELECT NOT "*) echo t ;;
      *"ps -q db"|ps*|network*) echo dddddddddddddd ;;
      *"-q api") echo aaaaaaaaaaaaaa ;;
      *"-q caddy") echo cccccccccccccc ;;
      *"Health.Status"*) echo healthy ;;
      *"RestartPolicy.Name"*) [[ $FAIL = restart ]] && echo unless-stopped || echo no ;;
      *"Running"*) [[ $FAIL = running ]] && echo 'running true 123' || echo 'exited false 0' ;;
      *"ExitCode"*)
        if [[ $FAIL = killed ]]; then echo 'exited 137 false'
        elif [[ $FAIL = oom || -e killed ]]; then echo 'exited 137 true'
        else echo 'exited 0 false'; fi ;;
      *"IPAddress"*) echo 172.18.0.2 ;;
      *inspect*) echo immutable ;;
    esac ;;
  curl) [[ $FAIL != https ]] ;;
  flock|sync) exit 0 ;;
  *) exit 1 ;;
esac
"""


class MaintenanceTest(unittest.TestCase):
    def setUp(self):
        fixture = tempfile.TemporaryDirectory()
        self.addCleanup(fixture.cleanup)
        self.root = Path(fixture.name)
        for name in ('deletion-maintenance.sh', 'release-state.sh', 'common.sh'):
            shutil.copy(OPS / name, self.root)
        (self.root / 'state').mkdir()
        (self.root / 'state/applied-release').write_text('API_IMAGE=release\n')
        (self.root / 'deploy.env').write_text(
            'API_IMAGE=release\nPOSTGRES_IMAGE=pg\nCADDY_IMAGE=caddy\n'
            'DOMAIN=api.arran-test.net\nBACKUP_BUCKET=test\n')
        for name in ('docker', 'id', 'sync', 'curl', 'flock', 'systemctl', 'python3'):
            tool = self.root / name
            tool.write_text(DOUBLE)
            tool.chmod(0o755)

    def invoke(self, operation='batch', error=''):
        log = self.root / 'calls'
        log.write_text('')
        result = subprocess.run(['bash', './deletion-maintenance.sh', operation],
                                env=dict(os.environ, FAIL=error, PATH=f'{self.root}:' + os.environ['PATH']),
                                cwd=self.root, capture_output=True, timeout=10, text=True)
        self.assertEqual(result.returncode == 0, not error, result.stderr)
        return log.read_text()

    def test_drains_before_batch_and_reopens_after_head(self):
        log = self.invoke()
        calls = ('update --restart=no', 'stop -t 45 caddy', 'stop -t 90 api', 'REVOKE CONNECT', 'pg_stat_activity',
                 'deletion_job.py batch', 'GRANT CONNECT', 'start aaaaaaaaaaaaaa', 'start cccccccccccccc', 'curl --fail', 'update --restart=unless-stopped')
        order = [log.index(c) for c in calls]
        self.assertEqual(order, sorted(order))
        self.assertLess(log.index('ai_consent_inflight'), log.index('stop -t 45 caddy'))
        self.assertGreater(log.rindex('ai_consent_inflight'), log.index('pg_stat_activity'))
        self.assertFalse((self.root / 'state/deletion-blocked').exists())
        self.assertIn('SET checked_at=clock_timestamp()', self.invoke('probe'))
        for error in ('credentials', 'timer', 'known'):
            log = self.invoke('probe', error)
            self.assertIn("SET checked_at='epoch'", log)
            self.assertNotIn('SET checked_at=clock_timestamp()', log)

    def test_global_pending_defers_maintenance_before_downtime(self):
        log = self.invoke(error='known')
        self.assertIn("SET checked_at='epoch'", log)
        self.assertNotIn('update --restart=no', log)
        self.assertNotIn('stop -t', log)
        self.assertFalse((self.root / 'state/deletion-blocked').exists())

    def test_same_db_manual_recovery_preserves_stop_until_success(self):
        marker = self.root / 'state/deletion-blocked'
        self.invoke(error='job')
        blocked = marker.read_text()
        for reason in ('different', 'inflight', 'job', 'https'):
            log = self.invoke('recover', reason)
            self.assertEqual(marker.read_text(), blocked)
            if reason == 'different':
                self.assertNotIn('deletion_job.py recover', log)
            self.assertNotIn('update --restart=unless-stopped', log)
        log = self.invoke('recover')
        self.assertIn('deletion_job.py recover arran', log)
        self.assertNotIn('deletion_job.py batch', log)
        self.assertLess(log.index('deletion_job.py recover'), log.index('GRANT CONNECT'))
        self.assertLess(log.index('curl --fail'), log.index('update --restart=unless-stopped'))
        self.assertFalse(marker.exists())
        self.assertFalse((self.root/'state/deletion-last-success').exists())
        self.assertNotIn('deletion_job.py recover', self.invoke('recover', 'blocked'))

    def test_abnormal_exit_only_allows_isolated_manual_recovery(self):
        (self.root / 'killed').touch()
        log = self.invoke(error='oom')
        self.assertNotIn('deletion_job.py batch', log)
        self.assertNotIn('deletion_job.py recover', self.invoke('recover', 'running'))
        self.assertNotIn('deletion_job.py recover', self.invoke('recover', 'inflight'))
        log = self.invoke('recover')
        self.assertLess(log.index('State.Running'), log.index('deletion_job.py recover'))
        self.assertLess(log.index('deletion_job.py recover'), log.index('start aaaaaaaaaaaaaa'))

    def test_credentials_unavailable_before_downtime(self):
        log = self.invoke(error='credentials')
        self.assertNotIn('stop -t', log)
        self.assertNotIn('deletion_job.py batch', log)

    def test_restart_policy_must_be_disabled_before_downtime(self):
        log = self.invoke(error='restart')
        self.assertNotIn('stop -t', log)
        self.assertNotIn('deletion_job.py batch', log)

    def test_uncertain_or_interrupted_run_stays_closed(self):
        for error in ('inflight', 'killed', 'job', 'https'):
            with self.subTest(error=error):
                marker = self.root / 'state/deletion-blocked'
                marker.unlink(missing_ok=True)
                log = self.invoke(error=error)
                self.assertTrue(marker.is_file())
                self.assertIn('REVOKE CONNECT', log.splitlines()[-1])
                if error != 'https':
                    self.assertNotIn('start aaaaaaaaaaaaaa', log)
                self.assertNotIn('update --restart=unless-stopped', log)
                if error in ('inflight', 'killed'):
                    self.assertNotIn('deletion_job.py batch', log)
                self.assertNotIn('deletion_job.py batch', self.invoke(error='blocked'))


class CheckpointTest(unittest.TestCase):
    def setUp(self):
        self.binding = dict(LedgerId='a'*32, TableId='table')
        self.head = dict(pk={'S': 'records#'+'a'*32}, sk={'S': 'head'}, position={'N': '0'},
                         digest={'S': hashlib.sha256(('arran-deletions-v1:'+'a'*32).encode()).hexdigest()})

    def test_bad_genesis_or_wrong_ledger(self):
        for change in (dict(pk={'S': 'records#other'}), dict(digest={'S': '0'*64})):
            with self.assertRaises(ValueError):
                job.verify_head(self.binding, dict(self.head, **change))

    def test_short_credentials_are_rejected(self):
        auth = dict(Version=1, AccessKeyId='test', SecretAccessKey='test', SessionToken='test',
                    Expiration='2000-12-13T00:00:00Z')
        with patch.object(job, 'secure'), patch.object(job, 'call', return_value=json.dumps(auth)):
            with self.assertRaises(ValueError):
                job.credentials()

    def test_recovery_requires_a_matching_one_use_independent_head(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(job, 'secure'), \
                patch.object(job, 'Path', side_effect=lambda name: Path(tmp) / name), \
                patch.object(job, 'call') as inspect:
            stopped = 'exited false 0 137 true 2026-12-13T10:20:30.000Z'
            inspect.return_value = stopped
            root = Path(tmp) / 'state'
            root.mkdir()
            (root / 'deletion-blocked').write_text('a' * 32 + '\ncluster db aaaaaaaaaaaa caddy release')
            saved = dict(Head=self.head)
            newer = dict(self.head, position={'N': '1'}, digest={'S': 'b'*64})
            approval = root / 'deletion-recovery.json'
            good = dict(Incident='a'*32, TableId='table', PriorHead=self.head, Head=newer,
                        StoppedAPI=stopped, ExternalWork='independently-reconciled')
            for invalid in (dict(Incident='c'*32), dict(Head=self.head), dict(PriorHead=newer), dict(TableId='other'),
                            dict(StoppedAPI=stopped.replace('137 true', '0 false')), dict(ExternalWork='unknown'),
                            dict(StoppedAPI=stopped.replace('30.000Z', '31.000Z'))):
                approval.write_text(json.dumps({**good, **invalid}))
                with self.assertRaises(ValueError):
                    job.authorize_recovery(self.binding, saved, newer)
            approval.write_text(json.dumps(good))
            inspect.return_value = 'running true 321 0 false 2026-12-13T10:20:30.000Z'
            with self.assertRaises(ValueError):
                job.authorize_recovery(self.binding, saved, newer)
            inspect.return_value = stopped
            self.assertEqual(job.authorize_recovery(self.binding, saved, newer)['ARRAN_DELETION_PRIOR_COUNT'], '0')
            self.assertEqual(inspect.call_args.args[0][-1], 'aaaaaaaaaaaa')
            self.assertFalse(approval.exists())
            with self.assertRaises(FileNotFoundError):
                job.authorize_recovery(self.binding, saved, newer)

    def test_no_local_advance_until_s3_accepts(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, BACKUP_BUCKET='test'), \
                patch.object(job, 'CHECKPOINT', Path(tmp) / 'head'), patch.object(job, 'call') as call:
            job.CHECKPOINT.write_text('old')
            call.return_value = '{"ServerSideEncryption":"AES256","VersionId":"null"}'
            with self.assertRaises(ValueError):
                job.publish(self.binding, self.head, {})
            self.assertEqual(job.CHECKPOINT.read_text(), 'old')
            call.return_value = '{"ServerSideEncryption":"AES256","VersionId":"new"}'
            job.publish(self.binding, self.head, {})
            self.assertEqual(json.loads(job.CHECKPOINT.read_text())['Head'], self.head)
            args = call.call_args.args[0]
            self.assertEqual(args[args.index('--if-none-match') + 1], '*')
            self.assertTrue(args[args.index('--key') + 1].startswith('deletion-head/' + 'a'*32 + '/'))
