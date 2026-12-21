"""Read actual example state; emit observations, not an overall test verdict."""
import argparse
import json
import sqlite3
from pathlib import Path

p = argparse.ArgumentParser()
p.add_argument('--state', type=Path, required=True)
p.add_argument('--kind', choices=['database', 'cache'], required=True)
a = p.parse_args()
if a.kind == 'database':
    with sqlite3.connect((a.state / 'events.sqlite').resolve().as_uri() + '?mode=ro', uri=True) as db:
        total = db.execute('select count(*) from events').fetchone()[0]
        rows = [dict(zip(('event_id', 'message'), row)) for row in db.execute('select event_id,message from events order by event_id limit 8')]
    result = {'observation': 'database', 'total_rows': total, 'rows': rows, 'truncated': total > 8}
else:
    cache = a.state / 'cache.json'
    result = {'observation': 'cache', 'present': cache.exists(), 'value': json.loads(cache.read_text()) if cache.exists() else None}
print(json.dumps(result, sort_keys=True), flush=True)
