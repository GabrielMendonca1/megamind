import base64
import contextlib
from concurrent.futures import ThreadPoolExecutor, TimeoutError as FutureTimeout
import hashlib
import hmac
import http.cookiejar
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import secrets
import socket
import socketserver
import ssl
import subprocess
import tempfile
import threading
import time
from urllib.error import HTTPError
from urllib.parse import urlencode, urljoin, urlsplit, parse_qs
from urllib.request import (build_opener, HTTPRedirectHandler, HTTPSHandler,
                            HTTPCookieProcessor, ProxyHandler, Request)
import uuid

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
DIST = Path('/Users/biel/orca/workspaces/megamind/megamind-v7-reliability/server/internal/site/dist')
FOUNDER = 'founder@example.test'
P2, P3, P4 = ('creator@example.test', 'partner@example.test', 'guest@example.test')
SLUGS = ('arca-test', 'omni-test', 'lumen')
# Deliberately use a non-default registered prefix on ARCA.
PREFIXES = dict(zip(SLUGS, ('/api/local-arca', '/api/omni-test', '/api/lumen')))
DENIED = (401, 403)
ENV = {k: os.environ[k] for k in ('PATH', 'HOME', 'TMPDIR', 'GOTOOLCHAIN',
                                 'GOPATH', 'GOMODCACHE', 'GOCACHE') if k in os.environ}


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def b64(data):
    return base64.urlsafe_b64encode(data).decode().rstrip('=')


def port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


def until(fn, description, seconds=20):
    end = time.monotonic() + seconds
    while True:
        result = fn()
        if result:
            return result
        if time.monotonic() >= end:
            raise AssertionError(f'timed out: {description}')
        time.sleep(.1)


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class Client:
    def __init__(self, ctx):
        self.http = build_opener(ProxyHandler({}), NoRedirect(), HTTPSHandler(context=ctx),
                                 HTTPCookieProcessor(http.cookiejar.CookieJar()))
        self.hub_calls = 0

    def request(self, method, url, expected=200, *, body=None, form=None, token=None,
                headers=None, stream=False, timeout=5, hub=False):
        require(urlsplit(url).scheme == 'https' and urlsplit(url).hostname == '127.0.0.1',
                'refusing non-loopback HTTPS request')
        if hub:
            self.hub_calls += 1
        hdr = dict(headers or {})
        if token:
            hdr['Authorization'] = 'Bearer ' + token
        data = None
        if form is not None:
            hdr['Content-Type'] = 'application/x-www-form-urlencoded'
            data = urlencode(form).encode()
        elif body is not None:
            hdr['Content-Type'] = 'application/json'
            data = body if isinstance(body, bytes) else json.dumps(body).encode()
        try:
            reply = self.http.open(Request(url, data, hdr, method=method), timeout=timeout)
        except HTTPError as error:
            reply = error
        if stream and reply.status == 200 and expected in (200, None):
            return reply
        with reply:
            raw = reply.read()
            if reply.headers.get_content_type() == 'application/json' and raw:
                data = json.loads(raw)
            else:
                data = raw.decode(errors='replace')
            statuses = (expected,) if isinstance(expected, int) else expected
            if statuses is not None and reply.status not in statuses:
                code = data.get('error') if isinstance(data, dict) else None
                path = re.sub(r'(/invites/)[^/]+', r'\1<code>', urlsplit(url).path)
                raise AssertionError(f'{method} {path}: expected {expected}, '
                                     f'got {reply.status} ({code})')
            return reply.status, reply.headers, data


class SMTP(socketserver.StreamRequestHandler):
    """The only fake service: SMTP sink supporting the real mailer's STARTTLS."""
    def handle(self):
        self.request.settimeout(5)
        self.wfile.write(b'220 loopback SMTP sink\r\n')
        recipient = None
        while line := self.rfile.readline(8192):
            verb = line.split(None, 1)[0].upper() if line.strip() else b''
            if verb == b'EHLO':
                self.wfile.write(b'250-loopback\r\n250 STARTTLS\r\n')
            elif verb == b'STARTTLS':
                self.wfile.write(b'220 go ahead\r\n')
                self.connection = self.server.ctx.wrap_socket(self.connection, server_side=True)
                self.rfile.close()
                self.wfile.close()
                self.rfile = self.connection.makefile('rb')
                self.wfile = self.connection.makefile('wb', buffering=0)
            elif verb == b'RCPT':
                recipient = line.split(b'<', 1)[1].split(b'>', 1)[0].decode()
                self.wfile.write(b'250 ok\r\n')
            elif verb == b'DATA':
                self.wfile.write(b'354 finish with a dot\r\n')
                message = []
                while (line := self.rfile.readline(8192)) and line != b'.\r\n':
                    message.append(line)
                match = re.search(rb'Your Megamind login code: (\d{6})', b''.join(message))
                if match and recipient:
                    self.server.codes[recipient] = match[1].decode()
                self.wfile.write(b'250 captured\r\n')
            elif verb == b'QUIT':
                self.wfile.write(b'221 bye\r\n')
                return
            else:
                self.wfile.write(b'250 ok\r\n')


class GitHub(BaseHTTPRequestHandler):
    repo = {'id': 501, 'name': '.Hello__World', 'owner': {'login': 'directory-fixture'}}
    token = 'fake-installation-token'

    def log_message(self, *args):
        pass  # No request logging.

    def reply(self, body):
        payload = json.dumps(body).encode()
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_POST(self):
        self.rfile.read(int(self.headers.get('Content-Length', '0')))
        if (self.path != '/app/installations/7/access_tokens' or
                not self.headers.get('Authorization', '').startswith('Bearer ey')):
            self.send_error(401)
            return
        self.reply({'token': self.token})

    def do_GET(self):
        if (urlsplit(self.path).path != '/installation/repositories' or
                self.headers.get('Authorization') != 'Bearer ' + self.token):
            self.send_error(401)
            return
        repos = [self.repo] if self.server.created else []
        self.reply({'total_count': len(repos), 'repositories': repos})


