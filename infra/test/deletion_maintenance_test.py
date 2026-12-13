"""Run the host job with no Docker daemon, AWS identity, or real database."""
import base64
import configparser
import hashlib
import io
import struct
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch

from infra.operations import audit_deletion_requests as audit
from infra.operations import deletion_admission as admission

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
    [[ $FAIL != unsealed || $3 != preserve ]] || exit 1
    echo 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee 0' ;;
  systemctl)
    if [[ $1 = is-active ]]; then [[ $FAIL != timer ]] && [[ $FAIL != socket || $3 != arran-admission.socket ]]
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
        calls = ('deletion_job.py preserve', 'update --restart=no', 'flock -w 30 9', 'stop -t 45 caddy', 'stop -t 90 api', 'REVOKE CONNECT', 'pg_stat_activity',
                 'deletion_job.py batch', 'GRANT CONNECT', 'start aaaaaaaaaaaaaa', 'start cccccccccccccc', 'curl --fail', 'update --restart=unless-stopped')
        order = [log.index(c) for c in calls]
        self.assertEqual(order, sorted(order))
        self.assertLess(log.index('ai_consent_inflight'), log.index('stop -t 45 caddy'))
        self.assertGreater(log.rindex('ai_consent_inflight'), log.index('pg_stat_activity'))
        self.assertFalse((self.root / 'state/deletion-blocked').exists())
        self.assertIn('SET checked_at=clock_timestamp()', self.invoke('probe'))
        for error in ('credentials', 'timer', 'known', 'socket', 'unsealed'):
            log = self.invoke('probe', error)
            self.assertIn("SET checked_at='epoch'", log)
            self.assertNotIn('SET checked_at=clock_timestamp()', log)

    def test_background_repair_precedes_readiness_and_maintenance(self):
        self.assertNotIn('stop -t', self.invoke(error='unsealed'))
        self.assertIn('deletion_job.py preserve', self.invoke('probe', 'socket'))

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


