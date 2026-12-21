"""Tiny isolated example application, not a Follow adapter or scenario runner."""
import argparse
import json
import os
import sqlite3
import time
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

p = argparse.ArgumentParser()
p.add_argument('--state', type=Path, required=True)
p.add_argument('--run-id', required=True)
p.add_argument('--omit-cache', action='store_true')
a = p.parse_args()
a.state.mkdir(mode=0o700, parents=False, exist_ok=False)
db = sqlite3.connect(a.state / 'events.sqlite')
db.execute('create table events (event_id text primary key, message text not null)')
db.commit()
stop = False
requests = 0

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, obj):
        data = json.dumps(obj, sort_keys=True).encode()
        self.send_response(status)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        global stop, requests
        self.connection.settimeout(2)
        size = int(self.headers.get('Content-Length', '0'))
        if not 0 < size <= 1024:
            self.reply(400, {'error': 'bounded JSON body required'})
            return
        try:
            body = json.loads(self.rfile.read(size))
        except (ValueError, TimeoutError):
            self.reply(400, {'error': 'invalid body'})
            return
        if self.path == '/shutdown' and body == {'run_id': a.run_id}:
            stop = True
            self.reply(200, {'shutdown': 'requested'})
            return
        if self.path != '/events':
            self.reply(404, {'error': 'unknown route'})
            return
        requests += 1
        if requests > 4:
            self.reply(429, {'error': 'example request limit'})
            return
        if not isinstance(body, dict) or set(body) != {'event_id', 'message'} or not all(isinstance(v, str) and 0 < len(v) <= 128 for v in body.values()):
            self.reply(400, {'error': 'invalid event'})
            return
        try:
            db.execute('insert into events values (?, ?)', (body['event_id'], body['message']))
            db.commit()
        except sqlite3.IntegrityError:
            self.reply(409, {'error': 'duplicate event'})
            return
        if not a.omit_cache:
            (a.state / 'cache.json').write_text(json.dumps({'event_id': body['event_id'], 'status': 'accepted'}))
        print(json.dumps({'event': 'accepted', 'event_id': body['event_id'], 'run_id': a.run_id}), flush=True)
        self.reply(202, {'accepted': body['event_id']})

class BoundedServer(HTTPServer):
    def get_request(self):
        connection, address = super().get_request()
        connection.settimeout(2)
        return connection, address

server = BoundedServer(('127.0.0.1', 0), Handler)
server.timeout = .2
ready = {'run_id': a.run_id, 'url': 'http://127.0.0.1:' + str(server.server_port), 'pid': os.getpid()}
(a.state / 'ready.json').write_text(json.dumps(ready))
print(json.dumps({'event': 'ready', **ready}), flush=True)
deadline = time.monotonic() + 90
try:
    while not stop and time.monotonic() < deadline:
        server.handle_request()
finally:
    server.server_close()
    db.close()
    print(json.dumps({'event': 'stopped', 'requested': stop}), flush=True)
