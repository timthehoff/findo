#!/usr/bin/env python3
"""A stand-in for llama-server's /v1/embeddings: hashed bag-of-words vectors,
no model. Only for checking bakeoff.py's plumbing and metrics without weights:
its numbers say nothing about any real model."""
import hashlib, json, re, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

DIM = 512

def vec(text):
    v = [0.0] * DIM
    for w in re.findall(r"[a-z0-9]+", text.lower()):
        h = int(hashlib.md5(w.encode()).hexdigest(), 16)
        v[h % DIM] += 1.0 if (h >> 100) & 1 else -1.0
    return v

class H(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        data = [{"index": i, "embedding": vec(t)} for i, t in enumerate(body["input"])]
        out = json.dumps({"data": data}).encode()
        self.send_response(200); self.send_header("Content-Length", str(len(out))); self.end_headers()
        self.wfile.write(out)
    def log_message(self, *a): pass

HTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
