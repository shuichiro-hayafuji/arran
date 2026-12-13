"""Host-only production deletion adapter. Never log provider/driver responses."""
import datetime as dt
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import tempfile

TABLE = 'arran-production-deletion-journal'
BINDING = Path('secrets/deletion-binding.json')
PROVIDER = Path('secrets/deletion-credentials')
CLI = Path('account-deletion')
CHECKPOINT = Path('state/deletion-head.json')
UTC = dt.timezone.utc


def require(ok):
    if not ok:
        raise ValueError('unverified deletion maintenance state')


def secure(path, mode):
    info = path.lstat()
    require(info.st_uid == 0 and stat.S_IMODE(info.st_mode) == mode and
            (stat.S_ISDIR(info.st_mode) if path in (BINDING.parent, CHECKPOINT.parent)
             else stat.S_ISREG(info.st_mode)))


def call(args, env=None, timeout=15):
    return subprocess.run(args, capture_output=True, check=True, text=True,
                          stdin=subprocess.DEVNULL, timeout=timeout, env=env).stdout


def credentials():
    return provider_credentials(PROVIDER)


def provider_credentials(provider):
    secure(provider, 0o700)
    auth = json.loads(call([str(provider)]))
    require(auth['Version'] == 1)
    for field in ('AccessKeyId', 'SecretAccessKey', 'SessionToken'):
        require(isinstance(auth[field], str) and auth[field].strip())
    expiry = dt.datetime.fromisoformat(auth['Expiration'].replace('Z', '+00:00'))
    require(dt.timedelta(minutes=12) < expiry - dt.datetime.now(UTC) <= dt.timedelta(minutes=15))
    # No profile fallback, custom endpoint, ambient login or persistent session.
    return dict(PATH=os.environ['PATH'], AWS_REGION='ap-northeast-1', AWS_PAGER='',
                AWS_EC2_METADATA_DISABLED='true', AWS_CONFIG_FILE='/dev/null',
                AWS_SHARED_CREDENTIALS_FILE='/dev/null', AWS_ACCESS_KEY_ID=auth['AccessKeyId'],
                AWS_SECRET_ACCESS_KEY=auth['SecretAccessKey'], AWS_SESSION_TOKEN=auth['SessionToken'],
                AWS_CREDENTIAL_EXPIRATION=expiry.isoformat())


def verify_head(binding, head):
    lid = binding['LedgerId']
    count, digest = head['position']['N'], head['digest']['S']
    require(re.fullmatch('0|[1-9][0-9]{0,18}', count) and re.fullmatch('[0-9a-f]{64}', digest))
    require(head == dict(pk={'S': 'records#' + lid}, sk={'S': 'head'},
                         position={'N': count}, digest={'S': digest}))
    if count == '0':
        require(digest == hashlib.sha256(('arran-deletions-v1:' + lid).encode()).hexdigest())
    return int(count), digest


def get_head(binding, env):
    def query(op, **params):
        return json.loads(call(['aws', 'dynamodb', op, '--output', 'json', '--no-paginate',
                                '--cli-input-json', json.dumps(dict(TableName=TABLE, **params))], env) or '{}')
    table = query('describe-table')['Table']
    require(table['TableId'] == binding['TableId'] and table['TableArn'] == binding['JournalTableArn']
            and table['DeletionProtectionEnabled'] is True and table['TableStatus'] == 'ACTIVE'
            and table['BillingModeSummary']['BillingMode'] == 'PAY_PER_REQUEST' and not table.get('Replicas'))
    recovery = query('describe-continuous-backups')['ContinuousBackupsDescription']
    require(recovery['PointInTimeRecoveryDescription']['PointInTimeRecoveryStatus'] == 'ENABLED')
    lid = binding['LedgerId']
    require('Item' not in query('get-item', ConsistentRead=True,
                                Key=dict(pk={'S': 'lock#' + lid}, sk={'S': 'lock'})))
    result = query('query', ConsistentRead=True, KeyConditionExpression='pk=:p AND sk=:s',
                   ExpressionAttributeValues={':p': {'S': 'records#' + lid}, ':s': {'S': 'head'}})
    require(result['Count'] == 1 and len(result['Items']) == 1 and not result.get('LastEvaluatedKey'))
    head = result['Items'][0]
    verify_head(binding, head)
    return head