class AdmissionTest(unittest.TestCase):
    ledger = 'a'*32
    request = ('1', 'b'*32, '2026-12-10T15:01:02.123456Z')

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.directory = Path(tmp.name)
        for mock in (patch.object(admission, 'DIRECTORY', self.directory),
                     patch.object(admission, 'secure_directory'), patch.object(job, 'secure'),
                     patch.dict(os.environ, BACKUP_BUCKET='test')):
            mock.start()
            self.addCleanup(mock.stop)

    def upload(self, args, env, timeout):
        self.assertEqual(args[:3], ['aws', 's3api', 'put-object'])
        self.assertEqual(args[args.index('--if-none-match') + 1], '*')
        self.assertEqual(args[args.index('--server-side-encryption') + 1], 'AES256')
        self.assertEqual(timeout, 8)
        body = Path(args[args.index('--body') + 1]).read_bytes()
        self.assertEqual(json.loads(body), {'OwnerId': self.request[1], 'RequestedAt': self.request[2]})
        checksum = base64.b64encode(hashlib.sha256(body).digest()).decode()
        self.assertEqual(args[args.index('--checksum-sha256') + 1], checksum)
        key = args[args.index('--key') + 1]
        self.assertTrue(key.startswith('deletion-head/' + self.ledger + '/requests/' + hashlib.sha256(body).hexdigest() + '-'))
        return json.dumps(dict(VersionId='version', ChecksumSHA256=checksum, ServerSideEncryption='AES256'))

    def test_only_same_committed_request_gets_one_receipt(self):
        with patch.object(admission, '_pending_rows') as snapshot, patch.object(job, 'call', side_effect=self.upload) as upload:
            for rows in ([], [('2', *self.request[1:])], [('1', 'c'*32, self.request[2])],
                         [(*self.request[:2], self.request[2].replace('123', '234'))]):
                snapshot.return_value = rows, False
                with self.assertRaises(ValueError):
                    admission.preserve(self.ledger, {}, 'confirm', self.request)
            snapshot.return_value = [self.request], False
            with self.assertRaises(ValueError):
                admission.preserve(self.ledger, {}, 'verify')
            upload.assert_not_called()
            expected = hashlib.sha256((' '.join(self.request[1:]) + '\n').encode()).hexdigest()
            for _ in range(2):
                self.assertEqual(admission.preserve(self.ledger, {}, 'confirm', self.request), expected)
            self.assertEqual(admission.preserve(self.ledger, {}, 'verify'), expected)
            upload.assert_called_once()
            saved = next(self.directory.glob('*.json'))
            saved.write_text(json.dumps({**json.loads(saved.read_text()), 'VersionId': 'null'}))
            with self.assertRaises(ValueError):
                admission.preserve(self.ledger, {}, 'repair')
            upload.assert_called_once()

    def test_unknown_response_and_bad_version_never_count_as_success(self):
        with patch.object(admission, '_pending_rows', return_value=([self.request], False)), patch.object(job, 'call') as call:
            def upload(*args, **kwargs):
                data = json.loads(self.upload(*args, **kwargs))
                if call.call_count == 1:
                    raise TimeoutError
                if call.call_count == 2:
                    data['VersionId'] = 'null'
                if call.call_count == 3:
                    data['ChecksumSHA256'] = 'bad'
                return json.dumps(data)
            call.side_effect = upload
            for error in (TimeoutError, ValueError, ValueError):
                with self.assertRaises(error):
                    admission.preserve(self.ledger, {}, 'repair')
                self.assertFalse(list(self.directory.iterdir()))
            admission.preserve(self.ledger, {}, 'repair')
            keys = [a.args[0][a.args[0].index('--key') + 1] for a in call.call_args_list]
            self.assertEqual(len(set(keys)), 4)
            self.assertEqual(len({k[:-37] for k in keys}), 1)

    def test_socket_creation_does_not_require_host_user_for_container_uid(self):
        unit = configparser.ConfigParser()
        unit.read(OPS / 'arran-admission.socket')
        socket = unit['Socket']
        self.assertEqual(socket['SocketUser'], 'root')
        self.assertEqual(socket['SocketMode'], '0600')
        self.assertEqual(socket['ListenStream'], '/opt/arran/run/deletion/admission.sock')
        self.assertEqual(socket['ExecStartPost'], '/usr/bin/chown 10001 ' + socket['ListenStream'])

    def test_uid_frame_and_command_validation(self):
        with patch.object(admission.socket, 'SO_PEERCRED', 17, create=True), patch.object(job, 'provider_credentials') as creds:
            conn = Mock()
            conn.getsockopt.return_value = struct.pack('3i', 20, 10000, 10001)
            with self.assertRaises(ValueError):
                admission.serve(conn)
            conn.getsockopt.return_value = struct.pack('3i', 20, 10001, 10001)
            for data in (b'READY', b'READY\nREADY\n', b'DELETE 1\n', b'SEAL 1;abc\n', b'x'*129+b'\n'):
                conn.makefile.return_value = io.BytesIO(data)
                with self.assertRaises(ValueError):
                    admission.serve(conn)
            creds.assert_not_called()
            conn.sendall.assert_not_called()
            with patch.object(admission, 'handle') as handle:
                conn.makefile.return_value = io.BytesIO(b'READY\n')
                admission.serve(conn)
                handle.assert_called_once_with('READY')
                conn.sendall.assert_called_once_with(b'OK\n')

    def test_read_only_query_rejects_missing_binding_and_bad_id(self):
        with patch.object(admission.subprocess, 'run') as run:
            with self.assertRaises(ValueError):
                admission.pending(self.ledger, '1; SELECT 2')
            run.assert_not_called()
            run.return_value.stdout = 'c'*32 + '\n'
            with self.assertRaises(ValueError):
                admission.pending(self.ledger)
            run.return_value.stdout = self.ledger + '\nt ' + ' '.join(self.request) + '\n'
            self.assertEqual(admission.pending(self.ledger, '1'), [self.request])
            sql = run.call_args.kwargs['input']
            for term in ('READ ONLY', 'w.deletion_requested', 'w.completed_at IS NULL', 'u.is_active', 'w.user_id=1'):
                self.assertIn(term, sql)

    def test_preflight_probes_actual_write_without_personal_data(self):
        def deny(args, env, timeout):
            self.assertEqual(Path(args[args.index('--body')+1]).read_bytes(), b'{}')
            self.assertRegex(args[args.index('--key')+1], '^deletion-head/' + self.ledger + r'/requests/probes/[0-9a-f]{32}\.json$')
            self.assertEqual(args[args.index('--server-side-encryption')+1], 'AES256')
            self.assertEqual(args[args.index('--if-none-match')+1], '*')
            raise PermissionError
        with patch.object(job, 'call', side_effect=deny), self.assertRaises(PermissionError):
            admission.probe_write(self.ledger, {})
        self.assertFalse(list(self.directory.iterdir()))

    def test_repair_preserves_active_owner_but_blocks_mixed_set(self):
        with patch.object(admission.subprocess, 'run') as run, patch.object(job, 'call', side_effect=self.upload) as upload:
            inactive = 'f 2 ' + 'a'*32 + ' ' + self.request[2]
            active = 't ' + ' '.join(self.request)
            run.return_value.stdout = self.ledger + '\n' + inactive + '\n' + active + '\n'
            for mode in ('verify', 'recover', 'confirm'):
                with self.assertRaises(ValueError):
                    admission.preserve(self.ledger, {}, mode, self.request if mode == 'confirm' else None)
            upload.assert_not_called()
            self.assertNotIn('AND u.is_active', run.call_args.kwargs['input'])
            for _ in range(2):
                with self.assertRaises(ValueError):
                    admission.preserve(self.ledger, {}, 'repair')
                upload.assert_called_once()
            run.return_value.stdout = self.ledger + '\n' + active + '\n'
            self.assertEqual(admission.preserve(self.ledger, {}, 'verify'),
                             hashlib.sha256((' '.join(self.request[1:]) + '\n').encode()).hexdigest())
            upload.assert_called_once()

    def test_admission_provider_is_required_without_job_fallback(self):
        binding = self.directory / 'binding.json'
        binding.write_text(json.dumps(dict(LedgerId=self.ledger)))
        provider = 'secrets/admission-credentials'
        self.assertIn('InaccessiblePaths=-/opt/arran/secrets/deletion-credentials',
                      (OPS / 'arran-admission@.service').read_text())
        with patch.object(job, 'BINDING', binding), patch.object(job, 'call') as call, \
                patch.object(admission, 'probe_write') as probe, patch.object(admission, 'preserve') as preserve:
            for command in ('READY', 'PREPARE', 'SEAL ' + ' '.join(self.request)):
                call.reset_mock()
                call.side_effect = FileNotFoundError
                with self.assertRaises(FileNotFoundError):
                    admission.confirm(command, admission.REQUEST.fullmatch(command.removeprefix('SEAL ')))
                call.assert_called_once_with([provider])
            probe.assert_not_called()
            preserve.assert_not_called()
            call.side_effect = None
            expires = job.dt.datetime.now(job.UTC) + job.dt.timedelta(minutes=14)
            call.return_value = json.dumps(dict(Version=1, Expiration=expires.isoformat(), AccessKeyId='scoped',
                                                SecretAccessKey='test', SessionToken='test'))
            admission.confirm('PREPARE', None)
            call.assert_called_with([provider])
            self.assertEqual(probe.call_args.args[1]['AWS_ACCESS_KEY_ID'], 'scoped')
            job.credentials()
            call.assert_called_with(['secrets/deletion-credentials'])


