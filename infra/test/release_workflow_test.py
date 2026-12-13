"""Run the actual release scripts with isolated Docker/AWS command doubles.

No root, Docker daemon, network, or real credentials are used. flock's command
interface is adapted to Python fcntl so the scripts' real advisory lock is tested
on developer machines as well as Linux.
"""
import fcntl
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

OPERATIONS = Path(__file__).resolve().parents[1] / 'operations'
DOUBLE = r'''#!/usr/bin/env python3
import fcntl, json, os, pathlib, sys, time, uuid
name = pathlib.Path(sys.argv[0]).name
args = sys.argv[1:]
root = pathlib.Path(os.environ['TEST_ROOT'])
file = root / 'fixture.json'
data = json.loads(file.read_text())
def save(): file.write_text(json.dumps(data))
if name == 'id': print('0')
elif name == 'timeout': os.execvp(args[1], args[1:])
elif name == 'flock':
    deadline = time.monotonic()
    if args[:2] == ['-w', '120']:
        deadline += 2  # Short bounded deadline in the isolated test.
    while True:
        try:
            fcntl.flock(int(args[-1]), fcntl.LOCK_EX | fcntl.LOCK_NB)
            break
        except BlockingIOError:
            if time.monotonic() >= deadline: sys.exit(1)
            (root/'waiting').touch()
            time.sleep(.02)
elif name == 'cat':
    if args == ['/proc/sys/kernel/random/uuid']: print(uuid.uuid4())
    else: os.execv('/bin/cat', ['cat'] + args)
elif name == 'curl': print('{"status":"ok"}')
elif name == 'aws':
    data['upload_attempts'] += 1
    if data['upload_attempts'] == data.get('fail_upload_at'):
        save(); sys.exit(1)
    source = pathlib.Path(args[args.index('cp') + 1])
    if source.name == 'release.txt': data['manifests'].append(source.read_text())
    save()
elif name == 'systemctl':
    unit = next((a for a in args if a.startswith(('arran-withdrawal','arran-deletion'))), '')
    if data.get('systemctl_unavailable'): sys.exit(1)
    units = data.setdefault('units', {})
    state = units.setdefault(unit, {'load': 'loaded', 'active': 'active', 'file': 'enabled'})
    if args[0] == 'show':
        prop = next(a for a in args if a.startswith('--property='))
        if prop == '--property=LoadState' and ((unit.endswith('.timer') and data.get('fail_timer_load')) or
                                             (unit.endswith('.service') and data.get('fail_service_load'))): sys.exit(1)
        print({'--property=LoadState': state['load'], '--property=ActiveState': state['active'],
               '--property=UnitFileState': state['file']}[prop])
    elif args[0] == 'disable':
        if data.get('fail_timer_stop'): sys.exit(1)
        state.update(active='inactive', file='disabled'); save()
    elif args[0] == 'stop':
        data.setdefault('stop_attempts', []).append(unit); save()
        if data.get('fail_service_stop') and unit.endswith('.service'): sys.exit(1)
        state['active'] = 'inactive'; save()
    else: raise AssertionError(args)
elif name == 'docker':
    if args[:2] == ['--host', 'unix:///var/run/docker.sock']:
        assert 'DOCKER_CONTEXT' not in os.environ and 'DOCKER_HOST' not in os.environ
        args = args[2:]
        if data.get('docker_unavailable'): sys.exit(1)
        if args[:2] == ['ps', '-a']:
            rows = [('aaaaaaaaaaaa', 'arran-production', 'db', 'running')]
            for service, ident in [('api', 'bbbbbbbbbbbb'), ('caddy', 'cccccccccccc')]:
                running = data['public'] and service not in data.get('stopped_containers', [])
                rows.append((ident, 'arran-production', service, 'running' if running else 'exited'))
            if data.get('unknown_service'): rows.append(('dddddddddddd', 'arran-production', 'unknown', 'running'))
            if data.get('other_project'): rows.append(('eeeeeeeeeeee', 'other-project', 'api', 'running'))
            if data.get('unlabelled'): rows.append(('ffffffffffff', '', '', 'running'))
            filters = [args[i + 1] for i, a in enumerate(args[:-1]) if a == '--filter']
            for ident, project, service, state in rows:
                if any(f.startswith('label=com.docker.compose.project=') and f.split('=', 2)[2] != project for f in filters): continue
                workdir = str(root) if project else ''
                configs = str(root / 'compose.yaml') if project else ''
                print('|'.join((ident, project, service, workdir, configs, state)))
            sys.exit(0)
        if args[:3] == ['stop', '--time', '30']:
            if data.get('docker_stop_fail') or data.get('docker_stop_no_effect'): sys.exit(1 if data.get('docker_stop_fail') else 0)
            ident = args[-1]
            service = {'bbbbbbbbbbbb': 'api', 'cccccccccccc': 'caddy'}[ident]
            if data.get('stuck_service') != service:
                stopped = data.setdefault('stopped_containers', [])
                if service not in stopped: stopped.append(service)
                if set(stopped) >= {'api', 'caddy'}: data['public'] = False
            save(); sys.exit(0)
        raise AssertionError(args)
    if args[:2] == ['image', 'inspect']:
        print(data.get('image_override', 'sha256:' + args[-1])); sys.exit(0)
    assert args[0] == 'compose', args
    args = args[args.index('-f') + 2:]
    if args[:1] == ['config']: pass
    elif args[:1] == ['up']:
        if 'api' in args: data['public'] = True; data['stopped_containers'] = []; save()
    elif args[:1] == ['stop']: data['public'] = False; save()
    elif args[:1] == ['run']:
        assert args[-1] == 'migrate'
        data['schema'] = 1
        data['migrations'] += 1
        failing = data.pop('fail_migration', False)
        save()
        if failing: sys.exit(1)
    elif args[:3] == ['exec', '-T', 'db']:
        command = args[3:]
        if command[0] == 'psql':
            if '-c' in command: print(data['schema'])
            else: sys.stdin.read()
        elif command[0] == 'pg_dump':
            if (root / 'pause-dump').exists():
                (root / 'dump-paused').touch()
                while not (root / 'resume-dump').exists(): time.sleep(0.01)
            print('synthetic consistent dump')
        elif command[0] == 'pg_restore': sys.stdin.read()
        else: raise AssertionError(command)
    else: raise AssertionError(args)
else: raise AssertionError(name)
'''


