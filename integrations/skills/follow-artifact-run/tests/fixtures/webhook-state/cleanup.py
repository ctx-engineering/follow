"""Clean only this attempt's isolated service/state after observations are retained."""
import argparse
import http.client
import json
import socket
import time
from pathlib import Path
from urllib.parse import urlsplit

p = argparse.ArgumentParser()
p.add_argument('--state', type=Path, required=True)
p.add_argument('--run-id', required=True)
a = p.parse_args()
ready = json.loads((a.state / 'ready.json').read_text())
if ready['run_id'] != a.run_id:
    raise RuntimeError('ownership mismatch')
u = urlsplit(ready['url'])
if u.hostname != '127.0.0.1':
    raise RuntimeError('example cleanup requires owned loopback service')
allowed = {'ready.json', 'events.sqlite', 'cache.json'}
if any(f.name not in allowed or f.is_symlink() or not f.is_file() for f in a.state.iterdir()):
    raise RuntimeError('unexpected state; refusing cleanup')
conn = http.client.HTTPConnection(u.hostname, u.port, timeout=3)
try:
    conn.request('POST', '/shutdown', json.dumps({'run_id': a.run_id}), {'Content-Type': 'application/json'})
    resp = conn.getresponse()
    if resp.status != 200 or json.loads(resp.read(1024)) != {'shutdown': 'requested'}:
        raise RuntimeError('shutdown was not acknowledged')
finally:
    conn.close()
deadline = time.monotonic() + 3
while True:
    try:
        with socket.create_connection((u.hostname, u.port), timeout=.2):
            pass
    except OSError:
        break
    if time.monotonic() > deadline:
        raise RuntimeError('listener still open')
    time.sleep(.05)
for f in a.state.iterdir():
    if f.name not in allowed or f.is_symlink() or not f.is_file():
        raise RuntimeError('state changed during cleanup')
    f.unlink()
a.state.rmdir()
print(json.dumps({'observation': 'cleanup', 'state_removed': True, 'listener_closed': True, 'run_id': a.run_id}), flush=True)
