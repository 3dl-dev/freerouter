#!/usr/bin/env python3
"""Mock OpenAI-compatible inference backend for forge local-provider ground-source tests.

forge's LocalProvider (internal/provider/local.go) speaks plain OpenAI:
  * GET  /v1/models          -> forge discovers models, registers each as a
                                zero-cost `path: local` catalog entry.
  * POST /v1/chat/completions -> forge relays the request and reads back the
                                `usage` block; those token counts are what forge
                                meters into the tenant's ledger.

This server is deliberately deterministic: it echoes a fixed reply and reports a
FIXED, KNOWN `usage` block so the smoke check can assert forge metered EXACTLY
those numbers (ground-source: the value read from /v1/usage must equal the value
this upstream reported). No cloud, no secrets, no real model.

Run:  python3 mock-openai-provider.py <port>
"""
import json
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MODEL_ID = "mock-echo-1"
# Deterministic, known usage. The smoke check asserts forge's /v1/usage reports
# exactly these values for the metered call.
PROMPT_TOKENS = 11
COMPLETION_TOKENS = 7
TOTAL_TOKENS = PROMPT_TOKENS + COMPLETION_TOKENS


class Handler(BaseHTTPRequestHandler):
    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):  # silence per-request logging
        pass

    def do_GET(self):
        if self.path.rstrip("/") == "/v1/models":
            self._send(200, {
                "object": "list",
                "data": [{"id": MODEL_ID, "object": "model", "owned_by": "mock"}],
            })
            return
        self._send(404, {"error": "not found"})

    def do_POST(self):
        if self.path.rstrip("/") == "/v1/chat/completions":
            length = int(self.headers.get("Content-Length", 0))
            _ = self.rfile.read(length)  # consume body; content is irrelevant
            self._send(200, {
                "id": "chatcmpl-mock-1",
                "object": "chat.completion",
                "created": int(time.time()),
                "model": MODEL_ID,
                "choices": [{
                    "index": 0,
                    "message": {"role": "assistant", "content": "pong from mock-echo"},
                    "finish_reason": "stop",
                }],
                "usage": {
                    "prompt_tokens": PROMPT_TOKENS,
                    "completion_tokens": COMPLETION_TOKENS,
                    "total_tokens": TOTAL_TOKENS,
                },
            })
            return
        self._send(404, {"error": "not found"})


def main():
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 8500
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    print(f"mock-openai-provider: listening on 127.0.0.1:{port} "
          f"(model={MODEL_ID}, usage={PROMPT_TOKENS}/{COMPLETION_TOKENS})",
          flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
