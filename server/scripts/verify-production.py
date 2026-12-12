#!/usr/bin/env python3
import argparse
import json
import os
import re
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
    parser.add_argument("--expect-remove-route", choices=("present", "absent"))
    args = parser.parse_args()
    name, default_url = {
        "arca": ("ARCA", "https://mainframe.arcatech.com.br"),
        "omni": ("Omni", "https://mainframe.ogtecnologia.com.br"),
    }[args.tenant]
    base = (args.base_url or default_url).rstrip("/")
    expectation = args.expect_remove_route or ("present" if args.tenant == "arca" else "absent")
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
        match = re.search(r"(?:window|globalThis)\.BESZEL\s*=\s*", html)
        require(match is not None, "missing window.BESZEL")
        config, _ = json.JSONDecoder().raw_decode(html[match.end():])
        require(config.get("EMAIL_CODE_LOGIN") is True, "EMAIL_CODE_LOGIN must be true")
        megamind = config.get("MEGAMIND", {})
        require(all(megamind.get(key) == value for key, value in
                    {"tenant": args.tenant, "name": name, "apiPrefix": prefix}.items()),
                "MEGAMIND tenant contract mismatch")
        require(document("/static/manifest.json")["name"] == name, "manifest name mismatch")
        checks["branding"] = "ok"
        entries = sorted(set(re.findall(r'(?:src|href)="\.?(/assets/[^"?#]+)"', html)))
        require(entries, "no frontend assets")
        entry_js = ""
        for asset in entries:
            content = request(asset)
            if asset.endswith(".js"):
                entry_js += content.decode("utf-8", "replace")
        devices = sorted(set(re.findall(r"[\w-]+\.js", entry_js)))
        devices = [chunk for chunk in devices if chunk.startswith("devices-")]
        require(devices, "entry does not reference devices chunk")
        for chunk in devices:
            request("/assets/" + chunk)
        for path in ("/devices", "/devices/approve"):
            require(b"<html" in request(path).lower(), f"{path}: not HTML")
        checks["assets_devices"] = "ok"
        request(prefix + "/devices", expected=401)
        request(prefix + "/mcp", body={"jsonrpc": "2.0", "id": 1, "method": "ping"}, expected=401)
        checks["anonymous_apis"] = "ok"
        email, password = os.environ.get("USER_EMAIL"), os.environ.get("USER_PASSWORD")
        if email and password:
            login = document("/api/collections/users/auth-with-password",
                             body={"identity": email, "password": password})
            require(login["record"]["role"] == "admin", "login is not admin")
            token = login["token"]
            checks["admin_login"] = "ok"
            require(document("/api/beszel/first-run")["firstRun"] is False, "first-run is open")
            checks["first_run"] = "closed"
            systems = document("/api/collections/systems/records?perPage=100", token=token)["items"]
            local = next((s for s in systems if s["host"] == "/beszel_socket/beszel.sock"), None)
            require(local is not None and local["status"] == "up", "local system is not up")
            checks["systems"] = "ok"
            containers = document("/api/collections/containers/records?perPage=1", token=token)
            require(containers["totalItems"] > 0, "no containers")
            checks["containers"] = containers["totalItems"]
            board = document("/api/collections/board_items/records?perPage=1", token=token)
            require(document("/api/collections/board_items/records?perPage=1")["totalItems"] == 0,
                    "board exposed anonymously")
            checks["board_items"] = board["totalItems"]
            for path in ("/api/beszel/containers/remove", "/api/containers/remove"):
                request(path + "?container=invalid", method="DELETE", token=token,
                        expected=400 if expectation == "present" else 404)
            checks["remove_route"] = expectation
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