class RestoreRequestAuditTest(unittest.TestCase):
    def write(self, name, data):
        path = self.root / name
        path.write_text(json.dumps(data))
        path.chmod(0o600)
        return path

    def add(self, data, suffix, probe=False, receipt=True):
        body = json.dumps(data, separators=(',', ':')).encode()
        digest = hashlib.sha256(body)
        name = ('probes/' if probe else digest.hexdigest() + '-') + suffix*32 + '.json'
        key = self.prefix + name
        version = 'version-' + suffix
        self.versions.append(dict(Key=key, VersionId=version, IsLatest=True, Size=len(body)))
        checksum = base64.b64encode(digest.digest()).decode()
        self.objects[key] = body, dict(VersionId=version, ServerSideEncryption='AES256',
                                       ContentLength=len(body), ChecksumSHA256=checksum)
        if receipt and not probe:
            return self.write('receipts/' + digest.hexdigest() + '.json',
                              dict(Bucket='test-store', Key=key, VersionId=version, ChecksumSHA256=checksum))

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        (self.root / 'receipts').mkdir(mode=0o700)
        ledger, owner = 'a'*32, 'b'*32
        self.prefix = f'deletion-head/{ledger}/requests/'
        genesis = hashlib.sha256(('arran-deletions-v1:' + ledger).encode()).hexdigest()
        digest = hashlib.sha256(f'{genesis}:1:{owner}'.encode()).hexdigest()
        self.review = dict(Bucket='test-store', LedgerId=ledger, AccountId='123456789012',
                           CandidateDatabase='arran_restore_test', CandidateID='d'*32, CandidateOID=1234,
                           DeletedOwners=[owner], Position=1, Digest=digest)
        self.write('review.json', self.review)
        self.pending = dict(OwnerId='c'*32, RequestedAt='2026-12-13T09:11:22.123456Z')
        snapshot = dict(LedgerId=ledger, AppliedCount=1, AppliedDigest=hashlib.sha256(owner.encode()).hexdigest(),
                        Pending=[self.pending])
        self.write('source.json', dict(snapshot, Database='arran', CandidateID=None, CandidateOID=None))
        self.candidate = dict(snapshot, Database='arran_restore_test', CandidateID='d'*32, CandidateOID=1234)
        self.write('candidate.json', self.candidate)
        self.versions, self.objects = [], {}
        self.add(dict(self.pending, OwnerId=owner), '1')
        self.receipt = self.add(self.pending, '2')
        self.add(self.pending, '3', receipt=False)
        self.add({}, '4', probe=True)
        self.scans = 0
        self.fault = ''
        mock = patch.object(audit.subprocess, 'run', side_effect=self.cli)
        self.run_cli = mock.start()
        self.addCleanup(mock.stop)

    def cli(self, args, **kwargs):
        self.assertEqual(args[:2], ['aws', 's3api'])
        self.assertEqual(args[args.index('--expected-bucket-owner') + 1], self.review['AccountId'])
        if args[2] == 'list-object-versions':
            self.assertIn('--no-paginate', args)
            self.assertEqual(args[args.index('--prefix') + 1], self.prefix)
            result = dict(Name='test-store', Prefix=self.prefix, IsTruncated=False)
            if '--key-marker' not in args:
                self.scans += 1
                first = self.versions[0]
                result.update(IsTruncated=True, Versions=[first], NextKeyMarker=first['Key'],
                              NextVersionIdMarker=first['VersionId'])
                if self.fault == 'cursor':
                    result.pop('NextVersionIdMarker')
            else:
                self.assertEqual(args[args.index('--key-marker')+1], self.versions[0]['Key'])
                self.assertIn('--version-id-marker=' + self.versions[0]['VersionId'], args)
                result.update(Versions=self.versions[1:])
                if self.fault == 'marker':
                    result.update(DeleteMarkers=[{}])
                if self.fault == 'swap' and self.scans == 2:
                    self.write('review.json', dict(self.review, CandidateOID=2345))
                    self.write('candidate.json', dict(self.candidate, CandidateOID=2345))
                if self.fault == 'replace' and self.scans == 2:
                    self.write('new.json', self.candidate).replace(self.root / 'candidate.json')
                if self.fault == 'changed' and self.scans == 2:
                    result['Versions'].pop()
        else:
            self.assertEqual(args[2], 'get-object')
            self.assertEqual(args[args.index('--checksum-mode')+1], 'ENABLED')
            key = args[args.index('--key')+1]
            body, result = self.objects[key]
            self.assertIn('--version-id=' + result['VersionId'], args)
            Path(args[-1]).write_bytes(body)
            if self.fault == 'body':
                Path(args[-1]).write_bytes(b'[]')
            if self.fault in ('ChecksumSHA256', 'VersionId', 'ServerSideEncryption'):
                result = {**result, self.fault: 'invalid'}
            if self.fault == 'denied':
                raise PermissionError(self.pending)
        return subprocess.CompletedProcess(args, 0, stdout=json.dumps(result).encode())

    def test_double_scan_pagination_probe_retry_and_exact_local_receipt(self):
        self.assertEqual(audit.audit(self.root), (4, 1, 1))
        self.assertEqual(self.scans, 2)
        self.assertEqual(self.run_cli.call_count, 8)

    def test_failed_or_changed_read_never_passes(self):
        for self.fault in ('cursor', 'marker', 'changed', 'body', 'ChecksumSHA256', 'VersionId', 'ServerSideEncryption'):
            self.scans = 0
            with self.subTest(fault=self.fault), self.assertRaises((ValueError, KeyError)):
                audit.audit(self.root)
        self.fault = 'denied'
        with patch('sys.stderr', new_callable=io.StringIO) as err, patch('sys.stdout', new_callable=io.StringIO) as out:
            self.assertEqual(audit.main([str(self.root)]), 1)
            self.assertNotIn(self.pending['OwnerId'], err.getvalue())
            self.assertEqual(out.getvalue(), '')

    def test_candidate_is_bound_to_independently_verified_database_id_and_oid(self):
        for change in (dict(Database='arran_restore_other'), dict(CandidateID='e'*32), dict(CandidateOID=1235),
                       dict(CandidateID=None), dict(CandidateOID=1234.0)):
            self.write('candidate.json', dict(self.candidate, **change))
            with self.assertRaises(ValueError):
                audit.audit(self.root)
        for oid in (True, 0, -1, 4294967296, '1234'):
            self.write('candidate.json', dict(self.candidate, CandidateOID=oid))
            self.write('review.json', dict(self.review, CandidateOID=oid))
            with self.assertRaises(ValueError):
                audit.audit(self.root)
        self.run_cli.assert_not_called()

    def test_snapshot_replacement_during_last_inventory_is_rejected(self):
        for self.fault in ('swap', 'replace'):
            self.scans = 0
            self.write('review.json', self.review)
            self.write('candidate.json', self.candidate)
            with self.assertRaises(ValueError):
                audit.audit(self.root)
            self.assertEqual(self.scans, 2)

    def test_invalid_local_evidence_fails(self):
        for change in (dict(Database='arran'), dict(Pending=[]), dict(Pending=[self.pending]*2),
                       dict(AppliedCount=0), dict(AppliedDigest=''), dict(LedgerId='0'*32),
                       dict(Pending=[dict(self.pending, RequestedAt='2026-12-13T09:11:22.111111Z')])):
            self.write('candidate.json', dict(self.candidate, **change))
            with self.assertRaises(ValueError):
                audit.audit(self.root)
        self.write('candidate.json', self.candidate)
        self.write('review.json', dict(self.review, Digest='0'*64))
        with self.assertRaises(ValueError):
            audit.audit(self.root)
        self.write('review.json', self.review)
        self.receipt.chmod(0o644)
        with self.assertRaises(ValueError):
            audit.audit(self.root)
        self.receipt.unlink()
        with self.assertRaises(ValueError):
            audit.audit(self.root)

    def test_conflicting_time_noncanonical_request_or_invalid_probe(self):
        for change in (dict(RequestedAt='2026-12-14T09:11:22.123456Z'),
                       dict(RequestedAt='2026-02-31T09:11:22.123456Z'), dict(Extra='x')):
            self.add(dict(self.pending, **change), '5')
            with self.assertRaises(ValueError):
                audit.audit(self.root)
            self.versions.pop()
            for path in (self.root / 'receipts').iterdir():
                if json.loads(path.read_text())['VersionId'] == 'version-5':
                    path.unlink()
        self.add([], '6', probe=True)
        with self.assertRaises(ValueError):
            audit.audit(self.root)

    def test_missing_duplicate_and_invalid_versions(self):
        first = self.versions[0]
        for item in (first, dict(first, VersionId='other'), dict(first, Key=self.prefix+'unknown'),
                     dict(first, IsLatest=False), dict(first, VersionId='null')):
            self.versions.append(item)
            with self.assertRaises(ValueError):
                audit.audit(self.root)
            self.versions.pop()
        self.versions.pop(1)
        with self.assertRaises(ValueError):
            audit.audit(self.root)
