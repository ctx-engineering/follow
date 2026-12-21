"""One bounded webhook request through the explicitly selected Follow proxy."""
import argparse
import http.client
import json
from pathlib import Path
from urllib.parse import urlsplit

p = argparse.ArgumentParser()
p.add_argument('--state', type=Path, required=True)
p.add_argument('--proxy-ready', type=Path, required=True)
p.add_argument('--event-id', required=True)
p.add_argument('--message', required=True)
a = p.parse_args()
ready = json.loads((a.state / 'ready.json').read_text())
proxy = json.loads(a.proxy_ready.read_text())
assert urlsplit(ready['url']).hostname == '127.0.0.1'
assert proxy['listen'].startswith('127.0.0.1:')
conn = http.client.HTTPConnection(proxy['listen'], timeout=3)
try:
    conn.request('POST', ready['url'] + '/events', json.dumps({'event_id': a.event_id, 'message': a.message}), {'Content-Type': 'application/json'})
    response = conn.getresponse()
    body = response.read(4097)
    if len(body) > 4096:
        raise RuntimeError('response exceeded example bound')
    result = {'observation': 'webhook-response', 'status': response.status, 'body': json.loads(body)}
    print(json.dumps(result, sort_keys=True), flush=True)
    raise SystemExit(0 if response.status == 202 else 1)
finally:
    conn.close()
