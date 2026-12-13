#!/usr/bin/env python3
"""Read-only Compose contract check; no containers or provider calls."""
import json
import os
from pathlib import Path
import subprocess

root = Path(__file__).resolve().parent
env = dict(os.environ, API_IMAGE='arran-api:validation',
           POSTGRES_IMAGE='postgres:16', CADDY_IMAGE='caddy:2', DOMAIN='api.arran-test.net')
result = subprocess.run(['docker', 'compose', '-f', str(root / 'compose.yaml'),
                         '--profile', 'maintenance', 'config', '--format', 'json'],
                        env=env, check=True, capture_output=True, text=True)
config = json.loads(result.stdout)
services = config['services']
assert set(services) == {'db', 'migrate', 'api', 'caddy'}
assert all(not services[name].get('ports') for name in ('db', 'api', 'migrate'))
assert {str(port['published']) for port in services['caddy']['ports']} == {'80', '443'}
assert services['api']['image'] == services['migrate']['image'] == 'arran-api:validation'
assert services['api']['environment']['APP_ENVIRONMENT'] == 'production'
assert 'DATABASE_URL' not in services['api']['environment']
assert {s['source'] for s in services['api']['secrets']} == {'runtime_url', 'openai_key'}
assert {s['source'] for s in services['migrate']['secrets']} == {'migration_url'}
assert services['migrate']['command'] == ['migrate']
assert config['networks']['backend']['internal'] is True
assert services['db']['healthcheck']['test'][1].endswith(' -d postgres')
assert set(services['db']['networks']) == {'backend'}
assert services['api']['read_only'] is True
for name, service in services.items():
    public = [v for v in service.get('volumes', []) if v.get('source') == str(root / 'public') or
              v['target'] == '/srv/app-info']
    if name == 'caddy':
        assert len(public) == 1 and public[0]['type'] == 'bind' and public[0]['read_only']
        assert public[0]['source'] == str(root / 'public') and public[0]['target'] == '/srv/app-info'
    else:
        assert not public
    mounts = [v for v in service.get('volumes', []) if v['target'] == '/run/arran-admission']
    if name == 'api':
        assert len(mounts) == 1 and mounts[0]['read_only'] and mounts[0]['source'] == str(root/'run/deletion')
    else:
        assert not mounts
assert services['api']['tmpfs'] == ['/tmp:size=32m,mode=1777']
print('PASS: Compose public ports, role separation, production mode and DB network isolation')
