"""Host-side, append-only preservation of *committed* explicit deletion requests."""
import base64
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import socket
import stat
import struct
import subprocess
import sys
import tempfile

if not __package__:
    # Invoked with -I: import only from the operator-owned release directory.
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    import deletion_job as job
else:
    from . import deletion_job as job

REQUEST = re.compile(r'([1-9][0-9]{0,18}) ([0-9a-f]{32}) ([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z)')
DIRECTORY = Path('state/deletion-receipts')
ADMISSION_PROVIDER = Path('secrets/admission-credentials')


def pending(ledger, user=None):
    rows, inactive = _pending_rows(ledger, user)
    job.require(not inactive)
    return rows


def _pending_rows(ledger, user=None):
    # Never accept operator credentials, a DB address, SQL or S3 paths from
    # the caller. Even a forged request cannot create a DB row here.
    query = """BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL statement_timeout = '3s';
SELECT ledger_id FROM account_deletion_binding WHERE singleton;
SELECT u.is_active, w.user_id, u.evidence_owner_id,
       to_char(w.requested_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
FROM withdrawal_requests w JOIN users u ON u.id=w.user_id
WHERE w.deletion_requested AND w.completed_at IS NULL"""
    if user is not None:
        job.require(re.fullmatch('[1-9][0-9]{0,18}', user) and int(user) < 2**63)
        query += ' AND w.user_id=' + user
    query += ' ORDER BY u.evidence_owner_id COLLATE "C"; COMMIT;'
    result = subprocess.run(['docker', 'exec', '-i', 'arran-production-db-1', 'psql',
                             '-XAtq', '-F', ' ', '-v', 'ON_ERROR_STOP=1', '-U', 'arran_migrator', '-d', 'arran'],
                            input=query, capture_output=True, text=True, timeout=6, check=True)
    lines = result.stdout.splitlines()
    job.require(lines and lines[0] == ledger)
    rows = []
    inactive = False
    for line in lines[1:]:
        # Match the Go batch set. Never silently omit an inactive owner
        # until after API shutdown, when recovery would see the same gap.
        active, _, request = line.partition(' ')
        match = REQUEST.fullmatch(request)
        job.require(match and active in ('t', 'f'))
        if active == 'f':
            inactive = True
        else:
            rows.append(match.groups())
    return rows, inactive


def put_verified(env, bucket, key, body, checksum):
    with tempfile.NamedTemporaryFile() as payload:
        payload.write(body)
        payload.flush()
        result = json.loads(job.call(['aws', 's3api', 'put-object', '--bucket', bucket,
                                      '--key', key, '--body', payload.name, '--server-side-encryption', 'AES256',
                                      '--checksum-sha256', checksum, '--if-none-match', '*', '--output', 'json'],
                                     env, timeout=8))
    job.require(result['ServerSideEncryption'] == 'AES256' and result['ChecksumSHA256'] == checksum and
                isinstance(result['VersionId'], str) and result['VersionId'] not in ('', 'null'))
    return result


def probe_write(ledger, env):
    body = b'{}'
    checksum = base64.b64encode(hashlib.sha256(body).digest()).decode('ascii')
    key = f'deletion-head/{ledger}/requests/probes/{secrets.token_hex(16)}.json'
    put_verified(env, os.environ['BACKUP_BUCKET'], key, body, checksum)