class Harness:
    def __init__(self, work, stack):
        self.work = work
        self.stack = stack
        self.rows = []
        self.hubs = {}
        self.children = {}

    def case(self, name, fn):
        print(f'Running {name}', flush=True)
        try:
            result = fn()
        except BaseException:
            self.rows.append((name, 'FAIL'))
            raise
        self.rows.append((name, 'PASS'))
        return result

    def run(self, *args, cwd=None, cfg=None):
        return subprocess.run([str(x) for x in args], cwd=cwd, env=ENV | (cfg or {}),
                              stdout=subprocess.PIPE, check=True).stdout

    def build(self, binaries=('control', 'hub', 'broker'), ssh_fixture=True):
        dist = ROOT / 'server/internal/site/dist'
        site_overlay = {}
        if not dist.is_dir():
            # Satisfy go:embed without creating or deleting shared checkout
            # files while another runner is compiling the same package.
            source = Path(os.environ.get('MM_E2E_SITE_DIST', DIST)).resolve()
            site_overlay = {str(dist / f.relative_to(source)): str(f)
                            for f in source.rglob('*') if f.is_file()}
            if not site_overlay:
                placeholder = self.work / 'empty-site'
                placeholder.touch()
                site_overlay[str(dist / '.keep')] = str(placeholder)
        self.cert, self.key = self.work / 'tls.pem', self.work / 'tls.key'
        self.run('openssl', 'req', '-x509', '-newkey', 'ed25519', '-nodes', '-days', '1',
                 '-subj', '/CN=127.0.0.1', '-addext', 'subjectAltName=IP:127.0.0.1',
                 '-keyout', self.key, '-out', self.cert, '-batch')
        self.run('openssl', 'genpkey', '-algorithm', 'RSA', '-out', self.work / 'github.pem')
        for name in ('sync', 'oidc'):
            self.run('openssl', 'genpkey', '-algorithm', 'ED25519', '-out', self.work / f'{name}.pem')
        self.pub = base64.b64encode(self.run('openssl', 'pkey', '-in', self.work / 'sync.pem',
                                             '-pubout', '-outform', 'DER')[-32:]).decode()
        root = self.work / 'local_roots.go'
        root.write_text('''package main
import ("crypto/x509"; "os")
func init() {
    pem, err := os.ReadFile(os.Getenv("MM_E2E_CA")); if err != nil { panic(err) }
    roots := x509.NewCertPool(); if !roots.AppendCertsFromPEM(pem) { panic("missing fixture CA") }
    x509.SetFallbackRoots(roots)
}
''')
        # §3.2's production SSRF policy is intentional. A build-only overlay
        # replaces its address predicate with a *loopback-only* allowlist.
        # TLS and the HTTP handlers, worker, transport and auth are unchanged.
        control = ROOT / 'control/external.go'
        source = control.read_text()
        start, end = source.index('func publicIP('), source.index('\ntype lookupIP ')
        external = self.work / 'external.go'
        external.write_text(source[:start] + '''func publicIP(ip netip.Addr) bool {
    return ip == netip.MustParseAddr("127.0.0.1")
}
''' + source[end:])
        for name, cwd, pkg, main_dir in (
            ('control', ROOT / 'control', '.', ROOT / 'control'),
            ('hub', ROOT / 'server', './internal/cmd/hub', ROOT / 'server/internal/cmd/hub'),
            ('broker', ROOT / 'broker', '.', ROOT / 'broker'),
        ):
            if name not in binaries:
                continue
            overlay = {str(main_dir / 'zz_local_e2e_roots.go'): str(root)}
            if name == 'control':
                overlay[str(control)] = str(external)
            if name == 'hub':
                overlay.update(site_overlay)
                github = self.work / 'github_loopback.go'
                github.write_text('''package megamind
import ("net/url"; "os")
func init() {
    raw := os.Getenv("MM_E2E_GITHUB_API")
    if raw == "" { return }
    u, err := url.Parse(raw)
    if err != nil || u.Scheme != "https" || u.Hostname() != "127.0.0.1" { panic("fixture GitHub must be loopback HTTPS") }
    omniGitHubAPI = raw
}
''')
                overlay[str(ROOT / 'server/internal/megamind/zz_local_e2e_github.go')] = str(github)
            overlay_path = self.work / f'{name}-overlay.json'
            overlay_path.write_text(json.dumps({'Replace': overlay}))
            self.run('go', 'build', '-tags', 'testing', '-overlay', overlay_path,
                     '-o', self.work / name, pkg, cwd=cwd)
        self.run('go', 'build', '-o', self.work / 'proxy', HERE / 'proxy.go', cwd=ROOT / 'control')
        self.ssl = ssl.create_default_context(cafile=str(self.cert))
        if not ssh_fixture:
            return
        fixture_overlay = self.work / 'ssh-overlay.json'
        fixture_overlay.write_text(json.dumps({'Replace': {
            str(ROOT / 'broker/zz_directory_e2e_test.go'): str(HERE / 'ssh_fixture_test.go'),
        }}))
        self.run('go', 'test', '-c', '-tags', 'directory_e2e', '-overlay', fixture_overlay,
                 '-o', self.work / 'ssh-fixture', cwd=ROOT / 'broker')

    def start(self, name, exe, args=(), cfg=None, pipe=False):
        log = self.stack.enter_context((self.work / f'{name}.log').open('w+'))
        env = ENV | {'MM_E2E_CA': str(self.cert), 'GODEBUG': 'x509usefallbackroots=1'} | (cfg or {})
        proc = subprocess.Popen([str(self.work / exe), *args], cwd=self.work, env=env,
                                stdout=subprocess.PIPE if pipe else log, stderr=log, text=True)
        self.children[name] = proc

        def stop():
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
            if pipe:
                proc.stdout.close()
        self.stack.callback(stop)
        return proc

    def proxy(self, name):
        addr = f'127.0.0.1:{port()}'
        proc = self.start(f'{name}-tls', 'proxy', (self.cert, self.key, addr), pipe=True)
        origin = proc.stdout.readline().strip()
        require(origin.startswith('https://127.0.0.1:'), f'{name}: TLS ingress failed')
        return origin, addr

    def boot_control(self):
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(self.cert, self.key)
        self.smtp = self.stack.enter_context(socketserver.ThreadingTCPServer(('127.0.0.1', 0), SMTP))
        self.smtp.ctx, self.smtp.codes = ctx, {}
        thread = threading.Thread(target=self.smtp.serve_forever, daemon=True)
        thread.start()
        self.stack.callback(self.smtp.shutdown)
        self.site, addr = self.proxy('control')
        self.start('control', 'control', ('serve',), {
            'CONTROL_ISSUER': self.site, 'CONTROL_LISTEN': addr, 'CONTROL_FOUNDERS': FOUNDER,
            'CONTROL_DB': str(self.work / 'control.db'), 'SMTP_FROM': 'login@example.test',
            'SMTP_HOST': '127.0.0.1', 'SMTP_PORT': str(self.smtp.server_address[1]),
        })
        self.ready('control', self.site + '/health')

    def boot_ops_fixtures(self):
        self.broker, self.broker_addr = self.proxy('broker')
        self.broker_redirect = f'http://127.0.0.1:{port()}/callback'
        self.service_tokens = {slug: secrets.token_urlsafe(32) for slug in SLUGS}
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(self.cert, self.key)
        self.github = self.stack.enter_context(ThreadingHTTPServer(('127.0.0.1', 0), GitHub))
        self.github.created = False
        self.github.socket = ctx.wrap_socket(self.github.socket, server_side=True)
        threading.Thread(target=self.github.serve_forever, daemon=True).start()
        self.stack.callback(self.github.shutdown)
        self.github_url = f'https://127.0.0.1:{self.github.server_port}'
        self.webhook_secret = secrets.token_urlsafe(32)

    def boot_broker(self):
        fixture = self.start('ssh-fixture', 'ssh-fixture', ('-test.run=^TestDirectorySSHTarget$',),
                             {'MM_E2E_WORK': str(self.work)}, pipe=True)
        line = fixture.stdout.readline()
        require(line.startswith('['), 'SSH fixture did not publish VM targets')
        companies = [dict(id=s, label=s, issuer=self.hubs[s], prefix=PREFIXES[s],
                          mcp_url=self.hubs[s] + PREFIXES[s] + '/mcp') for s in SLUGS]
        self.start('broker', 'broker', cfg={
            'BROKER_PUBLIC_URL': self.broker, 'BROKER_LISTEN': self.broker_addr,
            'BROKER_DB': str(self.work / 'broker.db'), 'BROKER_REDIRECT_ALLOWLIST': self.broker_redirect,
            'BROKER_ENCRYPTION_KEY': base64.b64encode(secrets.token_bytes(32)).decode(),
            'BROKER_COMPANIES_JSON': json.dumps(companies), 'BROKER_VMS_JSON': line.strip(),
            'BROKER_HUB_SERVICE_TOKENS_JSON': json.dumps(self.service_tokens),
        })
        self.ready('broker', self.broker + '/healthz')

    def ready(self, name, url):
        def healthy():
            require(self.children[name].poll() is None, f'{name} exited during startup')
            return self.client().request('GET', url, None)[0] == 200
        until(healthy, f'{name} HTTP readiness')

    def client(self):
        return Client(self.ssl)

    def site_api(self, c, token, method, path, expected=200, **kw):
        return c.request(method, self.site + '/api' + path, expected, token=token, **kw)[2]

    def hub(self, c, slug, method, path, expected=200, **kw):
        return c.request(method, self.hubs[slug] + PREFIXES[slug] + path, expected, hub=True, **kw)

    def email_login(self, c, email):
        self.smtp.codes.pop(email, None)
        c.request('POST', self.site + '/login/send', form={'email': email})
        code = until(lambda: self.smtp.codes.pop(email, None), 'SMTP login code', 5)
        c.request('POST', self.site + '/login/verify', 303, form={'email': email, 'code': code})

    def desktop_consent(self, c, url):
        page = c.request('GET', url)[2]
        token = re.search(r'name="consent" value="([A-Za-z0-9_-]+)"', page)
        require(token, 'desktop consent form missing')
        return c.request('POST', self.site + '/authorize', 303, form={'consent': token[1]},
                         headers={'Origin': self.site})

    def login(self, c, email):
        self.email_login(c, email)
        redirect = f'http://127.0.0.1:{port()}/callback'
        state, nonce, verifier = (secrets.token_urlsafe(32) for _ in range(3))
        q = dict(client_id='megamind-app', redirect_uri=redirect, response_type='code',
                 state=state, nonce=nonce, scope='openid', code_challenge_method='S256',
                 code_challenge=b64(hashlib.sha256(verifier.encode()).digest()))
        _, headers, _ = self.desktop_consent(c, self.site + '/authorize?' + urlencode(q))
        location, params = split_callback(headers['Location'])
        require(location == redirect and params['state'] == state, 'desktop callback or state')
        tokens = c.request('POST', self.site + '/token', form=dict(
            grant_type='authorization_code', client_id='megamind-app', redirect_uri=redirect,
            code=params['code'], code_verifier=verifier))[2]
        token = tokens['access_token']
        return token, self.site_api(c, token, 'GET', '/me')['id']

    def register(self, c, token, slug, replacing=False, projects_v1=False):
        name = slug + "-replacement" if replacing else slug
        origin, addr = self.proxy(name)
        self.hubs[slug] = origin
        path = '/companies/' + slug
        reservation = self.site_api(c, token, 'POST', path + '/external', 202,
                                    body={'origin': origin, 'api_prefix': PREFIXES[slug]})
        db = str(self.work / (name + '-db'))
        cfg = {
            'MEGAMIND_TENANT': slug, 'MEGAMIND_API_PREFIX': PREFIXES[slug], 'APP_URL': origin,
            'MEGAMIND_PUBLIC_URL': origin,
            'MEGAMIND_DIRECTORY_URL': self.site, 'MEGAMIND_DIRECTORY_KEY': self.pub,
            'MEGAMIND_REGISTRATION_SECRET': reservation['registration_secret'],
            'MEGAMIND_TRUSTED_PROXY_CIDRS': '127.0.0.1/32',
            'MEGAMIND_ACCOUNT_LOGIN': '1', 'MEGAMIND_MEMBER_GATE': '1',
            'MEGAMIND_DEVICE_PREFS': '1', 'MEGAMIND_INBOX_OPEN_V2': '1',
            'MEGAMIND_INBOX_ELIGIBLE_ONLY': '1',
            'MEGAMIND_OAUTH_REDIRECT_ALLOWLIST': 'http://127.0.0.1:*,' + self.broker + '/oauth/hub-callback',
            'MEGAMIND_OPS_V1': '1', 'MEGAMIND_BROKER_OPS_URL': self.broker,
            'MEGAMIND_BROKER_SERVICE_TOKEN': self.service_tokens[slug],
        }
        if projects_v1:
            cfg['MEGAMIND_PROJECTS_V1'] = '1'
        cfg.update(getattr(self, 'hub_extra_env', {}))
        if slug == 'omni-test':
            cfg.update(MEGAMIND_PROJECTS_V1='1', MEGAMIND_GITHUB_APP_ID='42',
                       MEGAMIND_GITHUB_INSTALLATION_ID='7', MEGAMIND_GITHUB_ORG='directory-fixture',
                       MEGAMIND_GITHUB_WEBHOOK_SECRET=self.webhook_secret,
                       MEGAMIND_GITHUB_PRIVATE_KEY_FILE=str(self.work / 'github.pem'),
                       MM_E2E_GITHUB_API=self.github_url)
        self.hub_launch[name] = (('serve', '--http', addr, '--dir', db), cfg)
        self.start(name, 'hub', *self.hub_launch[name])
        self.ready(name, origin + '/api/health')
        if slug == 'arca-test':
            # Run the supported operator cutover command against the fixture DB.
            self.run(self.work / 'hub', 'megamind', 'enforce-directory', '--dir', db, cwd=self.work,
                     cfg={'MM_E2E_CA': str(self.cert)})
        return path + '/jobs/' + reservation['job']

    def register_hubs(self, c, token):
        self.hub_launch = {}
        jobs = {slug: self.register(c, token, slug) for slug in SLUGS}
        for slug, job in jobs.items():
            until(lambda: self.site_api(c, token, 'GET', job)['state'] == 'done',
                  f'{slug} external verification', 25)

    def companies(self, c, token, slugs, role):
        rows = self.site_api(c, token, 'GET', '/me/companies')
        require([row['slug'] for row in rows] == sorted(slugs), 'wrong company list')
        for row in rows:
            slug = row['slug']
            api = self.hubs[slug] + PREFIXES[slug]
            require(row['role'] == role and row['state'] == 'active' and
                    row['api_prefix'] == PREFIXES[slug] and row['mcp_url'] == api + '/mcp' and
                    row['events_url'] == api + '/events', 'incorrect directory metadata')

    def exchange(self, c, token, slug, role, replay=False):
        device = secrets.token_urlsafe(32)
        digest = hashlib.sha256(device.encode()).hexdigest()
        assertion = self.site_api(c, token, 'POST', f'/hubs/{slug}/exchange-assertion',
                                  body={'credential_hash': digest})['assertion']
        body = dict(assertion=assertion, credential_hash=digest, label='Local E2E Megamind')

        def try_exchange():
            status, _, response = self.hub(c, slug, 'POST', '/devices/exchange', (200, 403), body=body)
            if status == 403:
                require(response['error'] == 'not_a_member', 'unexpected exchange refusal')
            return response if status == 200 else None
        result = until(try_exchange, f'{slug} exchange after member sync')
        require(result['role'] == role and result['user'] and result['device_id'], 'device response')
        if replay:
            require(self.hub(c, slug, 'POST', '/devices/exchange', body=body)[2] == result,
                    'exchange retry did not return the first device')
            altered = body | {'credential_hash': '0' * 64}
            require(self.hub(c, slug, 'POST', '/devices/exchange', 401, body=altered)[2]['error']
                    == 'invalid_assertion', 'exchange with changed hash was not refused')
        return device, result['user']

    def oidc(self, c, slug, user):
        _, start, _ = self.hub(c, slug, 'GET', '/auth/oidc/start', 302)
        require(start['Location'].startswith(self.site + '/authorize?'), 'hub chose the wrong issuer')
        _, callback, _ = c.request('GET', start['Location'], 303)
        origin = self.hubs[slug] + PREFIXES[slug]
        require(callback['Location'].startswith(origin + '/auth/oidc/callback?'), 'wrong hub callback')
        path = callback['Location'][len(origin):]
        page = self.hub(c, slug, 'GET', path)[2]
        match = re.search(r'localStorage\.setItem\("pocketbase_auth",\s*JSON\.stringify\(\{token:\s*("[^"\n]+")', page)
        require(match is not None and user in page, 'missing local PocketBase login for linked user')
        token = json.loads(match[1])
        record = c.request('POST', self.hubs[slug] + '/api/collections/users/auth-refresh',
                           token=token, hub=True)[2]['record']
        require(record['id'] == user, 'OIDC PocketBase token resolved a different user')
        return token

    def invite(self, owner, owner_token, c, token, slug, email):
        invitation = self.site_api(owner, owner_token, 'POST', f'/companies/{slug}/invites', 201,
                                   body={'email': email, 'role': 'creator'})
        path = '/invites/' + invitation['code'] + '/accept'
        self.site_api(c, token, 'POST', path, 204)
        require(self.site_api(c, token, 'POST', path, 400)['error'] == 'invite_invalid',
                'accepted invite was reusable')

    def tool(self, c, slug, token, name, args, error=None):
        result = self.hub(c, slug, 'POST', '/mcp', token=token, body={
            'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
            'params': {'name': name, 'arguments': args},
        })[2]['result']
        payload = json.loads(result['content'][0]['text'])
        if error:
            require(result.get('isError') and payload['error']['code'] == error,
                    f'{name}: expected {error}')
        else:
            code = payload.get('error', {}).get('code')
            require(not result.get('isError'), f'{name}: {code}')
        return payload

    def hello(self, c, slug, token, **args):
        sid = str(uuid.uuid4())
        payload = dict(session_id=sid, label='Directory E2E', project_id='directory-e2e') | args
        self.tool(c, slug, token, 'hello', payload)
        return sid

    def route_item(self, c, slug, sender, recipient, user, os_name):
        project = 'directory-e2e'
        prefs = {'os': os_name, 'auto_open': 'projects', 'home_set': True}
        self.hub(c, slug, 'PUT', '/me/device-prefs', token=recipient, body=prefs)
        actual = self.hub(c, slug, 'GET', '/me/device-prefs', token=recipient)[2]
        require(actual == prefs, 'device preference did not round-trip')
        self.hello(c, slug, recipient, harness='desktop', features=['inbox_open_v2'])
        pi = self.hello(c, slug, sender, harness='pi', project_id=project, agent_protocol='v7')
        item = self.tool(c, slug, sender, 'request_create', {
            'from_session': pi, 'to': 'actor:pb:' + user,
            'title': 'Project review', 'body': 'Please review this item', 'request_id': str(uuid.uuid4()),
        })['id']

        def commands():
            return self.hub(c, slug, 'GET', '/device/commands', token=recipient)[2]['items']
        batch = until(commands, f'{slug} path-free desktop command')
        require(len(batch) == 1 and batch[0]['kind'] == 'inbox_open', 'expected one inbox_open')
        cmd = batch[0]
        require(cmd['args'] == dict(v=2, harness='pi', target='project:' + project,
                                    title='Megamind: Project review', inbox_item=item),
                'wrong inbox_open payload, or leaked cwd/prompt')
        require(not commands(), 'inbox_open was delivered more than once')
        spawned = self.hello(c, slug, recipient, harness='pi', project_id=project,
                             agent_protocol='v7', spawn_command=cmd['id'])
        reads = self.tool(c, slug, recipient, 'read', {'session_id': spawned, 'cursor': ''})['items']
        require([row for row in reads if row.get('reply_ref') == 'request:' + item], 'spawned Pi did not receive item')
        self.hub(c, slug, 'POST', '/me/requests/' + item + '/reply', token=recipient,
                 body={'status': 'accepted', 'result': 'Review received'})

    def sign(self, slug, method, path, body=b'', ts=None):
        ts = int(time.time()) if ts is None else ts
        msg = '\n'.join(['megamind-directory-v1', slug, method, PREFIXES[slug] + path,
                         str(ts), hashlib.sha256(body).hexdigest()]).encode()
        # Ed25519 pkeyutl requires a seekable input for one-shot signing.
        blob = self.work / 'signature-input'
        blob.write_bytes(msg)
        sig = self.run('openssl', 'pkeyutl', '-sign', '-rawin', '-inkey', self.work / 'sync.pem', '-in', blob)
        return {'Authorization': f'MegamindDirectory ts={ts},sig={base64.b64encode(sig).decode()}'}

    def member(self, c, slug, account):
        path = '/directory/members'
        # Differ between rapid reads to avoid hitting the stored GET replay.
        moment = max(getattr(self, 'last_read', 0) + 1, int(time.time()))
        self.last_read = moment
        rows = self.hub(c, slug, 'GET', path, headers=self.sign(slug, 'GET', path, ts=moment))[2]
        return next((row for row in rows if row['account'] == account), None)

    def signature_cases(self, c):
        slug = 'lumen'
        account = 'acc_abcdefghijklmnopqrst'
        path = '/directory/members/' + account
        body = json.dumps(dict(rev=1, email=FOUNDER, name='Collision', role='creator', state='active')).encode()
        now = int(time.time())

        def put(blob, header, status):
            return self.hub(c, slug, 'PUT', path, status, headers=header, body=blob)[2]
        require(put(body, self.sign(slug, 'PUT', path, body, now - 301), 401)['error']
                == 'stale_signature', 'stale signature refusal')
        first = self.sign(slug, 'PUT', path, body, now)
        require(put(body + b' ', first, 401)['error'] == 'bad_signature', 'body is not signed')
        blocked = put(body, first, 409)
        require(blocked['error'] == 'link_required' and self.member(c, slug, account) is None,
                'collision auto-linked or wrote a member')
        clean = body.replace(FOUNDER.encode(), b'signed-fixture@example.test')
        applied = put(clean, self.sign(slug, 'PUT', path, clean, now), 200)
        require(put(body, first, 409) == blocked, 'replay did not preserve the first refusal')
        removed = clean.replace(b'"rev": 1', b'"rev": 2').replace(b'"active"', b'"removed"')
        put(removed, self.sign(slug, 'PUT', path, removed, now), 200)
        require(put(clean, self.sign(slug, 'PUT', path, clean, now), 200) == applied,
                'signed replay did not return the original success')
        require(put(clean, self.sign(slug, 'PUT', path, clean, now + 1), 200) == {'stale': True, 'rev': 2},
                'fresh signature on older revision did not return stale')
        require(self.member(c, slug, account)['state'] == 'removed', 'replay restored tombstone')

    def oauth_grant(self, c, slug, browser):
        root = self.hubs[slug] + PREFIXES[slug]
        redirect = f'http://127.0.0.1:{port()}/callback'
        client_id = self.hub(c, slug, 'POST', '/oauth/register', 201, body={
            'client_name': 'Local E2E', 'redirect_uris': [redirect],
            'token_endpoint_auth_method': 'none', 'grant_types': ['authorization_code', 'refresh_token'],
        })[2]['client_id']
        state, verifier = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
        base = dict(client_id=client_id, resource=root + '/mcp')
        q = dict(base, redirect_uri=redirect, state=state, response_type='code',
                 code_challenge_method='S256', code_challenge=b64(hashlib.sha256(verifier.encode()).digest()))
        path = '/oauth/authorize?' + urlencode(q)
        self.hub(c, slug, 'GET', path)
        approved = self.hub(c, slug, 'POST', path, token=browser, form={'action': 'approve'})[2]
        location, query = split_callback(approved['redirect_uri'])
        require(location == redirect and query['state'] == state, 'hub OAuth callback or state')
        grant = self.hub(c, slug, 'POST', '/oauth/token', form=dict(
            base, grant_type='authorization_code', code=query['code'], redirect_uri=redirect,
            code_verifier=verifier))[2]
        refresh = dict(base, grant_type='refresh_token', refresh_token=grant['refresh_token'])
        live = self.hub(c, slug, 'POST', '/oauth/token', form=refresh)[2]
        return dict(refresh, refresh_token=live['refresh_token'])

    def project_catalog(self, c, device, recipient, user):
        slug, project = 'omni-test', 'hello-world'

        def projects():
            return self.tool(c, slug, device, 'projects_list', {})['items']
        require(not projects(), 'new project already present')
        self.github.created = True
        body = json.dumps(dict(action='created', repository=GitHub.repo,
                               installation={'id': 7}, organization={'login': 'directory-fixture'})).encode()
        signature = 'sha256=' + hmac.new(self.webhook_secret.encode(), body, hashlib.sha256).hexdigest()
        self.hub(c, slug, 'POST', '/github/webhook', body=body,
                 headers={'X-GitHub-Event': 'repository', 'X-Hub-Signature-256': signature})
        rows = projects()
        require(len(rows) == 1 and rows[0]['id'] == project and not rows[0].get('hidden'),
                'webhook did not create the visible project with a normalized id')
        self.hub(c, slug, 'PUT', f'/projects/{project}/hidden', token=device, body={'hidden': True})
        rows = projects()
        require(len(rows) == 1 and rows[0]['id'] == project and rows[0].get('hidden') is True,
                'creator could not hide the project')
        self.hello(c, slug, recipient, harness='desktop', features=['inbox_open_v2'])
        pi = self.hello(c, slug, device, harness='pi', project_id=project, agent_protocol='v7')
        self.tool(c, slug, device, 'request_create', {
            'from_session': pi, 'to': 'actor:pb:' + user,
            'title': 'Hidden project review', 'body': 'Keep this queued for an existing session',
            'request_id': str(uuid.uuid4()),
        })
        require(not self.hub(c, slug, 'GET', '/device/commands', token=recipient)[2]['items'],
                'hidden project sent an auto-open command')

    def broker_login(self, c, user):
        slug = 'arca-test'
        browser = self.oidc(c, slug, user)
        redirect = self.broker_redirect
        client = c.request('POST', self.broker + '/oauth/register', 201, body={
            'client_name': 'Directory E2E', 'redirect_uris': [redirect],
            'token_endpoint_auth_method': 'none',
        })[2]['client_id']
        verifier, state = (secrets.token_urlsafe(32) for _ in range(2))
        q = dict(client_id=client, redirect_uri=redirect, response_type='code', state=state,
                 resource=self.broker + '/mcp', code_challenge_method='S256',
                 code_challenge=b64(hashlib.sha256(verifier.encode()).digest()))
        _, headers, _ = c.request('GET', self.broker + '/oauth/authorize?' + urlencode(q), 303)
        page = c.request('GET', headers['Location'])[2]
        fields = dict(re.findall(r'name="(flow|csrf)" value="([A-Za-z0-9_-]+)"', page))
        require(set(fields) == {'flow', 'csrf'}, 'broker OAuth company selection form')
        _, headers, _ = c.request('POST', self.broker + '/oauth/companies', 303,
                                  form=dict(fields, company=slug))
        hub_url = headers['Location']
        prefix = self.hubs[slug] + PREFIXES[slug]
        require(hub_url.startswith(prefix + '/oauth/authorize?'), 'broker selected wrong hub')
        approval = self.hub(c, slug, 'POST', hub_url[len(prefix):], token=browser,
                            form={'action': 'approve'})[2]
        cb = approval['redirect_uri']
        require(cb.startswith(self.broker + '/oauth/hub-callback?'), 'hub redirected outside broker')
        _, headers, _ = c.request('GET', cb, 303)
        c.request('GET', headers['Location'])
        _, headers, _ = c.request('POST', self.broker + '/oauth/companies', 303,
                                  form=dict(fields, action='confirm'))
        location, query = split_callback(headers['Location'])
        require(location == redirect and query['state'] == state, 'wrong broker OAuth callback')
        return c.request('POST', self.broker + '/oauth/token', form=dict(
            grant_type='authorization_code', client_id=client, redirect_uri=redirect,
            code=query['code'], code_verifier=verifier))[2]['access_token']

    def broker_tool(self, c, token, name, **args):
        reply = c.request('POST', self.broker + '/mcp', token=token, timeout=40, body={
            'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
            'params': {'name': name, 'arguments': args},
        })[2]['result']
        return bool(reply.get('isError')), reply['content'][0]['text']

    def vm_access(self, c, token):
        error, payload = self.broker_tool(c, token, 'vms')
        require(not error and [vm['id'] for vm in json.loads(payload)['vms']] == ['arca-test:app'],
                'P3 did not see exactly the ARCA VM')
        error, _ = self.broker_tool(c, token, 'vm_exec', vm='omni-test:app', comando='printf directory-vm-ok')
        require(error, 'P3 could execute on the Omni VM')
        error, payload = self.broker_tool(c, token, 'vm_exec', vm='arca-test:app', comando='printf directory-vm-ok')
        require(not error, 'P3 ARCA vm_exec refused: ' + payload)
        result = json.loads(payload)
        require(result['exit_code'] == 0 and result['stdout'] == 'directory-vm-ok', 'short SSH exec did not succeed')

    def vm_revoked(self, c, token, running, started):
        error, payload = running.result(timeout=max(.01, 10 - (time.monotonic() - started)))
        require(error and 'cancelada' in payload, 'broker did not cancel running vm_exec')
        ended = self.work / 'vm-ended'
        # The fixture can create the file and then be descheduled before it
        # writes the outcome. Empty is not a published exit status.
        def exit_outcome():
            try:
                return ended.read_text()
            except FileNotFoundError:
                return ''
        outcome = until(exit_outcome, 'foreground process exit', max(.01, 10 - (time.monotonic() - started)))
        require(outcome == 'killed', f'foreground process did not die from the SSH lease: {outcome!r}')
        error, _ = self.broker_tool(c, token, 'vm_exec', vm='arca-test:app', comando='printf directory-vm-ok')
        require(error and time.monotonic() - started < 10, 'broker admitted P3 after removal or missed the deadline')

    def remove_and_rejoin(self, owner, owner_token, c, token, account, device, user, after_removal):
        slug = 'arca-test'
        browser = self.oidc(c, slug, user)
        refresh = self.oauth_grant(c, slug, browser)

        def refresh_denied():
            response = self.hub(c, slug, 'POST', '/oauth/token', 400, form=refresh)[2]
            require(response['error'] == 'invalid_grant', 'expected invalid_grant for revoked refresh token')

        old = self.member(c, slug, account)
        require(old['state'] == 'active', 'member was not active before removal')
        stream = self.hub(c, slug, 'GET', '/events', token=device, stream=True, timeout=10)
        with stream:
            require(stream.readline() == b': connected\n', 'SSE did not establish')
            started = time.monotonic()
            self.site_api(owner, owner_token, 'DELETE', f'/companies/{slug}/members/{account}', 204)

            def tombstone():
                row = self.member(c, slug, account)
                return row if row and row['state'] == 'removed' else None
            removed = until(tombstone, 'P3 tombstone', 10)
            require(old['rev'] < removed['rev'], 'removal did not advance revision')
            self.hub(c, slug, 'GET', '/me/device-prefs', DENIED, token=device)
            self.hub(c, slug, 'GET', '/events', DENIED, token=device)
            for line in stream:
                require(time.monotonic() - started < 10, 'P3 live SSE is still open')
            refresh_denied()
            require(time.monotonic() - started < 10, 'P3 credentials not refused within 10 s')
            after_removal(started)
        self.companies(c, token, (), 'creator')
        self.invite(owner, owner_token, c, token, slug, P3)
        new_device, new_user = self.exchange(c, token, slug, 'creator')
        new = self.member(c, slug, account)
        require(new['rev'] > removed['rev'] and new['state'] == 'active' and new_user == user,
                'rejoin did not preserve user and advance revision')
        self.hub(c, slug, 'GET', '/me/device-prefs', DENIED, token=device)
        self.hub(c, slug, 'GET', '/me/device-prefs', token=new_device)
        refresh_denied()

    def replace_lumen(self, owner, token, device, user):
        slug = 'lumen'
        old = self.hubs[slug]
        browser = self.oidc(owner, slug, user)
        stream = owner.http.open(Request(old + PREFIXES[slug] + '/events',
                                         headers={'Authorization': 'Bearer ' + device}), timeout=10)
        with stream:
            job = self.register(owner, token, slug, replacing=True)
            until(lambda: self.site_api(owner, token, 'GET', job)['state'] == 'done',
                  'replacement verified after old hub acknowledged', 25)
            require(len(stream.read(4096)) < 4096, 'old event stream did not close')
        def unavailable():
            owner.request('GET', old + PREFIXES[slug] + '/devices', 410, token=browser, hub=True)
            owner.request('POST', old + PREFIXES[slug] + '/mcp', 410, token=device, body={})
            owner.request('GET', old + PREFIXES[slug] + '/auth/oidc/start', 410)
        unavailable()
        self.children[slug].terminate()
        self.children[slug].wait(timeout=5)
        self.start(slug, 'hub', *self.hub_launch[slug])
        until(lambda: self.client().request('GET', old + PREFIXES[slug] + '/auth/oidc/start', None)[0] == 410,
              'retired hub restart retained disabled state')
        unavailable()
        self.exchange(owner, token, slug, 'owner')

    def personas(self):
        owner, creator, partner, guest = [self.client() for _ in range(4)]
        owner_token, _ = self.case('P1 email code + desktop PKCE', lambda: self.login(owner, FOUNDER))
        self.case('Register three real hubs', lambda: self.register_hubs(owner, owner_token))
        self.case('Boot real broker and loopback SSH targets', self.boot_broker)

        def enroll_owner():
            self.companies(owner, owner_token, SLUGS, 'owner')
            return {s: self.exchange(owner, owner_token, s, 'owner', replay=True) for s in SLUGS}
        devices = self.case('P1 lists and exchanges on all three hubs', enroll_owner)
        self.case('P1 hub browser OIDC', lambda: self.oidc(owner, 'arca-test', devices['arca-test'][1]))

        def enroll_person(c, email, slug):
            token, account = self.login(c, email)
            self.invite(owner, owner_token, c, token, slug, email)
            self.companies(c, token, (slug,), 'creator')
            return token, account, self.exchange(c, token, slug, 'creator')
        _, _, (device2, user2) = self.case('P2 accepts Omni-only invite', lambda: enroll_person(creator, P2, 'omni-test'))
        self.case('GitHub webhook creates normalized project; P2 hides it and stops auto-open', lambda: self.project_catalog(creator, device2, *devices['omni-test']))
        self.case('P2 project item -> one v2 command -> bound Pi',
                  lambda: self.route_item(creator, 'omni-test', device2, *devices['omni-test'], 'win32'))
        token3, id3, (device3, user3) = self.case('P3 accepts ARCA-only invite', lambda: enroll_person(partner, P3, 'arca-test'))

        def cross_company():
            denied = self.site_api(partner, token3, 'POST', '/hubs/omni-test/exchange-assertion', 403,
                                   body={'credential_hash': 'a' * 64})
            require(denied['error'] == 'not_a_member', 'P3 can get an Omni assertion')
            sid = self.hello(partner, 'arca-test', device3, harness='pi', project_id='cross-company')
            self.tool(partner, 'arca-test', device3, 'request_create', {
                'from_session': sid, 'to': 'actor:pb:' + user2, 'title': 'Not shared', 'body': 'No route',
                'request_id': str(uuid.uuid4()),
            }, error='not_found')
        self.case('P3 cannot reach P2 across companies', cross_company)
        self.case('P1 -> P3 project request and reply',
                  lambda: self.route_item(partner, 'arca-test', devices['arca-test'][0], device3, user3, 'linux'))

        def guest_zero():
            guest_token, _ = self.login(guest, P4)
            self.companies(guest, guest_token, (), 'creator')
            require(guest.hub_calls == 0, 'company-less persona made hub calls')
            return guest_token
        guest_token = self.case('P4 sees [] and makes zero hub calls', guest_zero)
        self.case('Signed sync: freshness, tampering, replay, link_required', lambda: self.signature_cases(owner))

        def invite_guest():
            self.invite(owner, owner_token, guest, guest_token, 'lumen', P4)
            self.companies(guest, guest_token, ('lumen',), 'creator')
            guest_device, _ = self.exchange(guest, guest_token, 'lumen', 'creator')
            self.route_item(guest, 'lumen', guest_device, *devices['lumen'], 'darwin')
            self.replace_lumen(owner, owner_token, *devices['lumen'])
        self.case('P4 joins Lumen without re-login; P1 gets Lumen item', invite_guest)
        broker_token = self.case('P3 links ARCA to broker over OAuth', lambda: self.broker_login(partner, user3))
        self.case('P3 executes on ARCA; Omni VMs invisible and inaccessible', lambda: self.vm_access(partner, broker_token))
        with ThreadPoolExecutor(max_workers=1) as worker:
            running = worker.submit(self.broker_tool, self.client(), broker_token, 'vm_exec',
                                    vm='arca-test:app', comando='exec sleep 30', timeout_segundos=35)
            def check_vm_removal(started):
                self.case('P3 broker revocation (<10 s): cancel foreground exec and refuse new exec',
                          lambda: self.vm_revoked(partner, broker_token, running, started))
            self.case('P3 long ARCA SSH command starts',
                      lambda: until((self.work / 'vm-started').exists, 'foreground command start', 5))
            self.case('P3 removal (<10 s): bearer/SSE 401/403, refresh 400 invalid_grant, higher-rev rejoin',
                      lambda: self.remove_and_rejoin(owner, owner_token, partner, token3, id3,
                                                     device3, user3, check_vm_removal))


def split_callback(url):
    base, _, query = url.partition('?')
    return base, {key: values[0] for key, values in parse_qs(query).items()}


def main():
    with tempfile.TemporaryDirectory(prefix='mm-directory-') as temp, contextlib.ExitStack() as stack:
        h = Harness(Path(temp), stack)
        try:
            h.case('Build real binaries and generate local TLS + Ed25519 keys', h.build)
            h.case('Control plane and SMTP sink', h.boot_control)
            h.boot_ops_fixtures()
            h.personas()
        except (AssertionError, OSError, ValueError, KeyError, FutureTimeout, subprocess.SubprocessError) as error:
            print(f'FAIL: {error}', flush=True)
            return 1
        finally:
            print('\nResult  Case')
            for name, status in h.rows:
                print(f'{status:6}  {name}')
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
