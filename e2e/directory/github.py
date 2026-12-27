"""A fork's release page, on this machine.

`Fork` is what somebody does who releases their own mm: another origin, another
key, apply.sh. It works on a copy; the builds get it as an overlay, so no source
file changes. `GitHub` answers like github.com does for releases: "latest"
redirects to the version, and every file to a second host with a signed address.
"""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import hashlib
import json
import os
from pathlib import Path
import shutil
import ssl
import sys
import threading
from urllib.parse import parse_qs, urlsplit

ROOT = Path(__file__).resolve().parents[2]
ASSETS = ('mm-darwin-arm64', 'mm-darwin-amd64', 'mm-linux-arm64', 'mm-linux-amd64', 'mm-windows-amd64.exe', 'mm-windows-arm64.exe')


class GitHub:
    def __init__(self, h):
        self.repo = '/' + (ROOT / 'node/release/origin').read_text().strip().split('/', 3)[3]
        self.files, self.latest = {}, None  # {(version, name): bytes}
        self.asked, self.served, self.insecure = [], [], []
        self.leak = False  # redirect files to plain http
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(h.cert, h.key)
        self.plain = self.serve(h, None, lambda path: (self.insecure.append(path), (200, b'x'))[1])
        self.host = self.serve(h, ctx, self.asset)
        self.page = self.serve(h, ctx, self.release)
        self.origin = f'https://127.0.0.1:{self.page}{self.repo}'

    @staticmethod
    def serve(h, ctx, answer):
        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                status, body = answer(self.path)
                self.send_response(status)
                if status == 302:
                    self.send_header('Location', body)
                    body = b''
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)
        server = h.stack.enter_context(ThreadingHTTPServer(('127.0.0.1', 0), Handler))
        if ctx:
            server.socket = ctx.wrap_socket(server.socket, server_side=True)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        h.stack.callback(server.shutdown)
        return server.server_port

    def release(self, path):
        self.asked.append(path)
        kind, _, rest = path.removeprefix(self.repo + '/').partition('/')
        if not path.startswith(self.repo + '/'):
            return 404, b''
        if kind == 'latest' and rest.startswith('download/') and self.latest:
            return 302, f'{self.origin}/download/v{self.latest}/{rest.removeprefix("download/")}'
        if kind == 'download' and rest.startswith('v'):
            host = f'http://127.0.0.1:{self.plain}' if self.leak else f'https://localhost:{self.host}'
            return 302, f'{host}/release-asset/{rest[1:]}?sig=fixture'
        return 404, b''

    def asset(self, path):
        url = urlsplit(path)
        version, _, name = url.path.removeprefix('/release-asset/').partition('/')
        body = self.files.get((version, name))
        if parse_qs(url.query) != {'sig': ['fixture']} or body is None:
            return 404, b''
        self.served.append((version, name))
        return 200, body


class Fork:
    def __init__(self, h):
        self.h, self.dir = h, h.work / 'fork'
        self.github = GitHub(h)
        copied = ('node/release', 'node/install', 'server/internal/account/mm-install', 'website/mm-install')
        for name in copied:
            shutil.copytree(ROOT / name, self.dir / name)
        (self.dir / 'node/release/origin').write_text(self.github.origin + '\n')
        self.key = self.new_key('release')
        h.run('openssl', 'rsa', '-in', self.key, '-pubout', '-out', self.dir / 'node/release/key.pub.pem')
        h.run('sh', self.dir / 'node/release/apply.sh')
        self.overlay = {str(ROOT / name / f.name): str(f) for name in copied for f in (self.dir / name).iterdir()}
        if sys.platform != 'darwin':
            # There is no mm for Linux. Here Linux passes for a Mac.
            linux = self.dir / 'linux.go'
            linux.write_text('package update\nfunc init() {\n\tassets["linux/amd64"], assets["linux/arm64"] = "mm-darwin-amd64", "mm-darwin-arm64"\n}\n')
            self.overlay[str(ROOT / 'node/internal/update/zz_linux_e2e.go')] = str(linux)

    def new_key(self, name):
        path = self.h.work / f'{name}.key'
        self.h.run('openssl', 'genrsa', '-out', path, '3072')
        return path

    def sign(self, version, binary, key=None):
        """The files of a release (node/release.sh), with this machine's build for every platform."""
        digest = hashlib.sha256(binary).hexdigest()
        sums = self.h.work / 'SHA256SUMS'
        sums.write_text(f'version {version}\nchannel production\n' + ''.join(f'{digest}  {name}\n' for name in ASSETS))
        self.h.run('openssl', 'dgst', '-sha256', '-sign', key or self.key, '-out', f'{sums}.sig', sums)
        return {'latest': f'{version}\n'.encode(), 'SHA256SUMS': sums.read_bytes(),
                'SHA256SUMS.sig': Path(f'{sums}.sig').read_bytes()} | {name: binary for name in ASSETS}

    def publish(self, version, files):
        """A GitHub release, which is then the latest."""
        self.github.files |= {(version, name): body for name, body in files.items()}
        self.github.latest = version

    def offer(self, version, files):
        """The operator puts the same files in the server's folder."""
        folder = self.h.data / 'mm' / version
        folder.mkdir(parents=True)
        for name, body in files.items():
            (folder / name).write_bytes(body)
        (folder / 'latest').replace(folder.parent / 'latest')

    def build_mm(self, name, version):
        self.h.go_build(name, ROOT / 'node', 'cmd/mm', '-ldflags',
                        '-X megamind/node/internal/engine.ReleaseChannel=production '
                        f'-X megamind/node/internal/engine.Version={version}')
        return (self.h.work / name).read_bytes()

    def install(self, person, script):
        """What a person runs: the installer, into their own home."""
        path = self.h.work / f'install-{person.name}.sh'
        path.write_text(script)
        env = person.env | {'CURL_CA_BUNDLE': str(self.h.cert), 'MM_NO_AUTOSTART': '1'}
        if sys.platform != 'darwin':
            tools = self.h.work / 'as-mac'
            tools.mkdir(exist_ok=True)
            (tools / 'uname').write_text('#!/bin/sh\n[ "$1" = -s ] && echo Darwin || exec /usr/bin/uname "$@"\n')
            (tools / 'uname').chmod(0o755)
            env['PATH'] = f'{tools}:' + os.environ['PATH']
        said = self.h.run('sh', path, cfg=env).decode()
        person.bin = person.home / '.local/bin/mm'
        return said


def running(person):
    """The version of the daemon that answers, or None while it restarts."""
    try:
        state = json.loads(person.mm('status', '--json'))
    except Exception:  # noqa: BLE001
        return None
    return state['status']['version'] if state['daemon'] else None