def receipt(ledger, owner, at, env, create):
    bucket = os.environ['BACKUP_BUCKET']
    body = json.dumps(dict(OwnerId=owner, RequestedAt=at), separators=(',', ':')).encode('ascii')
    digest = hashlib.sha256(body)
    checksum = base64.b64encode(digest.digest()).decode('ascii')
    prefix = f'deletion-head/{ledger}/requests/{digest.hexdigest()}-'
    path = DIRECTORY / (digest.hexdigest() + '.json')
    if path.exists() or path.is_symlink():
        job.secure(path, 0o600)
        saved = json.loads(path.read_text())
        job.require(saved['Bucket'] == bucket and saved['ChecksumSHA256'] == checksum and
                    re.fullmatch(re.escape(prefix) + r'[0-9a-f]{32}\.json', saved['Key']) and
                    isinstance(saved['VersionId'], str) and saved['VersionId'] not in ('', 'null'))
        return False
    job.require(create)
    # A lost response can leave one extra immutable receipt. The normalized
    # body hash, not the random upload suffix, identifies the request.
    key = prefix + secrets.token_hex(16) + '.json'
    result = put_verified(env, bucket, key, body, checksum)
    with tempfile.NamedTemporaryFile(mode='w', dir=DIRECTORY, delete=False) as tmp:
        json.dump(dict(Bucket=bucket, Key=key, VersionId=result['VersionId'], ChecksumSHA256=checksum), tmp)
        tmp.flush()
        os.fsync(tmp.fileno())
    os.replace(tmp.name, path)
    return True


def secure_directory():
    DIRECTORY.mkdir(mode=0o700, exist_ok=True)
    info = DIRECTORY.lstat()
    job.require(stat.S_ISDIR(info.st_mode) and info.st_uid == 0 and stat.S_IMODE(info.st_mode) == 0o700)


def preserve(ledger, env, mode, request=None):
    job.require(mode in ('confirm', 'repair', 'recover', 'verify') and (mode == 'confirm') == (request is not None))
    secure_directory()
    fd = os.open(DIRECTORY, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # Only the online sweeper may finish preserving unrelated requests
        # before failing closed. Recovery must validate the entire set first.
        inactive = False
        if mode == 'repair':
            rows, inactive = _pending_rows(ledger)
        else:
            rows = pending(ledger, request[0] if request is not None else None)
        if mode == 'confirm':
            job.require(request and rows == [request])
        h = hashlib.sha256()
        writes = 0
        for _, owner, at in rows:
            if receipt(ledger, owner, at, env, mode != 'verify' and writes < 2):
                os.fsync(fd)
                writes += 1
            h.update(f'{owner} {at}\n'.encode('ascii'))
        job.require(not inactive)
        return h.hexdigest()
    finally:
        os.close(fd)


def handle(command):
    match = REQUEST.fullmatch(command.removeprefix('SEAL '))
    job.require(command in ('READY', 'PREPARE') or (command.startswith('SEAL ') and match))
    for path in (job.CHECKPOINT.parent, job.BINDING.parent):
        job.secure(path, 0o700)
    job.secure(job.BINDING, 0o600)
    # Hold across DB read and upload. After writing the interlock the
    # maintenance job drains all admitted connections before DB isolation.
    with open('state/admission.lock', 'a') as lock:
        fcntl.flock(lock, fcntl.LOCK_SH | fcntl.LOCK_NB)
        confirm(command, match)


def confirm(command, match):
    for marker in ('pending-release', 'restore-cutover-blocked', 'deletion-blocked'):
        job.require(not os.path.lexists(Path('state') / marker))
    binding = json.loads(job.BINDING.read_text())
    ledger = binding['LedgerId']
    job.require(re.fullmatch('[0-9a-f]{32}', ledger))
    env = job.provider_credentials(ADMISSION_PROVIDER)
    if command == 'READY':
        # Reject new requests if a fresh role cannot be obtained. The shorter
        # DB heartbeat separately requires the journal probe to have passed.
        return
    if command == 'PREPARE':
        probe_write(ledger, env)
        return
    preserve(ledger, env, 'confirm', match.groups())


def serve(conn):
    conn.settimeout(2)
    _, uid, _ = struct.unpack('3i', conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    job.require(uid == 10001)
    with conn.makefile('rb') as stream:
        data = stream.read(130)
    job.require(len(data) <= 129 and data.endswith(b'\n'))
    handle(data[:-1].decode('ascii'))
    conn.sendall(b'OK\n')


if __name__ == '__main__':
    try:
        job.require(os.geteuid() == 0 and Path.cwd() == Path('/opt/arran') and len(sys.argv) == 1)
        with socket.socket(fileno=0) as conn:
            serve(conn)
    except Exception:
        sys.exit('Deletion request preservation unconfirmed.')
