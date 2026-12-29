#!/usr/bin/env python3
"""Local fixture server for the options/update parity groups.

Serves a fake GitHub release/tags API and two OIDC discovery documents so both
the Node and the Go service can be pointed at 127.0.0.1 with no external
network access.

    python3 scripts/go-parity/fixture-server.py [port]   # default 3399

cases/update.txt runs with APP_VERSION=1.2.3 and
UPDATE_CHECK_URL=http://127.0.0.1:3399/release.json (see go-parity-all.sh);
cases/options.txt hardcodes http://127.0.0.1:3399/oidc/... in its request
bodies, so the port must stay 3399 unless the cases are edited too.
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

RELEASE = {
    "tag_name": "v1.2.10",
    "name": "1.2.10 稳定性更新",
    "html_url": "https://github.com/leunghope/nectarpush/releases/tag/v1.2.10",
    "published_at": "2026-01-02T03:04:05Z",
}
TAGS = [{"name": "v2.0.0"}, {"name": "v1.9.0"}]
OIDC_FULL = {
    "issuer": "https://idp.example.com",
    "authorization_endpoint": "https://idp.example.com/oauth2/authorize",
    "token_endpoint": "https://idp.example.com/oauth2/token",
    "userinfo_endpoint": "https://idp.example.com/oauth2/userinfo",
    "scopes_supported": ["openid", "email", "profile", "groups"],
    "extra_field": "ignored",
}
OIDC_MIN = {
    "authorization_endpoint": "https://idp.example.com/oauth2/authorize",
    "token_endpoint": "https://idp.example.com/oauth2/token",
    "scopes_supported": ["custom"],
}

ROUTES = {
    "/release.json": (200, "application/json", json.dumps(RELEASE, ensure_ascii=False)),
    "/tags.json": (200, "application/json", json.dumps(TAGS)),
    "/error500": (500, "text/plain", "boom"),
    "/garbage.json": (200, "application/json", "not json at all"),
    "/oidc/.well-known/openid-configuration": (200, "application/json", json.dumps(OIDC_FULL)),
    "/oidc-min/.well-known/openid-configuration": (200, "application/json", json.dumps(OIDC_MIN)),
}


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self):  # noqa: N802
        path = self.path.split("?")[0]
        status, ctype, body = ROUTES.get(path, (404, "application/json", '{"message":"not found"}'))
        payload = body.encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, fmt, *args):
        sys.stderr.write("fixture %s\n" % (fmt % args))


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 3399
    ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()