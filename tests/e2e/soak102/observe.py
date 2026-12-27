#!/usr/bin/env python3
"""Read-only command lifecycle evidence for the isolated running fixture."""
import json, sqlite3, subprocess, sys, time
from pathlib import Path

work = Path(sys.argv[1]).resolve()
if (work / '.owner').read_text().strip() != 'zfrp-t3-s102-v1': raise SystemExit('ownership mismatch')
result = subprocess.run(['docker', 'volume', 'inspect', '-f', '{{.Mountpoint}}', 'zfrp-t3-s102-panel-data'], capture_output=True, text=True, timeout=15, check=True)
db = Path(result.stdout.strip()) / 'zfrp.db'
last = None
with (work / 'commands.jsonl').open('a', buffering=1) as out:
    while not (work / 'result.json').exists() and not (work / 'failure.json').exists():
        try:
            with sqlite3.connect('file:' + str(db) + '?mode=ro', uri=True, timeout=2) as conn:
                rows = conn.execute("""SELECT n.name, c.instance_id, c.type, c.status, c.created_at, c.sent_at, c.finished_at
                    FROM node_commands c JOIN nodes n ON n.id=c.node_id
                    WHERE n.name LIKE 'temp-%' ORDER BY c.rowid""").fetchall()
            if rows != last:
                out.write(json.dumps({'at': time.time(), 'commands': rows}, separators=(',', ':')) + '\n')
                last = rows
        except sqlite3.Error as e:
            out.write(json.dumps({'at': time.time(), 'observer_error': type(e).__name__}) + '\n')
        time.sleep(1)
