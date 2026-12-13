#!/usr/bin/env python3
"""Unified Caddy on-demand TLS ask endpoint (ZB-4).

Caddy has a single global ask URL. This loopback proxy delegates:
  *.stage.operqon.cloud  -> existing Operqon ask service (127.0.0.1:18097)
  app/api.zillbill.com   -> approve (platform hosts, on-demand cert)
  <tenant>.zillbill.com  -> zillbill engine /internal/tls-ask (18100)
  everything else        -> 403
Read-only, no state. Rollback: point Caddy ask back to 18097.
"""
import urllib.request
import urllib.error
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs, quote

OPERQON_ASK = "http://127.0.0.1:18097/ask?domain="
ENGINE_ASK = "http://127.0.0.1:18100/internal/tls-ask?domain="
PLATFORM_HOSTS = {"app.zillbill.com", "api.zillbill.com"}


def ask(url):
    try:
        with urllib.request.urlopen(url, timeout=5) as resp:
            return resp.status
    except urllib.error.HTTPError as e:
        return e.code
    except Exception:
        return 403


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        parsed = urlparse(self.path)
        if parsed.path != "/ask":
            self.send_response(404)
            self.end_headers()
            return
        domain = (parse_qs(parsed.query).get("domain") or [""])[0].lower().strip()
        if domain in PLATFORM_HOSTS:
            code = 200
        elif domain.endswith(".stage.operqon.cloud"):
            code = ask(OPERQON_ASK + quote(domain))
        elif domain.endswith(".zillbill.com"):
            code = ask(ENGINE_ASK + quote(domain))
        else:
            code = 403
        self.send_response(200 if code == 200 else 403)
        self.end_headers()

    def log_message(self, fmt, *args):
        pass


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", 18101), Handler).serve_forever()
