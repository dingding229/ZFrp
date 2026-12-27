"""Verify that the agent downloaded by the install script really enrolls."""
import json
from pathlib import Path
from agents import login, nodes
from restore_probe import wait

c = login()
node = wait('installed agent online', lambda: (v if (v := nodes(c)).get('frpc1', {}).get('online') else None), 180)['frpc1']
identity = json.loads(Path('/work/installed-agent/identity.json').read_text())
assert identity['node_id'] == node['id']
assert Path('/work/install/usr/local/bin/zfrp').is_file()
print('PASS: script-installed agent enrolled using its persisted identity', flush=True)
