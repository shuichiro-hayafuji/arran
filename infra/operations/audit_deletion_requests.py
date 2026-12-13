"""Read-only restore check with the operator's AWS CLI session. No cutover."""
import base64
import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile

ID = r'[0-9a-f]{32}'
STAMP = r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z'
RECORD = re.compile(r'([0-9a-f]{64})-' + ID + r'\.json')
PROBE = re.compile('probes/' + ID + r'\.json')


def require(condition):
    if not condition:
        raise ValueError('inconsistent request evidence')


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs))
    return result


def checked(path, directory=False):
    info = path.lstat()
    require(info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == (0o700 if directory else 0o600))
    require(stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode) and info.st_nlink == 1)
    if not directory:
        return json.loads(path.read_text(encoding='utf-8'), object_pairs_hook=unique)


def request(data):
    require(type(data) is dict and set(data) == {'OwnerId', 'RequestedAt'})
    owner, at = data['OwnerId'], data['RequestedAt']
    require(re.fullmatch(ID, owner) and re.fullmatch(STAMP, at))
    datetime.datetime.strptime(at, '%Y-%m-%dT%H:%M:%S.%fZ')
    return owner, at


def local_evidence(root):
    require(root.is_absolute() and root.resolve(strict=True) == root)
    checked(root, True)
    review = checked(root / 'review.json')
    require(set(review) == {'Bucket', 'AccountId', 'LedgerId', 'Position', 'Digest', 'DeletedOwners',
                            'CandidateDatabase', 'CandidateID', 'CandidateOID'})
    require(re.fullmatch('arran_restore_[a-z0-9_]{1,49}', review['CandidateDatabase']))
    require(re.fullmatch(ID, review['CandidateID']))
    require(type(review['CandidateOID']) is int and 1 <= review['CandidateOID'] <= 4294967295)
    bucket, ledger, owners = review['Bucket'], review['LedgerId'], review['DeletedOwners']
    require(re.fullmatch('[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]', bucket) and '..' not in bucket)
    require(re.fullmatch('[0-9]{12}', review['AccountId']) and re.fullmatch(ID, ledger))
    require(type(owners) is list and type(review['Position']) is int and review['Position'] == len(owners))
    require(len(set(owners)) == len(owners))
    digest = hashlib.sha256(('arran-deletions-v1:' + ledger).encode()).hexdigest()
    for index, owner in enumerate(owners, 1):
        require(re.fullmatch(ID, owner))
        digest = hashlib.sha256(f'{digest}:{index}:{owner}'.encode()).hexdigest()
    require(digest == review['Digest'])
    applied = hashlib.sha256(''.join(owners).encode()).hexdigest() if owners else ''

    def snapshot(filename, database, candidate_id, oid):
        data = checked(root / filename)
        require(set(data) == {'Database', 'CandidateID', 'CandidateOID', 'LedgerId', 'AppliedCount',
                              'AppliedDigest', 'Pending'})
        require(data['Database'] == database and data['LedgerId'] == ledger and data['CandidateID'] == candidate_id)
        require(type(data['CandidateOID']) is type(oid) and data['CandidateOID'] == oid)
        require(type(data['AppliedCount']) is int and data['AppliedCount'] == len(owners)
                and data['AppliedDigest'] == applied and type(data['Pending']) is list)
        pending = dict(request(item) for item in data['Pending'])
        require(len(pending) == len(data['Pending']) and pending.keys().isdisjoint(owners))
        return pending

    pending = snapshot('source.json', 'arran', None, None)
    require(snapshot('candidate.json', review['CandidateDatabase'], review['CandidateID'],
                     review['CandidateOID']) == pending)
    directory = root / 'receipts'
    checked(directory, True)
    receipts = {}
    for path in directory.iterdir():
        require(re.fullmatch(r'[0-9a-f]{64}\.json', path.name))
        receipts[path.stem] = checked(path)
    return review, pending, receipts


def aws(operation, review, *args):
    result = subprocess.run(['aws', 's3api', operation, '--bucket', review['Bucket'],
                             '--expected-bucket-owner', review['AccountId'], '--region', 'ap-northeast-1',
                             '--output', 'json', '--no-cli-pager', '--no-cli-auto-prompt', *args],
                            env=dict(os.environ, AWS_IGNORE_CONFIGURED_ENDPOINT_URLS='true'),
                            stdin=subprocess.DEVNULL, capture_output=True, check=True, timeout=60)
    return json.loads(result.stdout.decode('utf-8'), object_pairs_hook=unique)