class PublicInformationTest(unittest.TestCase):
    def test_public_directory_contains_only_reviewed_documents_and_styles(self):
        public = OPERATIONS / 'public'
        self.assertFalse(public.is_symlink())
        entries = list(public.rglob('*'))
        self.assertFalse(any(path.is_symlink() for path in entries))
        self.assertEqual({path.relative_to(public).as_posix() for path in entries},
                         {'privacy', 'privacy/index.html', 'support', 'support/index.html', 'app-info.css'})
        self.assertTrue((public / 'app-info.css').read_text().strip())
        for name, other in (('privacy', 'support'), ('support', 'privacy')):
            html = (public / name / 'index.html').read_text()
            for term in ('href="/app-info.css"', f'href="/{other}/"', 'mailto:spendablepartner@gmail.com',
                         'ご本人が同意した場合に限り', 'OpenAI', '毎日午前0時（日本時間）', '受付を停止している間'):
                self.assertIn(term, html)
            for term in ('公開前', 'class="draft"', '<script', '<form'):
                self.assertNotIn(term, html)
        self.assertIn('ランダムな識別子、申込時刻', (public / 'privacy/index.html').read_text())
        self.assertIn('受付番号から計算したハッシュ値', (public / 'privacy/index.html').read_text())
        for term in ('管理者が発行したユーザー名', '招待制', '削除完了の確認', '受付番号はメールで送らない'):
            self.assertIn(term, (public / 'support/index.html').read_text())


class ReleaseWorkflowTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        for name in ('common.sh', 'release-state.sh', 'deploy.sh', 'backup.sh', 'grant-runtime.sql', 'restore-cutover.sh', 'compose.yaml'):
            shutil.copy(OPERATIONS / name, self.root / name)
        (self.root / 'secrets').mkdir()
        (self.root / 'secrets/openai_key').touch()
        (self.root / 'bin').mkdir()
        for name in ('docker', 'aws', 'id', 'curl', 'cat', 'flock', 'systemctl', 'timeout'):
            tool = self.root / 'bin' / name
            tool.write_text(DOUBLE)
            tool.chmod(0o755)
        self.fixture = self.root / 'fixture.json'
        self.fixture.write_text(json.dumps(dict(schema=0, migrations=0, upload_attempts=0, manifests=[], public=False)))
        self.env = dict(os.environ, TEST_ROOT=str(self.root), PATH=str(self.root / 'bin') + ':' + os.environ['PATH'])
        self.configure('release1')

    def configure(self, image):
        (self.root / 'deploy.env').write_text(
            f'API_IMAGE={image}\nPOSTGRES_IMAGE=postgres@sha256:fixture\nCADDY_IMAGE=caddy@sha256:fixture\n'
            'DOMAIN=api.arran-test.net\nBACKUP_BUCKET=fixture\nAWS_PROFILE=fixture\n')

    def data(self):
        return json.loads(self.fixture.read_text())

    def change(self, **values):
        data = self.data()
        if values.get('public'): data['stopped_containers'] = []
        data.update(values)
        self.fixture.write_text(json.dumps(data))

    def run_script(self, script, *args, success=True):
        result = subprocess.run(['bash', str(self.root / script), *args], env=self.env,
                                capture_output=True, text=True, timeout=20)
        self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
        return result

    def test_deletion_failure_blocks_deployment_and_backup(self):
        self.run_script('deploy.sh', 'initial')
        (self.root/'state/deletion-blocked').touch()
        self.run_script('deploy.sh', 'update', success=False)
        self.run_script('backup.sh', success=False)

    def test_restore_cutover_rejects_unverified_evidence_and_blocks_deploy(self):
        self.run_script('deploy.sh', 'initial')
        for argument in ('', 'missing', 'invalid', 'old-head', 'verified'):
            args = (argument,) if argument else ()
            self.run_script('restore-cutover.sh', *args, success=False)
            self.assertTrue((self.root / 'state/restore-cutover-blocked').exists())
            self.run_script('deploy.sh', 'update', success=False)
            self.assertFalse(self.data()['public'])

    def test_shutdown_failures_preserve_stop_and_refuse_cutover(self):
        for failure in ('docker_unavailable', 'docker_stop_fail', 'docker_stop_no_effect',
                        'unknown_service', 'systemctl_unavailable', 'fail_timer_stop', 'fail_service_stop'):
            with self.subTest(failure=failure):
                self.change(public=True, **{failure: True})
                result = self.run_script('restore-cutover.sh', success=False)
                self.assertIn('incomplete or unverified', result.stderr)
                self.assertTrue((self.root / 'state/restore-cutover-blocked').exists())
                self.run_script('deploy.sh', 'initial', success=False)
                self.change(**{failure: False})

    def test_shutdown_disables_persistent_timers_and_stops_services(self):
        self.change(public=True)
        self.env['DOCKER_CONTEXT'] = 'other-host'
        self.env['DOCKER_HOST'] = 'tcp://other-host:2375'
        result = self.run_script('restore-cutover.sh', success=False)
        self.assertIn('external processing and other hosts are not verified', result.stderr)
        self.assertFalse(self.data()['public'])
        for unit, state in self.data()['units'].items():
            self.assertEqual(state['active'], 'inactive', unit)
            if unit.endswith('.timer'): self.assertEqual(state['file'], 'disabled', unit)

    def test_one_remaining_api_container_is_unverified(self):
        self.change(public=True, stuck_service='api')
        result = self.run_script('restore-cutover.sh', success=False)
        self.assertIn('incomplete or unverified', result.stderr)
        self.assertTrue(self.data()['public'])
        self.assertIn('caddy', self.data()['stopped_containers'])

    def test_other_compose_project_in_same_directory_is_unverified(self):
        self.change(public=False, other_project=True)
        result = self.run_script('restore-cutover.sh', success=False)
        self.assertIn('incomplete or unverified', result.stderr)
        self.assertTrue((self.root / 'state/restore-cutover-blocked').exists())

    def test_unlabelled_running_container_is_unverified(self):
        self.change(unlabelled=True)
        result = self.run_script('restore-cutover.sh', success=False)
        self.assertIn('incomplete or unverified', result.stderr)

    def test_timer_stop_is_attempted_even_if_disable_or_load_fails(self):
        for failure in ('fail_timer_stop', 'fail_timer_load'):
            with self.subTest(failure=failure):
                self.change(stop_attempts=[], units={}, **{failure: True})
                result = self.run_script('restore-cutover.sh', success=False)
                self.assertIn('incomplete or unverified', result.stderr)
                self.assertIn('arran-withdrawal.timer', self.data()['stop_attempts'])
                self.assertEqual(self.data()['units']['arran-withdrawal.timer']['active'], 'inactive')
                if failure == 'fail_timer_load':
                    self.assertEqual(self.data()['units']['arran-withdrawal.timer']['file'], 'disabled')
                self.change(**{failure: False})

    def test_service_stop_is_attempted_even_if_load_check_fails(self):
        self.change(fail_service_load=True)
        result = self.run_script('restore-cutover.sh', success=False)
        self.assertIn('incomplete or unverified', result.stderr)
        self.assertIn('arran-withdrawal.service', self.data()['stop_attempts'])
        self.assertEqual(self.data()['units']['arran-withdrawal.service']['active'], 'inactive')

    def test_restore_request_during_deploy_is_not_accepted_and_can_retry(self):
        self.run_script('deploy.sh', 'initial')
        (self.root / 'pause-dump').touch()
        proc = subprocess.Popen(['bash', str(self.root / 'deploy.sh'), 'update'], env=self.env,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        import time
        deadline = time.monotonic() + 10
        while not (self.root / 'dump-paused').exists() and time.monotonic() < deadline:
            time.sleep(0.01)
        try:
            self.assertTrue((self.root / 'dump-paused').exists())
            result = self.run_script('restore-cutover.sh', success=False)
            self.assertIn('not recorded', result.stderr)
            self.assertFalse((self.root / 'state/restore-cutover-blocked').exists())
        finally:
            (self.root / 'resume-dump').touch()
            out, err = proc.communicate(timeout=20)
        self.assertEqual(proc.returncode, 0, out + err)
        self.assertTrue(self.data()['public'])
        self.run_script('restore-cutover.sh', success=False)
        self.assertTrue((self.root / 'state/restore-cutover-blocked').exists())
        self.run_script('deploy.sh', 'update', success=False)

    def test_restore_request_is_recorded_without_deploy_env(self):
        (self.root / 'deploy.env').unlink()
        self.change(public=True)
        self.run_script('restore-cutover.sh', success=False)
        self.assertTrue((self.root / 'state/restore-cutover-blocked').exists())
        self.assertFalse(self.data()['public'])
        self.configure('release1')
        self.run_script('deploy.sh', 'initial', success=False)

    def test_initial_backup_failure_resumes_without_old_api_or_secret_changes(self):
        self.change(fail_upload_at=1)
        secret_before = (self.root / 'secrets/openai_key').read_bytes()
        self.run_script('deploy.sh', 'initial', success=False)
        self.assertFalse(self.data()['public'])
        self.assertTrue((self.root / 'state/pending-release').exists())
        self.assertIn('API_IMAGE=release1\n', (self.root / 'state/applied-release').read_text())
        self.run_script('deploy.sh', 'initial')
        self.assertTrue(self.data()['public'])
        self.assertEqual(self.data()['migrations'], 2)
        self.assertFalse((self.root / 'state/pending-release').exists())
        self.assertEqual((self.root / 'secrets/openai_key').read_bytes(), secret_before)

    def test_pending_release_rejects_changed_target_or_retagged_image(self):
        self.change(fail_upload_at=1)
        self.run_script('deploy.sh', 'initial', success=False)
        self.configure('release2')
        self.run_script('deploy.sh', 'initial', success=False)
        self.configure('release1')
        self.change(image_override='sha256:different')
        self.run_script('deploy.sh', 'initial', success=False)
        self.assertEqual(self.data()['migrations'], 1)
        self.assertFalse(self.data()['public'])

    def test_daily_backup_uses_applied_not_planned_image(self):
        self.run_script('deploy.sh', 'initial')
        self.configure('release2')
        self.run_script('backup.sh')
        self.assertIn('API_IMAGE=release1\n', self.data()['manifests'][-1])
        self.assertNotIn('release2', self.data()['manifests'][-1])

    def test_update_post_migration_backup_failure_preserves_new_applied_release(self):
        self.run_script('deploy.sh', 'initial')
        self.configure('release2')
        self.change(fail_upload_at=7)  # initial three + pre-update three; fail post-migrate upload
        self.run_script('deploy.sh', 'update', success=False)
        self.assertFalse(self.data()['public'])
        self.assertIn('API_IMAGE=release2\n', (self.root / 'state/applied-release').read_text())
        self.assertIn('API_IMAGE=release1\n', self.data()['manifests'][-1])
        self.run_script('backup.sh', success=False)  # pending deployment is not a completed release
        self.run_script('deploy.sh', 'update')
        self.assertIn('API_IMAGE=release2\n', self.data()['manifests'][-1])
        self.assertTrue(self.data()['public'])

    def test_failed_migration_blocks_daily_backup_and_can_resume_same_target(self):
        self.run_script('deploy.sh', 'initial')
        self.configure('release2')
        self.change(fail_migration=True)
        self.run_script('deploy.sh', 'update', success=False)
        self.assertIn('API_IMAGE=release1\n', (self.root / 'state/applied-release').read_text())
        self.run_script('backup.sh', success=False)
        self.run_script('deploy.sh', 'update')
        self.assertIn('API_IMAGE=release2\n', self.data()['manifests'][-1])

    def test_daily_backup_waits_for_a_short_probe(self):
        import time
        self.run_script('deploy.sh', 'initial')
        before = self.data()['upload_attempts']
        with (self.root/'state/release.lock').open('w') as held:
            fcntl.flock(held, fcntl.LOCK_EX)
            proc = subprocess.Popen(['bash', str(self.root/'backup.sh')], env=self.env,
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            for _ in range(100):
                if (self.root/'waiting').exists() or proc.poll() is not None:
                    break
                time.sleep(.02)
        out, err = proc.communicate(timeout=15)
        self.assertTrue((self.root/'waiting').exists())
        self.assertEqual(proc.returncode, 0, out+err)
        self.assertEqual(self.data()['upload_attempts'], before+3)

    def test_existing_untracked_schema_and_concurrent_release_fail_closed(self):
        self.change(schema=1)
        self.run_script('deploy.sh', 'initial', success=False)
        self.run_script('deploy.sh', 'update', success=False)
        self.assertEqual(self.data()['migrations'], 0)
        lock = self.root / 'state/release.lock'
        with lock.open('w') as held:
            fcntl.flock(held, fcntl.LOCK_EX)
            self.run_script('deploy.sh', 'initial', success=False)
            self.run_script('backup.sh', success=False)
        self.assertEqual(self.data()['upload_attempts'], 0)


if __name__ == '__main__':
    unittest.main()
