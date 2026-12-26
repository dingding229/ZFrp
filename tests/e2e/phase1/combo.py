"""Assert a real restart command's journal and panel result across a fault."""
import json
import sqlite3
import sys
import time
from pathlib import Path
from agents import login, nodes
from auth import expect

work = Path('/work')
c = login()
action = sys.argv[1]

def wait(label, check, seconds=180):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if check(): return
        time.sleep(1)
    raise AssertionError(label + ' timed out')

def info(i): return expect(c, 'GET', '/instances/' + i, 200)

def synced(i):
    x = info(i)
    return x['state'] == 'running' and x['sync']['status'] == 'synced'

if action == 'setup':
    n = nodes(c)
    server = expect(c, 'POST', '/frps', 201, {'node_id': n['frps1']['id'], 'name': 'combo-s', 'public_host': 'frps1', 'bind_addr': '0.0.0.0', 'bind_port': 17000, 'frp_version': '0.72.1'})
    client = expect(c, 'POST', '/frpc', 201, {'node_id': n['frpc1']['id'], 'frps_id': server['id'], 'name': 'combo-c', 'frp_version': '0.72.1'})
    for i in (server['id'], client['id']): wait('initial sync', lambda: synced(i), 240)
    (work / 'combo.json').write_text(json.dumps({'client': client['id']}))
elif action == 'trigger':
    i = json.loads((work / 'combo.json').read_text())['client']
    (work / 'hold').write_text('1')
    expect(c, 'POST', '/instances/' + i + '/control', 202, {'action': 'restart'})
    wait('intercepted result', lambda: (work / 'held.json').exists())
    cid = json.loads((work / 'held.json').read_text())['command_id']
    journal = json.loads(Path('/agent-frpc1/commands.json').read_text())
    entries = [x for x in journal if x['id'] == cid]
    assert len(entries) == 1 and entries[0]['result'].get('error') is None
    with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
        command = db.execute('SELECT type,status FROM node_commands WHERE id=?', (cid,)).fetchone()
    assert command == ('instance.control', 'sent'), 'intercepted result did not belong to an outstanding control command'
    print('PASS: agent journaled one successful control result while panel still awaits it')
elif action == 'finish':
    cid = json.loads((work / 'held.json').read_text())['command_id']
    def complete():
        with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
            row = db.execute('SELECT status FROM node_commands WHERE id=?', (cid,)).fetchone()
        return row is not None and row[0] == 'succeeded'
    wait('panel command result', complete)
    journal = json.loads(Path('/agent-frpc1/commands.json').read_text())
    assert sum(x['id'] == cid for x in journal) == 1
    # Give any unintended replay time to execute before the host compares PIDs.
    time.sleep(10)
    print('PASS: panel received the original command result after restart and reconnect')
else:
    raise SystemExit('unknown action')
