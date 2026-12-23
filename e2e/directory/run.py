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
FOUNDER = 'founder@example.test'
P2, P3, P4 = ('creator@example.test', 'partner@example.test', 'guest@example.test')
SLUGS = ('arca-test', 'omni-test', 'lumen')
PREFIXES = {slug: '/api/' + slug for slug in SLUGS}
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

    def signed_in(self, site):
        return self.request('GET', site + '/app', (200, 303))[0] == 200

    def request(self, method, url, expected=200, *, body=None, form=None, token=None,
                headers=None, stream=False, timeout=5):
        require(urlsplit(url).scheme == 'https' and urlsplit(url).hostname == '127.0.0.1',
                'refusing non-loopback HTTPS request')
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
                body = b''.join(message).decode(errors='replace')
                self.server.mails.append((recipient, body))
                match = re.search(r'Your Megamind login code: (\d{6})', body)
                if match and recipient:
                    self.server.codes[recipient] = match[1]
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
    overlay = {}  # more build-only replacements, {source file: file}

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

    def run(self, *args, cwd=None, cfg=None, check=True):
        return subprocess.run([str(x) for x in args], cwd=cwd, env=ENV | (cfg or {}),
                              stdout=subprocess.PIPE, check=check).stdout

    def make_cert(self):
        self.cert, self.key = self.work / 'tls.pem', self.work / 'tls.key'
        self.run('openssl', 'req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:prime256v1', '-nodes', '-days', '1',
                 '-subj', '/CN=127.0.0.1', '-addext', 'subjectAltName=IP:127.0.0.1,DNS:localhost',
                 '-keyout', self.key, '-out', self.cert, '-batch')

    def build(self, binaries=('megamind', 'broker'), ssh_fixture=True):
        if not hasattr(self, 'cert'):
            self.make_cert()
        self.run('openssl', 'genpkey', '-algorithm', 'RSA', '-out', self.work / 'github.pem')
        for name, module, pkg in (('megamind', ROOT / 'server', 'cmd/megamind'), ('broker', ROOT / 'broker', '.')):
            if name in binaries:
                self.go_build(name, module, pkg)
        self.run('go', 'build', '-o', self.work / 'proxy', HERE / 'proxy.go', cwd=ROOT / 'broker')
        self.ssl = ssl.create_default_context(cafile=str(self.cert))
        if not ssh_fixture:
            return
        fixture_overlay = self.work / 'ssh-overlay.json'
        fixture_overlay.write_text(json.dumps({'Replace': {
            str(ROOT / 'broker/zz_directory_e2e_test.go'): str(HERE / 'ssh_fixture_test.go'),
        }}))
        self.run('go', 'test', '-c', '-tags', 'directory_e2e', '-overlay', fixture_overlay,
                 '-o', self.work / 'ssh-fixture', cwd=ROOT / 'broker')

    def go_build(self, name, module, pkg, *flags):
        """Build a real binary. A build-only overlay adds local.go: the fixture's
        TLS root and its DNS. No source file or production check changes."""
        overlay = self.overlay | {str(module / pkg / 'zz_local_e2e.go'): str(HERE / 'local.go')}
        if name == 'megamind':
            github = self.work / 'github_loopback.go'
            github.write_text('''package megamind
import ("net/url"; "os")
func init() {
    raw := os.Getenv("MM_E2E_GITHUB_API")
    if raw == "" { return }
    u, err := url.Parse(raw)
    if err != nil || u.Scheme != "https" || u.Hostname() != "127.0.0.1" { panic("fixture GitHub must be loopback HTTPS") }
    GitHubAPI = raw
}
''')
            overlay[str(module / 'internal/megamind/zz_local_e2e_github.go')] = str(github)
        path = self.work / f'{name}-overlay.json'
        path.write_text(json.dumps({'Replace': overlay}))
        self.run('go', 'build', '-tags', 'testing', '-overlay', path, *flags, '-o', self.work / name, './' + pkg, cwd=module)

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

    def boot_smtp(self):
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(self.cert, self.key)
        self.smtp = self.stack.enter_context(socketserver.ThreadingTCPServer(('127.0.0.1', 0), SMTP))
        self.smtp.ctx, self.smtp.codes, self.smtp.mails = ctx, {}, []
        threading.Thread(target=self.smtp.serve_forever, daemon=True).start()
        self.stack.callback(self.smtp.shutdown)

    def boot_server(self, **extra):
        """One process, one empty data directory."""
        self.boot_smtp()
        self.site, addr = self.proxy('megamind')
        self.hubs = {slug: self.site for slug in SLUGS}
        self.data = self.work / 'data'
        self.server_env = {
            'MEGAMIND_URL': self.site, 'MEGAMIND_LISTEN': addr, 'MEGAMIND_DATA': str(self.data),
            'SMTP_FROM': 'login@example.test', 'SMTP_HOST': '127.0.0.1',
            'SMTP_PORT': str(self.smtp.server_address[1]),
        } | extra
        self.start_server()

    def start_server(self):
        self.start('megamind', 'megamind', ('serve',), self.server_env)
        self.ready('megamind', self.site + '/api/health')

    def stop_server(self):
        proc = self.children['megamind']
        proc.terminate()
        require(proc.wait(timeout=20) == 0, f'megamind exited with {proc.returncode} on SIGTERM')

    def megamind(self, *args):
        """The operator's command line, next to the running server."""
        return self.run(self.work / 'megamind', *args, cfg=self.server_env | {'MM_E2E_CA': str(self.cert)}).decode()

    def add_company(self, slug, owner=FOUNDER, name=None):
        out = self.megamind('company', 'add', slug, '--name', name or slug, '--owner', owner)
        return re.search(r'https://\S+/login/link/\S+', out)[0]

    def link_login(self, c, link):
        """Open a one-time sign-in link the way a person does: look, then press the button."""
        page = c.request('GET', link)[2]
        require('<form' in page and not c.signed_in(self.site), 'opening the link must not sign in by itself')
        c.request('POST', link, 303, form={}, headers={'Origin': self.site})

    def boot_ops_fixtures(self):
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
        return c.request(method, self.hubs[slug] + PREFIXES[slug] + path, expected, **kw)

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
        return self.desktop_tokens(c)

    def desktop_tokens(self, c):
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

    def server_settings(self):
        """What an operator sets for the fixtures. <COMPANY>_KEY is for one company."""
        self.broker, self.broker_addr = self.proxy('broker')
        env = {
            'MEGAMIND_OAUTH_REDIRECT_ALLOWLIST': 'http://127.0.0.1:*,' + self.broker + '/oauth/hub-callback',
            'MEGAMIND_BROKER_REDIRECTS': self.broker + '/oauth/site-callback',
            'MEGAMIND_VM_MEMBERS': '1', 'MEGAMIND_OPS_V1': '1', 'MEGAMIND_BROKER_OPS_URL': self.broker,
            'OMNI_TEST_GITHUB_APP_ID': '42', 'OMNI_TEST_GITHUB_INSTALLATION_ID': '7',
            'OMNI_TEST_GITHUB_ORG': 'directory-fixture', 'OMNI_TEST_GITHUB_WEBHOOK_SECRET': self.webhook_secret,
            'OMNI_TEST_GITHUB_PRIVATE_KEY_FILE': str(self.work / 'github.pem'),
            'MM_E2E_GITHUB_API': self.github_url,
        }
        for slug, token in self.service_tokens.items():
            env[slug.upper().replace('-', '_') + '_BROKER_SERVICE_TOKEN'] = token
        return env | getattr(self, 'server_extra_env', {})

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
        """Register a computer, as mm does after signing in."""
        device = secrets.token_urlsafe(32)
        body = {'credential_hash': hashlib.sha256(device.encode()).hexdigest(), 'label': 'Local E2E Megamind'}
        path = f'/me/companies/{slug}/devices'
        result = self.site_api(c, token, 'POST', path, body=body)
        require(result['role'] == role and result['user'] and result['device_id'], 'device response')
        if replay:
            require(self.site_api(c, token, 'POST', path, body=body) == result, 'a retry did not return the first device')
        return device, result['user']

    def old_mm_exchange(self, c, token, slug):
        """The two calls of mm up to 0.5.0 (server/internal/account/compat.go)."""
        device = secrets.token_urlsafe(32)
        digest = hashlib.sha256(device.encode()).hexdigest()
        assertion = self.site_api(c, token, 'POST', f'/hubs/{slug}/exchange-assertion',
                                  body={'credential_hash': digest})['assertion']
        body = dict(assertion=assertion, credential_hash=digest, label='Local E2E old mm')
        first = self.hub(c, slug, 'POST', '/devices/exchange', body=body)[2]
        require(self.hub(c, slug, 'POST', '/devices/exchange', body=body)[2] == first, 'exchange retry changed the device')
        require(self.hub(c, slug, 'POST', '/devices/exchange', 401, body=body | {'credential_hash': '0' * 64})[2]['error']
                == 'invalid_assertion', 'exchange with a changed hash was not refused')
        self.hub(c, slug, 'GET', '/me/device-prefs', token=device)
        return first['device_id']

    def invite(self, owner, owner_token, c, token, slug, email):
        invitation = self.site_api(owner, owner_token, 'POST', f'/companies/{slug}/invites', 201,
                                   body={'email': email, 'role': 'creator'})
        path = '/invites/' + invitation['code'] + '/accept'
        self.site_api(c, token, 'POST', path, 204)
        require(self.site_api(c, token, 'POST', path, 400)['error'] == 'invite_invalid',
                'accepted invite was reusable')

    def tool(self, c, slug, token, name, args, error=None, timeout=5):
        result = self.hub(c, slug, 'POST', '/mcp', token=token, timeout=timeout, body={
            'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
            'params': {'name': name, 'arguments': args},
        })[2]['result']
        payload = json.loads(result['content'][0]['text'])
        if error:
            require(result.get('isError') and payload['error']['code'] == error,
                    f'{name}: expected {error}')
        else:
            require(not result.get('isError'), f"{name}: {payload.get('error')}")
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
        # Only a computer with a folder for the project is asked to open a session.
        self.hello(c, slug, recipient, harness='desktop', features=['inbox_open_v2'], mapped_projects=[project])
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

    def approve_oauth(self, c, url, expected=303):
        '''The company's OAuth page, with the browser's own session.'''
        require('name="action"' in c.request('GET', url)[2], 'OAuth consent page')
        return c.request('POST', url, expected, form={'action': 'approve'}, headers={'Origin': self.site})[1]['Location']

    def oauth_grant(self, c, slug):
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
        location, query = split_callback(self.approve_oauth(c, root + path))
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
        self.hello(c, slug, recipient, harness='desktop', features=['inbox_open_v2'], mapped_projects=[project])
        pi = self.hello(c, slug, device, harness='pi', project_id=project, agent_protocol='v7')
        self.tool(c, slug, device, 'request_create', {
            'from_session': pi, 'to': 'actor:pb:' + user,
            'title': 'Hidden project review', 'body': 'Keep this queued for an existing session',
            'request_id': str(uuid.uuid4()),
        })
        require(not self.hub(c, slug, 'GET', '/device/commands', token=recipient)[2]['items'],
                'hidden project sent an auto-open command')

    def broker_login(self, c):
        slug = 'arca-test'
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
        cb = self.approve_oauth(c, hub_url)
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
                f'P3 did not see exactly the ARCA VM: {payload}')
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
        refresh = self.oauth_grant(c, slug)

        def refresh_denied():
            response = self.hub(c, slug, 'POST', '/oauth/token', 400, form=refresh)[2]
            require(response['error'] == 'invalid_grant', 'expected invalid_grant for revoked refresh token')

        stream = self.hub(c, slug, 'GET', '/events', token=device, stream=True, timeout=10)
        with stream:
            require(stream.readline() == b': connected\n', 'SSE did not establish')
            started = time.monotonic()
            self.site_api(owner, owner_token, 'DELETE', f'/companies/{slug}/members/{account}', 204)
            # Direct call, one process: refused as soon as the removal answered.
            self.hub(c, slug, 'GET', '/me/device-prefs', DENIED, token=device)
            self.hub(c, slug, 'GET', '/events', DENIED, token=device)
            for line in stream:
                require(time.monotonic() - started < 10, 'P3 live SSE is still open')
            refresh_denied()
            require(time.monotonic() - started < 10, 'P3 credentials not refused within 10 s')
            after_removal(started)
        self.companies(c, token, (), 'creator')
        self.site_api(c, token, 'POST', f'/me/companies/{slug}/devices', 403,
                      body={'credential_hash': 'a' * 64, 'label': 'Removed member'})
        self.invite(owner, owner_token, c, token, slug, P3)
        new_device, new_user = self.exchange(c, token, slug, 'creator')
        require(new_user == user, 'rejoin did not keep the user')
        self.hub(c, slug, 'GET', '/me/device-prefs', DENIED, token=device)
        self.hub(c, slug, 'GET', '/me/device-prefs', token=new_device)
        refresh_denied()

    def sign_out_everywhere(self, c, device, slug):
        """Ends the browser, the account tokens and every computer, in one call."""
        c.request('POST', self.site + '/logout-all', 303, form={}, headers={'Origin': self.site})
        require(not c.signed_in(self.site), 'browser still signed in')
        self.hub(c, slug, 'GET', '/me/device-prefs', DENIED, token=device)

    def close_company(self, owner, token, device, slug):
        self.site_api(owner, token, 'DELETE', '/companies/' + slug, 400, body={'confirm': 'other'})
        self.site_api(owner, token, 'DELETE', '/companies/' + slug, 204, body={'confirm': slug})
        self.hub(owner, slug, 'POST', '/mcp', 410, token=device, body={})
        require((self.data / 'companies' / slug / 'data.db').exists(), 'the company file was deleted')

    def personas(self):
        owner, creator, partner, guest = [self.client() for _ in range(4)]
        for slug in SLUGS:
            self.case(f'Company {slug}: one command, running server', lambda: self.add_company(slug))
        owner_token, _ = self.case('P1 email code + desktop PKCE', lambda: self.login(owner, FOUNDER))
        self.case('Boot real broker and loopback SSH targets', self.boot_broker)

        def enroll_owner():
            self.companies(owner, owner_token, SLUGS, 'owner')
            return {s: self.exchange(owner, owner_token, s, 'owner', replay=True) for s in SLUGS}
        devices = self.case('P1 lists three companies and registers a computer in each', enroll_owner)
        self.case('mm up to 0.5.0 registers through the old pair of routes', lambda: self.old_mm_exchange(owner, owner_token, 'arca-test'))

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
            denied = self.site_api(partner, token3, 'POST', '/me/companies/omni-test/devices', 403,
                                   body={'credential_hash': 'a' * 64, 'label': 'Not a member'})
            require(denied['error'] == 'not_a_member', 'P3 can register in Omni')
            self.hub(partner, 'omni-test', 'GET', '/me/device-prefs', DENIED, token=device3)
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
            return guest_token
        guest_token = self.case('P4 without a company sees []', guest_zero)

        def invite_guest():
            self.invite(owner, owner_token, guest, guest_token, 'lumen', P4)
            self.companies(guest, guest_token, ('lumen',), 'creator')
            guest_device, _ = self.exchange(guest, guest_token, 'lumen', 'creator')
            self.route_item(guest, 'lumen', guest_device, *devices['lumen'], 'darwin')
            return guest_device
        guest_device = self.case('P4 joins Lumen without re-login; P1 gets Lumen item', invite_guest)
        self.case('P4 signs out everywhere', lambda: self.sign_out_everywhere(guest, guest_device, 'lumen'))
        broker_token = self.case('P3 links ARCA to broker over OAuth', lambda: self.broker_login(partner))
        self.case('P3 executes on ARCA; Omni VMs invisible and inaccessible', lambda: self.vm_access(partner, broker_token))
        with ThreadPoolExecutor(max_workers=1) as worker:
            running = worker.submit(self.broker_tool, self.client(), broker_token, 'vm_exec',
                                    vm='arca-test:app', comando='exec sleep 30', timeout_segundos=35)
            def check_vm_removal(started):
                self.case('P3 broker revocation (<10 s): cancel foreground exec and refuse new exec',
                          lambda: self.vm_revoked(partner, broker_token, running, started))
            self.case('P3 long ARCA SSH command starts',
                      lambda: until((self.work / 'vm-started').exists, 'foreground command start', 5))
            self.case('P3 removal: bearer and SSE refused at once, refresh 400 invalid_grant, rejoin keeps the user',
                      lambda: self.remove_and_rejoin(owner, owner_token, partner, token3, id3,
                                                     device3, user3, check_vm_removal))
        self.case('P1 closes Lumen: 410, its file stays', lambda: self.close_company(owner, owner_token, devices['lumen'][0], 'lumen'))


def split_callback(url):
    base, _, query = url.partition('?')
    return base, {key: values[0] for key, values in parse_qs(query).items()}


def main():
    with tempfile.TemporaryDirectory(prefix='mm-directory-') as temp, contextlib.ExitStack() as stack:
        h = Harness(Path(temp), stack)
        try:
            h.case('Build real binaries and generate a local TLS certificate', h.build)
            h.boot_ops_fixtures()
            h.case('One server and an SMTP sink', lambda: h.boot_server(**h.server_settings()))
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
