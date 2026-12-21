"""Embedded Follow adapter for pinned mitmproxy 12.3.0; no product-specific rules."""
import asyncio
import base64
import json
import hashlib
import os
import time
from pathlib import Path
from urllib.parse import urlsplit, urlunsplit, unquote_plus
from mitmproxy import ctx, http


def canonical_url(raw):
    u = urlsplit(raw)
    host, port = u.hostname.lower(), u.port
    if (u.scheme == "http" and port == 80) or (u.scheme == "https" and port == 443):
        port = None
    if ":" in host:
        host = f"[{host}]"
    if port is not None:
        host += f":{port}"
    return urlunsplit((u.scheme, host, u.path or "/", u.query, ""))


def request_url(request):
    """Prefer the Host header over the transparent-mode destination IP."""
    try:
        return request.pretty_url
    except Exception:
        return request.url


class Capture:
    def __init__(self):
        os.umask(0o077)
        self.root = Path(os.environ["FOLLOW_NETWORK_DIR"])
        self.config = json.loads((self.root / "config.json").read_text())
        self.events = open(self.root / "events.jsonl", "xb", buffering=0)
        self.seq = 0
        self.size = 0
        self.failed = False
        self.recording = True
        self.closed = False
        self.active = {}
        self.freeze_lock = asyncio.Lock()
        self.pending = {}
        self.replay_position = 0
        self.connections = set()
        self.deadlines = {}
        self.emit("capture-started")

    def emit(self, kind, **fields):
        if self.failed or self.closed:
            return False
        item = dict(schema=1, seq=self.seq + 1, time=time.time(), kind=kind, **fields)
        data = (json.dumps(item, separators=(",", ":"), ensure_ascii=True) + "\n").encode()
        if self.size + len(data) > self.config["max_bytes"] - 4096 and kind != "capture-ended":
            self.failed = True
            # Reserved space records quota failure if storage still responds.
            try:
                gap = dict(schema=1, seq=self.seq + 1, time=time.time(), kind="gap", error="evidence byte limit reached")
                self.events.write((json.dumps(gap) + "\n").encode())
                os.fsync(self.events.fileno())
            finally:
                ctx.master.shutdown()
            return False
        try:
            n = self.events.write(data)
            if n != len(data):
                raise OSError("short evidence write")
            os.fsync(self.events.fileno())
        except OSError:
            self.failed = True
            ctx.master.shutdown()
            return False
        self.seq += 1
        self.size += len(data)
        return True

    async def control(self, reader, writer):
        try:
            request = json.loads(await asyncio.wait_for(reader.readline(), 2))
            if request.get("action") != "freeze":
                raise ValueError("unknown action")
            async with self.freeze_lock:
                if not self.closed:
                    self.recording = False
                    deadline = time.monotonic() + 5
                    while self.pending and time.monotonic() < deadline:
                        await asyncio.sleep(.02)
                    if self.pending:
                        self.emit("gap", error="capture stopped with unresolved exchanges; routing continues")
                    self.emit("capture-ended", pending=len(self.pending))
                    self.closed = True
                    self.events.close()
                    marker = Path(self.config["runtime"]) / "frozen.json"
                    marker.write_text(json.dumps({"frozen": True}))
            writer.write(b'{"frozen":true}\n')
            await writer.drain()
        except Exception:
            pass
        finally:
            writer.close()

    async def running(self):
        if self.config.get("runtime"):
            self.control_server = await asyncio.start_unix_server(self.control, path=str(Path(self.config["runtime"]) / "adapter.sock"), limit=1024)

        # Proxyserver launches listeners asynchronously during its running hook.
        for _ in range(500):
            addresses = ctx.master.addons.get("proxyserver").listen_addrs()
            if addresses:
                v4 = next((a for a in addresses if a[0] == "127.0.0.1"), None)
                v6 = next((a for a in addresses if a[0] == "::1"), None)
                if not v4 or (self.config.get("capture") == "transparent" and not v6):
                    await asyncio.sleep(.02)
                    continue
                ready = dict(listen=f"127.0.0.1:{v4[1]}", ca=str(self.root / "ca" / "mitmproxy-ca-cert.pem"))
                if v6:
                    ready["listen6"] = f"[::1]:{v6[1]}"
                temp = self.root / ".ready"
                temp.write_text(json.dumps(ready))
                os.replace(temp, self.root / "ready.json")
                return
            await asyncio.sleep(.02)
        self.emit("gap", error="proxy listener did not become ready")
        ctx.master.shutdown()

    def client_connected(self, client):
        if not self.config.get("streaming") and len(self.connections) >= 32:
            client.error = "Follow connection limit reached"
            self.emit("gap", error="connection limit reached")
        else:
            self.connections.add(client.id)

    def client_disconnected(self, client):
        self.connections.discard(client.id)

    def tls_failed_client(self, data):
        self.emit("gap", error="client TLS handshake failed; routing/trust not verified")

    def tls_failed_server(self, data):
        self.emit("gap", error="upstream TLS handshake failed")

    def headers(self, message):
        result, size = [], 0
        for key, value in message.headers.fields:
            size += len(key) + len(value)
            if size > 32768:
                return result, True
            result.append([key.decode("latin1"), value.decode("latin1")])
        return result, False

    def message(self, message, streamed=None):
        headers, cut = self.headers(message)
        if streamed is not None:
            # Relayed live: only a bounded prefix was kept; total is the true size.
            body, size = bytes(streamed["buf"]), streamed["total"]
        else:
            body = message.raw_content
            size = len(body) if body is not None else 0
        return dict(headers=headers, headers_truncated=cut,
                    body_base64=base64.b64encode((body or b"")[:self.config["body_bytes"]]).decode(),
                    body_bytes=size,
                    body_available=body is not None,
                    body_truncated=body is not None and size > self.config["body_bytes"],
                    trailers_present=bool(message.trailers))

    def responseheaders(self, flow):
        """Relay responses as they arrive when the session must not be slowed.

        Buffering a response until it completes stalls event streams and long
        model replies, so the client times out or is cut off. A relayed response
        keeps a bounded body prefix for evidence instead.
        """
        if not self.config.get("streaming") or flow.id not in self.active:
            return
        state = dict(buf=bytearray(), total=0)
        limit = self.config["body_bytes"]

        def relay(chunk):
            state["total"] += len(chunk)
            if len(state["buf"]) < limit:
                state["buf"] += chunk[:limit - len(state["buf"])]
            return chunk

        flow.metadata["follow_stream"] = state
        flow.response.stream = relay

    def requestheaders(self, flow):
        route = self.config["rules"]["default_action"]
        matched = ""
        selected = None
        for rule in self.config["rules"]["rules"]:
            if flow.request.method == rule["method"] and canonical_url(request_url(flow.request)) == canonical_url(rule["url"]):
                selected, route, matched = rule, rule["action"], rule["id"]
                break
        if flow.request.headers.get("upgrade") or flow.request.method == "CONNECT":
            route = "reject"
        if self.config.get("replay"):
            route, matched = "replay", ""
            # Install local failure before consuming a body. Matching can only
            # replace this with a local fixture; an exception cannot forward.
            flow.response = http.Response.make(409, b"Follow: replay request not matched")
        flow.metadata["follow_route"] = route
        flow.metadata["follow_rule"] = matched
        self.active[flow.id] = flow
        if self.recording:
            self.pending[flow.id] = flow
        # A zero deadline means the exchange may run as long as the client needs.
        if self.config.get("timeout_seconds", 0) > 0:
            self.deadlines[flow.id] = asyncio.get_running_loop().call_later(self.config["timeout_seconds"], self.expire, flow)
        headers, cut = self.headers(flow.request)
        if self.recording and not self.emit("request", id=flow.id, method=flow.request.method, url=request_url(flow.request),
                         headers=headers, headers_truncated=cut, route=route, rule=matched, probe=flow.request.headers.get("X-Follow-Probe", "")[:24]):
            flow.kill()
            return
        if route == "respond":
            response = selected["response"]
            flow.response = http.Response.make(response["status"], response.get("body", "").encode(), response.get("headers", {}))
        elif route == "reject":
            flow.response = http.Response.make(502, b"Follow: request rejected by network policy", {"Content-Type": "text/plain"})

    def request(self, flow):
        # Body data is a separate observation: streamed/failed requests may never
        # reach this hook. Dispatch intent alone does not prove upstream receipt.
        if flow.id in self.pending and not self.closed:
            if not self.emit("request-body", id=flow.id, message=self.message(flow.request)):
                flow.kill()
                return
        if self.config.get("replay"):
            self.replay_request(flow)

    def replay_request(self, flow):
        entries = self.config["replay"]["entries"]
        position = self.replay_position
        outcome, entry_id = "exhausted", ""
        entry = None
        if position < len(entries):
            entry = entries[position]
            entry_id = entry["id"]
            expected = entry["request"]
            ignored = set(expected.get("ignore_query", []))
            url = urlsplit(canonical_url(request_url(flow.request)))
            query = "&".join(part for part in url.query.split("&") if unquote_plus(part.split("=", 1)[0]) not in ignored)
            actual_url = urlunsplit((url.scheme, url.netloc, url.path, query, ""))
            matches = (flow.request.method == expected["method"] and actual_url == expected["url"]
                       and flow.request.raw_content is not None
                       and hashlib.sha256(flow.request.raw_content).hexdigest() == expected["body_sha256"]
                       and not flow.request.trailers and "upgrade" not in flow.request.headers)
            selected_headers = expected.get("headers", [])
            for name in {pair[0].lower() for pair in selected_headers}:
                desired = [v for k, v in selected_headers if k.lower() == name]
                actual = [v.decode("latin1") for k, v in flow.request.headers.fields if k.decode("ascii").lower() == name]
                matches = matches and desired == actual
            outcome = "matched" if matches else "mismatch"
        decision = dict(outcome=outcome, position=position)
        if entry_id:
            decision["entry_id"] = entry_id
        if flow.id in self.pending and not self.closed:
            if not self.emit("replay-decision", id=flow.id, replay=decision):
                flow.kill()
                return
        if outcome == "matched":
            self.replay_position += 1
            recorded = entry["response"]
            response = http.Response.make(recorded["status"], b"")
            response.headers = http.Headers([(k.encode("ascii"), v.encode("latin1")) for k, v in (recorded.get("headers") or [])])
            # Captured bodies are raw entity bytes, possibly already compressed.
            response.raw_content = base64.b64decode(recorded.get("body_base64") or "")
            if recorded["status"] not in (204, 304):
                response.headers["content-length"] = str(len(response.raw_content))
            flow.response = response
        else:
            flow.response = http.Response.make(409, b"Follow: replay request not matched", {"X-Follow-Replay": outcome})

    def expire(self, flow):
        if flow.id in self.active:
            self.finish(flow, "error", error="exchange deadline exceeded; upstream completion may be unknown")
            if flow.killable:
                flow.kill()

    def finish(self, flow, kind, **fields):
        if flow.id not in self.active:
            return
        self.active.pop(flow.id)
        captured = self.pending.pop(flow.id, None) is not None
        timer = self.deadlines.pop(flow.id, None)
        if timer:
            timer.cancel()
        if captured:
            self.emit(kind, id=flow.id, route=flow.metadata.get("follow_route", "unknown"),
                  rule=flow.metadata.get("follow_rule", ""), **fields)

    def response(self, flow):
        self.finish(flow, "response", status=flow.response.status_code,
                    message=self.message(flow.response, flow.metadata.get("follow_stream")),
                    upstream_connection=flow.server_conn.timestamp_start is not None)

    def error(self, flow):
        if flow.id in self.active:
            self.finish(flow, "error", error=str(flow.error)[:2048])
        elif self.recording:
            self.emit("gap", error="HTTP failure before captured request or after terminal observation")

    def done(self):
        if not self.failed and not self.closed:
            self.emit("capture-ended", pending=len(self.pending))
        self.events.close()


addons = [Capture()]