def publish(binding, head, env):
    count, _ = verify_head(binding, head)
    now = dt.datetime.now(UTC).strftime('%Y-%m-%dT%H:%M:%SZ')
    data = dict(VerifiedUTC=now, TableId=binding['TableId'], Head=head)
    key = f"deletion-head/{binding['LedgerId']}/{count:020d}-{secrets.token_hex(16)}.json"
    # Persist a new immutable key before replacing the independent local copy.
    with tempfile.NamedTemporaryFile(mode='w', dir=CHECKPOINT.parent, delete=False) as f:
        json.dump(data, f)
        f.flush()
        os.fsync(f.fileno())
    result = json.loads(call(['aws', 's3api', 'put-object', '--bucket', os.environ['BACKUP_BUCKET'],
                              '--key', key, '--body', f.name, '--server-side-encryption', 'AES256',
                              '--if-none-match', '*', '--output', 'json'], env))
    require(result['ServerSideEncryption'] == 'AES256' and result['VersionId'] not in ('', 'null', None))
    os.replace(f.name, CHECKPOINT)
    fd = os.open(CHECKPOINT.parent, os.O_DIRECTORY | os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def authorize_recovery(binding, saved, head):
    # Not generated from DynamoDB. A root operator must independently verify
    # this specific incident, the prior checkpoint and all intervening entries.
    marker = Path('state/deletion-blocked')
    approval = Path('state/deletion-recovery.json')
    secure(marker, 0o600)
    secure(approval, 0o600)
    incident, identity = marker.read_text().splitlines()
    api = identity.split()[2]
    require(re.fullmatch('[a-f0-9]{32}', incident) and re.fullmatch('[a-f0-9]{12,64}', api))
    fmt = ('{{.State.Status}} {{.State.Running}} {{.State.Pid}} '
           '{{.State.ExitCode}} {{.State.OOMKilled}} {{.State.FinishedAt}}')
    stopped = call(['docker', 'inspect', '--format', fmt, api]).strip()
    require(re.fullmatch(r'exited false 0 [0-9]+ (true|false) [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+Z', stopped))
    expected = dict(Incident=incident, TableId=binding['TableId'], PriorHead=saved['Head'], Head=head,
                    StoppedAPI=stopped, ExternalWork='independently-reconciled')
    require(json.loads(approval.read_text()) == expected)
    prior, digest = verify_head(binding, saved['Head'])
    count, _ = verify_head(binding, head)
    require(count >= prior)
    # A failed job also consumes the approval. Do not retry automatically.
    os.rename(approval, marker.with_name(f'deletion-approved-{incident}-{secrets.token_hex(16)}.json'))
    fd = os.open(marker.parent, os.O_DIRECTORY | os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
    return {'ARRAN_DELETION_PRIOR_COUNT': str(prior), 'ARRAN_DELETION_PRIOR_DIGEST': digest}


def execute(mode, database, address):
    require(os.geteuid() == 0 and Path.cwd() == Path('/opt/arran'))
    for p, mode_bits in ((BINDING.parent, 0o700), (CHECKPOINT.parent, 0o700),
                         (BINDING, 0o600), (CHECKPOINT, 0o600), (CLI, 0o700)):
        secure(p, mode_bits)
    binding = json.loads(BINDING.read_text())
    saved = json.loads(CHECKPOINT.read_text())
    arn = re.fullmatch('arn:aws:dynamodb:ap-northeast-1:([0-9]{12}):table/' + TABLE, binding['JournalTableArn'])
    require(arn and re.fullmatch('[0-9a-f]{32}', binding['LedgerId']) and binding['TableId']
            and saved['TableId'] == binding['TableId'])
    env = credentials()
    # Operator-owned sibling; -I suppresses Python's automatic script search.
    if mode in ('preserve', 'batch', 'recover'):
        sys.path.insert(0, str(Path(__file__).resolve().parent))
        import deletion_admission
        require(database == 'arran')
        if mode == 'preserve':
            deletion_admission.preserve(binding['LedgerId'], env, 'repair')
            return
    head = get_head(binding, env)
    prior = {}
    if mode == 'recover':
        require(database == 'arran')
        prior = authorize_recovery(binding, saved, head)
    else:
        require(head == saved['Head'])
    count, digest = verify_head(binding, head)
    if mode in ('batch', 'recover'):
        # An in-flight request can commit during the initial drain. A manual
        # recovery may seal it only after authorization on this same DB.
        prior['ARRAN_DELETION_SEALED_REQUESTS'] = deletion_admission.preserve(
            binding['LedgerId'], env, 'recover' if mode == 'recover' else 'verify')
    if mode != 'probe':
        require(ipaddress.IPv4Address(address).is_private)
        token = ''
        if mode == 'replay':
            token = os.environ['ARRAN_DELETION_RESTORE_TOKEN']
            require(re.fullmatch('arran_restore_[a-z0-9_]{1,49}', database) and re.fullmatch('[0-9a-f]{32}', token))
        else:
            require(mode in ('batch', 'recover') and database == 'arran')
        password = Path('secrets/migration_password').read_text().strip()
        require(re.fullmatch('[a-f0-9]{64}', password))
        job = dict(env, **prior, ARRAN_DELETION_AWS_ACCOUNT=arn.group(1), ARRAN_DELETION_TABLE_ID=binding['TableId'],
                   ARRAN_DELETION_LEDGER_ID=binding['LedgerId'], ARRAN_DELETION_JOURNAL_URL='dynamodb',
                   ARRAN_DELETION_EXPECTED_HEAD=digest, ARRAN_DELETION_RESTORE_TOKEN=token,
                   ARRAN_DELETION_DATABASE_URL=f'postgres://arran_migrator:{password}@{address}:5432/{database}?sslmode=disable')
        result = call(['./account-deletion', mode, database], job, timeout=620)
        updated = get_head(binding, env)
        total, verified = verify_head(binding, updated)
        require(result.splitlines()[0] == f'head {total} {verified}' and total >= count)
        if mode != 'batch':
            require(updated == head)
        if mode != 'replay':
            publish(binding, updated, env)
        count = total
    print(binding['LedgerId'], count)


if __name__ == '__main__':
    try:
        execute(*sys.argv[1:])
    except Exception:
        sys.exit('Deletion verification failed. Inspect credentials, binding, journal and database before retry.')
