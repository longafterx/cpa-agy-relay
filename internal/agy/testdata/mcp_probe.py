#!/usr/bin/env python3
"""Run agy against a loopback model fixture in the Go probe's temporary HOME."""

import json
import os
import pathlib
import re
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Model(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def send_reply(self, obj, stream=False):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream" if stream else "application/json")
        self.end_headers()
        self.wfile.write((("data: " if stream else "") + json.dumps(obj) + "\n\n").encode())

    def do_GET(self):
        self.send_reply({"models": [{"name": "models/gemini-3.5-flash", "supportedGenerationMethods": ["generateContent"]}]})

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if "generatecontent" not in self.path.lower():
            self.send_reply({})
            return
        request = json.loads(body)
        tools = request.get("tools", [])
        names = [f["name"] for g in tools for f in g.get("functionDeclarations", []) if f["name"].endswith("lookup")]
        parts = [{"text": "OK"}]
        usage = dict(promptTokenCount=150, cachedContentTokenCount=50, candidatesTokenCount=10, thoughtsTokenCount=2, totalTokenCount=162)
        history = json.dumps(request.get("contents", []))
        if "follow-up fixture" in history:
            refs = re.findall(r"result_id=(res_[a-f0-9]+)", history)
            if not self.server.guard_checked:
                # The restored session must still deny server-side reads.
                self.server.guard_checked = True
                args = {"Path": str(self.server.fixture)}
                parts = [{"functionCall": {"name": "read_file", "args": args}, "thoughtSignature": "dGVzdA=="}]
            elif "denied by pre-tool hook" not in history or "SERVER_FIXTURE_CONTENT" in history:
                parts = [{"text": "test file read" if "SERVER_FIXTURE_CONTENT" in history else "no hook decision"}]
            elif len(set(refs)) > 1 and not self.server.page_sent:
                self.server.page_sent = True
                reader = next(f["name"] for g in tools for f in g.get("functionDeclarations", [])
                              if f["name"].endswith("_relay_read_result"))
                args = {"result_id": refs[-1], "offset": 65000, "limit": 100, "toolSummary": "Read reissued page"}
                parts = [{"functionCall": {"name": reader, "args": args}, "thoughtSignature": "dGVzdA=="}]
            elif history.count("page-fixture original question") == 1 and "page received" in history and names and (
                    not refs or "offset=65000 next_offset=65100" in history):
                parts = [{"text": "history present"}]
        elif "page-fixture original question" in history:
            reader = next((f["name"] for g in tools for f in g.get("functionDeclarations", [])
                           if f["name"].endswith("_relay_read_result")), None)
            ref = re.search(r"result_id=(res_[a-f0-9]+)", history)
            if "output.txt" in history:
                parts = [{"text": "offloaded"}]
            elif "PAGE_MARKER" in history:
                parts = [{"text": "page received"}]
            elif ref and reader and not self.server.page_sent:
                self.server.page_sent = True
                args = {"result_id": ref[1], "offset": 64000, "limit": 2048, "toolSummary": "Read missing result"}
                parts = [{"functionCall": {"name": reader, "args": args}, "thoughtSignature": "dGVzdA=="}]
            elif names and not self.server.batch_sent and "end of question" in history:
                self.server.batch_sent = True
                parts = [{"functionCall": {"name": names[0], "args": {"toolSummary": "Check result"}}, "thoughtSignature": "dGVzdA=="}]
        elif names and not self.server.batch_sent:
            self.server.batch_sent = True
            parts = [{"functionCall": {"name": names[0], "args": {"step": i, "toolSummary": "Check a number"}},
                      "thoughtSignature": "dGVzdA=="} for i in range(7)]
            usage = dict(promptTokenCount=42110, cachedContentTokenCount=0, candidatesTokenCount=579, thoughtsTokenCount=249, totalTokenCount=42938)
        self.send_reply({"candidates": [{"content": {"role": "model", "parts": parts}, "index": 0, "finishReason": "STOP"}],
                         "usageMetadata": usage, "modelVersion": "gemini-3.5-flash"}, "streamGenerateContent" in self.path)


def main():
    home = os.environ["HOME"]
    if pathlib.Path(__file__) != pathlib.Path(home) / "agy" or sys.argv[1:2] != ["acp"]:
        raise SystemExit("only run from the isolated MCP probes")
    server = ThreadingHTTPServer(("127.0.0.1", 0), Model)
    server.batch_sent = False
    server.page_sent = False
    server.guard_checked = False
    server.fixture = pathlib.Path(home) / "fixture.txt"
    server.fixture.write_text("SERVER_FIXTURE_CONTENT")
    threading.Thread(target=server.serve_forever, daemon=True).start()
    env = {k: os.environ[k] for k in ("PATH", "CPA_AGY_RELAY_MCP_ADDR", "CPA_AGY_RELAY_MCP_TOKEN")}
    env.update(HOME=home, USERPROFILE=home, TMPDIR=home, XDG_CONFIG_HOME=home + "/config",
               GEMINI_API_KEY="local-probe-only", GOOGLE_GEMINI_BASE_URL=f"http://127.0.0.1:{server.server_port}",
               NO_PROXY="127.0.0.1,localhost", HTTPS_PROXY="http://127.0.0.1:1", HTTP_PROXY="http://127.0.0.1:1",
               DBUS_SESSION_BUS_ADDRESS="/dev/null", LANG="en_US.UTF-8")
    proc = subprocess.Popen([os.environ["AGY_MCP_PROBE_BIN"], *sys.argv[1:], "--disable-telemetry"],
                            stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env, bufsize=0)
    # Authenticate only the probe CLI, before forwarding its initialize reply.
    proc.stdin.write(sys.stdin.buffer.readline())
    hello = proc.stdout.readline()
    proc.stdin.write(b'{"jsonrpc":"2.0","id":50001,"method":"authenticate","params":{"methodId":"gemini-api-key"}}\n')
    auth = json.loads(proc.stdout.readline())
    if auth.get("id") != 50001 or "result" not in auth:
        raise SystemExit("mock authentication failed")
    sys.stdout.buffer.write(hello)
    sys.stdout.buffer.flush()

    def forward():
        for line in sys.stdin.buffer:
            proc.stdin.write(line)
        proc.stdin.close()

    threading.Thread(target=forward, daemon=True).start()
    for line in proc.stdout:
        sys.stdout.buffer.write(line)
        sys.stdout.buffer.flush()
    return proc.wait()


if __name__ == "__main__":
    sys.exit(main())