def inventory(review, prefix):
    versions = {}
    markers = []
    while True:
        page = aws('list-object-versions', review, '--prefix', prefix, '--no-paginate', *markers)
        require(page['Name'] == review['Bucket'] and page['Prefix'] == prefix)
        require(page.get('DeleteMarkers', []) == [] and page.get('CommonPrefixes', []) == [])
        entries = page.get('Versions', [])
        require(type(entries) is list and type(page['IsTruncated']) is bool)
        for item in entries:
            key, version = item['Key'], item['VersionId']
            require(key.startswith(prefix) and key not in versions and item['IsLatest'] is True)
            require(re.fullmatch(r'[A-Za-z0-9._+/=-]{1,1024}', version) and version != 'null')
            name = key[len(prefix):]
            require(type(item['Size']) is int and (item['Size'] == 2 if PROBE.fullmatch(name)
                    else RECORD.fullmatch(name) and 0 < item['Size'] < 256))
            versions[key] = item
        if not page['IsTruncated']:
            require('NextKeyMarker' not in page and 'NextVersionIdMarker' not in page)
            return versions
        require(entries and page['NextKeyMarker'] == entries[-1]['Key'] and
                page['NextVersionIdMarker'] == entries[-1]['VersionId'])
        markers = ['--key-marker', page['NextKeyMarker'], '--version-id-marker=' + page['NextVersionIdMarker']]


def snapshot_identity(root):
    # Also reject a file replaced and restored while remote reads were in progress.
    result = []
    for path in (root, root / 'review.json', root / 'source.json', root / 'candidate.json'):
        info = path.lstat()
        result.append((info.st_dev, info.st_ino, info.st_ctime_ns, info.st_mtime_ns))
    return result


def audit(root):
    identity = snapshot_identity(root)
    review, pending, receipts = local_evidence(root)
    prefix = 'deletion-head/' + review['LedgerId'] + '/requests/'
    versions = inventory(review, prefix)
    matched = set()
    preserved = {}
    with tempfile.TemporaryDirectory() as tmp:
        for key, item in versions.items():
            version = item['VersionId']
            target = Path(tmp) / 'body'
            meta = aws('get-object', review, '--key', key, '--version-id=' + version,
                       '--checksum-mode', 'ENABLED', str(target))
            body = target.read_bytes()
            target.unlink()
            digest = hashlib.sha256(body)
            checksum = base64.b64encode(digest.digest()).decode('ascii')
            require(meta['VersionId'] == version and meta['ChecksumSHA256'] == checksum
                    and meta['ServerSideEncryption'] == 'AES256' and len(body) == meta['ContentLength'] == item['Size'])
            name = key[len(prefix):]
            if PROBE.fullmatch(name):
                require(body == b'{}')
                continue
            require(digest.hexdigest() == RECORD.fullmatch(name).group(1))
            owner, at = request(json.loads(body.decode('ascii'), object_pairs_hook=unique))
            require(body == json.dumps(dict(OwnerId=owner, RequestedAt=at), separators=(',', ':')).encode('ascii'))
            require(preserved.setdefault(owner, at) == at)
            # Retries after a lost response have different keys but the same
            # body. One exact local acknowledgement must exist per body.
            if receipts.get(digest.hexdigest()) == dict(Bucket=review['Bucket'], Key=key,
                                                        VersionId=version, ChecksumSHA256=checksum):
                matched.add(digest.hexdigest())
    require(matched == receipts.keys() and len(matched) == len(preserved))
    require(preserved.keys() == pending.keys() | set(review['DeletedOwners']))
    require(all(preserved[owner] == at for owner, at in pending.items()))
    require(inventory(review, prefix) == versions)
    require(local_evidence(root) == (review, pending, receipts))
    require(snapshot_identity(root) == identity)
    return len(versions), len(pending), review['Position']


def main(args):
    try:
        require(len(args) == 1)
        versions, pending, deleted = audit(Path(args[0]))
    except Exception:
        print('Request audit failed. Keep the restore isolated.', file=sys.stderr)
        return 1
    print(f'Request evidence matched: versions={versions} pending={pending} deleted={deleted}. No cutover.')
    return 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
