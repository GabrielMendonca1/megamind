import json
import os
import secrets
from pathlib import Path
from urllib.request import Request, urlopen

ROOT = Path(__file__).resolve().parent
BASE = "http://127.0.0.1:8090"


def request(path, data=None, token=None, method=None):
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = token
    body = json.dumps(data).encode() if data is not None else None
    with urlopen(Request(BASE + path, data=body, headers=headers, method=method), timeout=20) as response:
        return json.load(response)


def main():
    credentials = dict(line.split("=", 1) for line in (ROOT / ".env").read_text().splitlines() if "=" in line)
    login = {"identity": credentials["USER_EMAIL"], "password": credentials["USER_PASSWORD"]}
    admin = request("/api/collections/_superusers/auth-with-password", login)["token"]
    user = request("/api/collections/users/auth-with-password", login)
    uid = user["record"]["id"]
    request(f"/api/collections/users/records/{uid}", {"role": "admin"}, admin, "PATCH")
    user = request("/api/collections/users/auth-with-password", login)
    token = user["token"]
    systems = request("/api/collections/systems/records?perPage=100", token=token)["items"]
    host = "/beszel_socket/beszel.sock"
    existing = [s for s in systems if s["host"] == host]
    if existing:
        system = existing[0]
    else:
        system = request("/api/collections/systems/records", {"name": "Omni VM", "host": host, "port": "45876", "users": [uid]}, token)
    fingerprints = request("/api/collections/fingerprints/records?perPage=100", token=token)["items"]
    matching = [f for f in fingerprints if f["system"] == system["id"]]
    if matching:
        agent_token = matching[0]["token"]
    else:
        agent_token = secrets.token_urlsafe(32)
        request("/api/collections/fingerprints/records", {"system": system["id"], "token": agent_token}, token)
    key = request("/api/beszel/info", token=token)["key"]
    os.umask(0o077)
    path = ROOT / "agent.env"
    path.write_text(f"KEY={key}\nTOKEN={agent_token}\n")
    path.chmod(0o600)
    first_run = request("/api/beszel/first-run")
    assert first_run["firstRun"] is False
    board = request("/api/collections/board_items/records?perPage=1", token=token)
    print(json.dumps({"admin_ready": user["record"]["role"] == "admin", "system": system["name"], "first_run_closed": True, "board_items": board["totalItems"]}))


if __name__ == "__main__":
    main()
