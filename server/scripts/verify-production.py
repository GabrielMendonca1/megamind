#!/usr/bin/env python3
import argparse
import json
import os
import sys
import urllib.error
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        raise RuntimeError("unexpected redirect")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--tenant", choices=("arca", "omni"), required=True)
    parser.add_argument("--base-url")
    args = parser.parse_args()
    name, default_url = {
        "arca": ("ARCA", "https://mainframe.arcatech.com.br"),
        "omni": ("Omni", "https://mainframe.ogtecnologia.com.br"),
    }[args.tenant]
    base = (args.base_url or default_url).rstrip("/")
    prefix = "/api/" + args.tenant
    result = {"tenant": args.tenant, "base_url": base, "checks": {}}
    checks = result["checks"]
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())

    def request(path, *, body=None, token=None, method=None, expected=200):
        headers = {"Accept": "application/json"}
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        if token:
            headers["Authorization"] = "Bearer " + token
        req = urllib.request.Request(base + path, data=data, headers=headers, method=method)
        try:
            response = opener.open(req, timeout=20)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            status, content = response.status, response.read(32 * 1024 * 1024 + 1)
        if status != expected:
            raise RuntimeError(f"{path}: HTTP {status}, expected {expected}")
        if len(content) > 32 * 1024 * 1024:
            raise RuntimeError(f"{path}: oversized response")
        return content

    def document(path, **kwargs):
        return json.loads(request(path, **kwargs))

    def require(condition, message):
        if not condition:
            raise RuntimeError(message)

    try:
        request("/api/health")
        checks["health"] = "ok"
        methods = document("/api/collections/users/auth-methods")
        require(methods["otp"]["enabled"] and methods["otp"]["duration"] == 600,
                "OTP must be enabled with duration 600")
        require(methods["password"]["enabled"] and not methods["mfa"]["enabled"],
                "password fallback or MFA contract changed")
        checks["auth_methods"] = "ok"
        html = request("/").decode()
        require(f"<title>{name}</title>" in html, "page title mismatch")
        require(f'data-api="{prefix}"' in html, "page API prefix mismatch")
        require('id="code-request"' in html, "e-mail code sign-in missing")
        require(document("/static/manifest.json")["name"] == name, "manifest name mismatch")
        checks["branding"] = "ok"
        for asset in ("/static/app.js", "/static/app.css", "/static/icon.svg"):
            request(asset)
        for path, page in (("/devices", "devices"), ("/devices/approve", "approve")):
            require(f'data-page="{page}"' in request(path).decode(), f"{path}: not the {page} page")
        checks["pages"] = "ok"
        request(prefix + "/devices", expected=401)
        request(prefix + "/mcp", body={"jsonrpc": "2.0", "id": 1, "method": "ping"}, expected=401)
        checks["anonymous_apis"] = "ok"
        email, password = os.environ.get("USER_EMAIL"), os.environ.get("USER_PASSWORD")
        if email and password:
            login = document("/api/collections/users/auth-with-password",
                             body={"identity": email, "password": password})
            require(login["record"]["role"] == "admin", "login is not admin")
            checks["admin_login"] = "ok"
        else:
            checks["authenticated"] = "skipped"
        result["ok"] = True
    except Exception as error:
        result["ok"] = False
        result["error"] = str(error)
    print(json.dumps(result, separators=(",", ":")))
    return 0 if result["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
