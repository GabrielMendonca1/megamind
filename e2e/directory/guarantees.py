"""Owner guarantees G1-G6, black box, offline, one machine.

Real control plane (site), real hubs, real broker and two real `mm` daemons
(Alice and Bob, separate MEGAMIND_HOME and HOME), driven only through mm's
local API and MCP (`POST {mm}/mcp`, `/v1/...`), the broker's MCP and the hub's
HTTP surface. Reuses the directory harness (run.py, mm.py) for TLS, login,
invitations and the broker OAuth link.

    e2e/directory/guarantees.sh            all guarantees
    MM_G_ONLY=G1,G2 e2e/directory/guarantees.sh
    MM_G_HOLD=1 ...                        boot, print the fixture, wait for Enter

A guarantee that fails today stays in the file as XFAIL with the reason (the
product gap, with file:line); it does not fail the run. Every other check of
that guarantee still runs and must pass. When the product is fixed the gap
disappears and the guarantee reports PASS by itself. FAIL (exit 1) means a
hard check broke: a regression or a harness problem.

MM_G_FLAGS=default runs the hubs without the production routing flags
(PRODUCTION_HUB_FLAGS below) to show what the code does by default.

Owner (Gabriel), verbatim:
  "o endereçamento tem que ser excepcional ... 100% de previsao"
  "Pra caixa de entrada tem que cair numa sessão. Caixa de entrada ninguém lê"
  "Tem que chegar como se fosse eu falando mesmo E obviamente o duete só vai
   controlar as minhas sessões"
  "megamind local e o Megamind cross machine ... comunicar local entre sessões
   na própria máquina, isso é perfeito"
"""
import base64
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
import traceback
from urllib.parse import urlencode, urlsplit
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
import run as base  # noqa: E402
import mm as mmh  # noqa: E402
from run import FOUNDER, P2, P3, P4, b64, port, require, split_callback, until  # noqa: E402

CO = 'arca-test'      # the company everyone but Carol is in
OTHER = 'lumen'       # another company: Carol only (Alice owns it)
SLUGS = (CO, OTHER)


class XFail(Exception):
    """A guarantee the product does not meet today (reason = the bug)."""


def expect(condition, reason):
    """Like require, but marks a known product gap instead of a harness error."""
    if not condition:
        raise XFail(reason)


class Person:
    def __init__(self, h, name, email):
        self.h, self.name, self.email = h, name, email
        self.browser = h.client()
        self.token, self.account = h.login(self.browser, email)
        self.home = h.work / f'home-{name}'
        self.root = self.home / '.config' / 'megamind'
        self.home.mkdir()
        self.env = {
            'HOME': str(self.home), 'MEGAMIND_HOME': str(self.root), 'MEGAMIND_DIRECTORY_URL': h.site,
            'MEGAMIND_VAULT': 'file', 'MEGAMIND_AGENT_COMMAND': str(h.agent), 'MEGAMIND_DESK': 'off',
            'MM_E2E_AGENT_OUT': str(h.agent_out), 'MEGAMIND_TEST_CA': str(h.cert),
        }

    # -- mm process and login
    def start_mm(self):
        self.h.start('mm-' + self.name, 'mm', ('daemon',), self.env)
        until(lambda: (self.root / 'mm' / 'api.json').exists(), f'{self.name} mm local API', 15)

    def mm(self, *args):
        return self.h.run(self.h.work / 'mm', *args, cfg=self.env).decode()

    def login_mm(self):
        proc = subprocess.Popen([str(self.h.work / 'mm'), 'login', '--no-browser'], env=base.ENV | self.env,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            url = ''
            while not url.startswith('https://'):
                line = proc.stdout.readline()
                require(line, f'{self.name}: mm login printed no URL')
                url = line.strip()
            _, headers, _ = self.h.desktop_consent(self.browser, url)
            with base.build_opener(base.ProxyHandler({})).open(headers['Location'], timeout=5) as reply:
                require(reply.status == 200, 'mm loopback refused the callback')
            _, err = proc.communicate(timeout=30)
            require(proc.returncode == 0, f'{self.name}: mm login failed: {err.strip()}')
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()

    def companies(self):
        return {row['slug']: row for row in json.loads(self.mm('companies', '--json'))}

    def wait_enrolled(self, slugs):
        until(lambda: all(self.companies().get(s, {}).get('enrolled') for s in slugs), f'{self.name} enrolled in {slugs}', 40)
        until(lambda: all(self.companies()[s].get('stream') == 'sse' for s in slugs), f'{self.name} hub streams', 20)
        folder = self.root / 'accounts' / self.account / 'companies'
        self.bearer = {s: (folder / f'{s}.token').read_text().strip() for s in slugs}

    # -- mm local API
    def local(self, method, path, body=None, expected=200, timeout=40):
        endpoint = json.loads((self.root / 'mm' / 'api.json').read_text())
        conn = http.client.HTTPConnection(urlsplit(endpoint['url']).netloc, timeout=timeout)
        try:
            headers = {'Authorization': 'Bearer ' + endpoint['token'], 'Megamind-Account': self.account}
            data = None
            if body is not None:
                data = json.dumps(body)
                headers['Content-Type'] = 'application/json'
            conn.request(method, path, body=data, headers=headers)
            reply = conn.getresponse()
            raw = reply.read()
            statuses = (expected,) if isinstance(expected, int) else expected
            require(statuses is None or reply.status in statuses,
                    f'{self.name} {method} {path}: HTTP {reply.status} {raw[:300]!r}')
            out = json.loads(raw) if raw else None
            return (reply.status, out) if statuses is None else out
        finally:
            conn.close()

    def mcp(self, name, args):
        """One tools/call on mm's MCP (what Pi, Claude Code and Codex use)."""
        reply = self.local('POST', '/mcp', {'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
                                            'params': {'name': name, 'arguments': args}})
        require('result' in reply, f'{name}: JSON-RPC error {reply}')
        result = reply['result']
        text = result['content'][0]['text'] if result.get('content') else 'null'
        try:
            payload = json.loads(text)
        except ValueError:
            payload = text
        return bool(result.get('isError')), payload

    def ok(self, name, args):
        err, out = self.mcp(name, args)
        require(not err, f'{self.name} {name}: {out}')
        return out

    def open(self, folder, label, harness='pi'):
        sid = str(uuid.uuid4())
        out = self.local('POST', '/v1/sessions', {'session_id': sid, 'cwd': str(folder), 'pid': os.getpid(),
                                                   'harness': harness, 'label': label})
        return sid, out

    def close(self, sid):
        self.local('DELETE', '/v1/sessions/' + sid, expected=204)

    def deliveries(self, sid, wait_s=0, ack=True):
        """What reaches the session's model (amendment 10). Acknowledged like a client does."""
        out = self.local('GET', f'/v1/sessions/{sid}/deliveries?wait_s={wait_s}&notices=1', timeout=wait_s + 30)
        if ack and out.get('token'):
            self.local('POST', f'/v1/sessions/{sid}/deliveries/ack', {'token': out['token']}, expected=204)
        return out.get('items', []), out.get('notices', [])

    def drain(self, sid):
        """Acknowledge everything already outstanding (e.g. hub welcome items)."""
        for _ in range(10):
            items, _ = self.deliveries(sid, 0)
            if not items:
                return

    def wait_item(self, sid, marker, seconds=20):
        """Collect deliveries for sid until one contains marker; return all collected."""
        got = []
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            items, _ = self.deliveries(sid, 3)
            got += items
            if any(marker in json.dumps(i) for i in items):
                return got
        return got


def mentions(items, marker):
    return [i for i in items if marker in json.dumps(i)]


# The hub flags production runs with (megamind-ops deploy/hubs/{arca,omni}.env.example
# and docs/infra/hub-*.md: the last four live in the VM's .env). run.py already
# sets MEGAMIND_INBOX_OPEN_V2, MEGAMIND_PROJECTS_V1 and MEGAMIND_INBOX_ELIGIBLE_ONLY.
PRODUCTION_HUB_FLAGS = {
    'MEGAMIND_STRICT_ADDRESSING': '1', 'MEGAMIND_PERSON_INBOX_FIRST': '1', 'MEGAMIND_SPACE_SESSIONS': '1',
    'MEGAMIND_COLLAB_V7': '1', 'MEGAMIND_HIDDEN_SESSIONS': '1',
}


class G(mmh.MM):
    hub_extra_env = PRODUCTION_HUB_FLAGS if os.environ.get('MM_G_FLAGS', 'production') == 'production' else {}

    def boot_control(self):
        # As run.py, plus the broker as an OAuth client of the site (personal area).
        import ssl
        import socketserver
        import threading
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(self.cert, self.key)
        self.smtp = self.stack.enter_context(socketserver.ThreadingTCPServer(('127.0.0.1', 0), base.SMTP))
        self.smtp.ctx, self.smtp.codes = ctx, {}
        threading.Thread(target=self.smtp.serve_forever, daemon=True).start()
        self.stack.callback(self.smtp.shutdown)
        self.site, addr = self.proxy('control')
        self.broker, self.broker_addr = self.proxy('broker')
        self.start('control', 'control', ('serve',), {
            'CONTROL_ISSUER': self.site, 'CONTROL_LISTEN': addr, 'CONTROL_FOUNDERS': FOUNDER,
            'CONTROL_DB': str(self.work / 'control.db'), 'SMTP_FROM': 'login@example.test',
            'SMTP_HOST': '127.0.0.1', 'SMTP_PORT': str(self.smtp.server_address[1]),
            'CONTROL_BROKER_REDIRECTS': self.broker + '/oauth/site-callback',
        })
        self.ready('control', self.site + '/health')

    def boot_ops_fixtures(self):
        # run.py's version without a second broker ingress (boot_control made it).
        import ssl
        import threading
        self.broker_redirect = f'http://127.0.0.1:{port()}/callback'
        self.service_tokens = {slug: secrets.token_urlsafe(32) for slug in base.SLUGS}
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(self.cert, self.key)
        self.github = self.stack.enter_context(base.ThreadingHTTPServer(('127.0.0.1', 0), base.GitHub))
        self.github.created = False
        self.github.socket = ctx.wrap_socket(self.github.socket, server_side=True)
        threading.Thread(target=self.github.serve_forever, daemon=True).start()
        self.stack.callback(self.github.shutdown)
        self.github_url = f'https://127.0.0.1:{self.github.server_port}'
        self.webhook_secret = secrets.token_urlsafe(32)

    def boot_broker_g(self):
        companies = [dict(id=s, label=s, issuer=self.hubs[s], prefix=base.PREFIXES[s],
                          mcp_url=self.hubs[s] + base.PREFIXES[s] + '/mcp') for s in SLUGS]
        self.start('broker', 'broker', cfg={
            'BROKER_PUBLIC_URL': self.broker, 'BROKER_LISTEN': self.broker_addr,
            'BROKER_DB': str(self.work / 'broker.db'), 'BROKER_REDIRECT_ALLOWLIST': self.broker_redirect,
            'BROKER_ENCRYPTION_KEY': base64.b64encode(secrets.token_bytes(32)).decode(),
            'BROKER_COMPANIES_JSON': json.dumps(companies), 'BROKER_VMS_JSON': '[]',
            'BROKER_HUB_SERVICE_TOKENS_JSON': json.dumps({s: self.service_tokens[s] for s in SLUGS}),
            'BROKER_SITE_ISSUER': self.site,
        })
        self.ready('broker', self.broker + '/healthz')

    def boot_g(self):
        self.hub_launch = {}
        self.alice = Person(self, 'alice', FOUNDER)
        jobs = {slug: self.register(self.alice.browser, self.alice.token, slug, projects_v1=True) for slug in SLUGS}
        for slug, job in jobs.items():
            until(lambda: self.site_api(self.alice.browser, self.alice.token, 'GET', job)['state'] == 'done',
                  f'{slug} external verification', 25)
        self.bob = Person(self, 'bob', P3)
        self.carol = Person(self, 'carol', P4)
        self.dana = Person(self, 'dana', P2)
        self.invite(self.alice.browser, self.alice.token, self.bob.browser, self.bob.token, CO, P3)
        self.invite(self.alice.browser, self.alice.token, self.dana.browser, self.dana.token, CO, P2)
        self.invite(self.alice.browser, self.alice.token, self.carol.browser, self.carol.token, OTHER, P4)
        self.boot_broker_g()
        for p, slugs in ((self.alice, SLUGS), (self.bob, (CO,)), (self.carol, (OTHER,))):
            p.start_mm()
            p.login_mm()
            p.wait_enrolled(slugs)
        # Two projects of the company, mapped to folders on each machine.
        self.projects = {}
        for repo in ('alpha', 'beta'):
            self.projects[repo] = self.hub(self.client(), CO, 'POST', '/projects', token=self.alice.bearer[CO],
                                           body={'repo_url': f'https://github.com/local-fixture/{repo}'})[2]['id']
        self.folders = {}
        for p in (self.alice, self.bob):
            for repo, project in self.projects.items():
                folder = self.work / f'{p.name}-{repo}'
                folder.mkdir()
                p.local('PUT', f'/v1/companies/{CO}/projects/{project}/folder', {'folder': str(folder)})
                self.folders[p.name, repo] = folder
            personal = self.work / f'{p.name}-personal'
            personal.mkdir()
            self.folders[p.name, 'personal'] = personal
        carol_lumen = self.hub(self.client(), OTHER, 'POST', '/projects', token=self.carol.bearer[OTHER],
                               body={'repo_url': 'https://github.com/local-fixture/gamma'})[2]['id']
        folder = self.work / 'carol-gamma'
        folder.mkdir()
        self.carol.local('PUT', f'/v1/companies/{OTHER}/projects/{carol_lumen}/folder', {'folder': str(folder)})
        self.folders['carol', 'gamma'] = folder

    # -- hub operator access (fixture only): a superuser made with the hub's own CLI
    def superuser(self, slug):
        if not hasattr(self, '_su'):
            self._su = {}
        if slug not in self._su:
            password = secrets.token_hex(16)
            self.run(self.work / 'hub', 'superuser', 'upsert', 'root@guarantees.test', password,
                     '--dir', self.work / f'{slug}-db', cfg={'MM_E2E_CA': str(self.cert)})
            self._su[slug] = self.client().request('POST', self.hubs[slug] + '/api/collections/_superusers/auth-with-password',
                                                   body={'identity': 'root@guarantees.test', 'password': password})[2]['token']
        return self._su[slug]

    def superuser_rows(self, slug, collection, filter_):
        return self.client().request('GET', self.hubs[slug] + f'/api/collections/{collection}/records?perPage=200&filter='
                                     + base.urlencode({'f': filter_})[2:], token=self.superuser(slug))[2]['items']

    def superuser_patch(self, slug, collection, record, body):
        return self.client().request('PATCH', self.hubs[slug] + f'/api/collections/{collection}/records/{record}',
                                     token=self.superuser(slug), body=body)[2]

    # -- the Duet: the real broker, linked to one company and to the person's site account
    def duet_login(self, person, slug):
        c = person.browser
        browser = self.oidc(c, slug, person.companies()[slug]['user'])
        redirect = self.broker_redirect
        client = c.request('POST', self.broker + '/oauth/register', 201, body={
            'client_name': 'Guarantees Duet', 'redirect_uris': [redirect], 'token_endpoint_auth_method': 'none'})[2]['client_id']
        verifier, state = (secrets.token_urlsafe(32) for _ in range(2))
        q = dict(client_id=client, redirect_uri=redirect, response_type='code', state=state, resource=self.broker + '/mcp',
                 code_challenge_method='S256', code_challenge=b64(hashlib.sha256(verifier.encode()).digest()))
        _, headers, _ = c.request('GET', self.broker + '/oauth/authorize?' + urlencode(q), 303)
        companies_page = headers['Location']
        page = c.request('GET', companies_page)[2]
        fields = dict(re.findall(r'name="(flow|csrf)" value="([A-Za-z0-9_-]+)"', page))
        require(set(fields) == {'flow', 'csrf'}, 'broker company selection form')
        # Link the company hub (the person's own hub login approves).
        _, headers, _ = c.request('POST', self.broker + '/oauth/companies', 303, form=dict(fields, company=slug))
        prefix = self.hubs[slug] + base.PREFIXES[slug]
        approval = self.hub(c, slug, 'POST', headers['Location'][len(prefix):], token=browser, form={'action': 'approve'})[2]
        _, headers, _ = c.request('GET', approval['redirect_uri'], 303)
        c.request('GET', headers['Location'])
        # Link the site account ("Conta Megamind": the personal area).
        _, headers, _ = c.request('POST', self.broker + '/oauth/companies', 303, form=dict(fields, company='__conta'))
        require(headers['Location'].startswith(self.site + '/authorize?'), 'broker did not send the account link to the site')
        _, headers, _ = self.desktop_consent(c, headers['Location'])
        require(headers['Location'].startswith(self.broker + '/oauth/site-callback?'), 'site did not return to the broker')
        _, headers, _ = c.request('GET', headers['Location'], 303)
        c.request('GET', headers['Location'])
        _, headers, _ = c.request('POST', self.broker + '/oauth/companies', 303, form=dict(fields, action='confirm'))
        location, query = split_callback(headers['Location'])
        require(location == redirect and query['state'] == state, 'wrong broker OAuth callback')
        token = c.request('POST', self.broker + '/oauth/token', form=dict(
            grant_type='authorization_code', client_id=client, redirect_uri=redirect,
            code=query['code'], code_verifier=verifier))[2]['access_token']
        self._duet = token
        return token

    def broker_rpc(self, token, method, params=None):
        body = {'jsonrpc': '2.0', 'id': 1, 'method': method}
        if params is not None:
            body['params'] = params
        return self.client().request('POST', self.broker + '/mcp', token=token, timeout=40, body=body)[2]

    def broker_tools(self, token):
        names = [t['name'] for t in self.broker_rpc(token, 'tools/list', {})['result']['tools']]
        print('  Duet tools:', ', '.join(sorted(names)), flush=True)
        return names

    def broker_call(self, token, name, args):
        reply = self.broker_rpc(token, 'tools/call', {'name': name, 'arguments': args})
        if 'result' not in reply:
            return True, json.dumps(reply)
        result = reply['result']
        return bool(result.get('isError')), result['content'][0]['text'] if result.get('content') else ''

    def fixture(self):
        return {'work': str(self.work), 'site': self.site, 'broker': self.broker, 'hubs': self.hubs,
                'prefixes': base.PREFIXES, 'cert': str(self.cert), 'projects': self.projects,
                'folders': {f'{k[0]}/{k[1]}': str(v) for k, v in self.folders.items()},
                'people': {p.name: {'root': str(p.root), 'home': str(p.home), 'account': p.account,
                                    'site_token': p.token, 'bearer': getattr(p, 'bearer', {})}
                           for p in (self.alice, self.bob, self.carol, self.dana)}}


def main():
    keep = os.environ.get('MEGAMIND_E2E_KEEP') == '1'
    only = {x.strip() for x in os.environ.get('MM_G_ONLY', '').split(',') if x.strip()}
    temp = tempfile.mkdtemp(prefix='mm-guarantees-')
    results = []
    harness_failed = False
    with contextlib.ExitStack() as stack:
        stack.callback(lambda: None if keep or harness_failed else shutil.rmtree(temp, True))
        h = G(Path(temp), stack)
        # Headless Agents mm starts outlive the daemon by design (node/README.md); stop ours last.
        stack.callback(lambda: subprocess.run(['pkill', '-f', str(Path(temp).resolve()) + '/mm agent-host'], check=False))
        stack.callback(lambda: subprocess.run(['pkill', '-f', temp + '/mm agent-host'], check=False))
        try:
            h.case('build control, hub, broker and mm', lambda: (h.build(('control', 'hub', 'broker'), False), h.build_mm()))
            h.case('boot site, two hubs, broker; Alice, Bob and Carol on their own mm', lambda: (h.boot_control(), h.boot_ops_fixtures(), h.boot_g()))
        except Exception:  # noqa: BLE001
            traceback.print_exc()
            print(f'Workspace: {temp}', flush=True)
            harness_failed = True
            return 2
        if os.environ.get('MM_G_HOLD') == '1':
            Path('/tmp/megamind-intent').mkdir(exist_ok=True)
            Path('/tmp/megamind-intent/fixture.json').write_text(json.dumps(h.fixture(), indent=1))
            print('fixture held: /tmp/megamind-intent/fixture.json; touch /tmp/megamind-intent/release to stop', flush=True)
            release = Path('/tmp/megamind-intent/release')
            while not release.exists():
                time.sleep(1)
            release.unlink()
            return 0
        for name, fn in GUARANTEES:
            if only and name.split()[0] not in only:
                continue
            print(f'\n=== {name}', flush=True)
            try:
                detail = fn(h)
                results.append((name, 'PASS', detail or ''))
            except XFail as gap:
                results.append((name, 'XFAIL', str(gap)))
            except Exception as error:  # noqa: BLE001
                traceback.print_exc()
                results.append((name, 'FAIL', f'{type(error).__name__}: {error}'))
        print('\nResult  Guarantee')
        for name, status, detail in results:
            print(f'{status:6}  {name}')
            if detail:
                for line in str(detail).splitlines():
                    print(f'        {line}')
        if any(s == 'FAIL' or s == 'XPASS' for _, s, _ in results):
            harness_failed = True
            print(f'Workspace: {temp}', flush=True)
            return 1
    return 0


# ----------------------------------------------------------------- guarantees
#
# Each guarantee returns a short evidence string. Hard checks use require (a
# harness or product failure = FAIL). Known product gaps use Gaps: every hard
# check still runs, then the guarantee ends as XFAIL listing each gap.

class Gaps:
    def __init__(self):
        self.items = []

    def check(self, condition, reason):
        if not condition:
            self.items.append(reason)
        return condition

    def done(self, evidence):
        if self.items:
            raise XFail('\n'.join(['known gaps (product, not harness):'] + ['- ' + g for g in self.items] + ['evidence: ' + evidence]))
        return evidence


def hub_items(items):
    return [i for i in items if i.get('source') == 'hub']


def bodies(items):
    return [i.get('raw', {}).get('body') for i in items]


def g1_local(h):
    """Session A -> session B on the same machine: B only, exactly once; A gets B's reply."""
    a, b, c = (h.alice.open(h.folders['alice', 'personal'], f'G1 local {n}')[0] for n in ('A', 'B', 'C'))
    for sid in (a, b, c):
        h.alice.drain(sid)
    sent = h.alice.ok('local_send', {'from_session_id': a, 'to_session_id': b, 'body': 'G1 ping'})
    got_b = h.alice.wait_item(b, 'G1 ping', 10)
    require(len(mentions(got_b, 'G1 ping')) == 1, f'B got the ping {len(mentions(got_b, "G1 ping"))} times: {got_b}')
    item = mentions(got_b, 'G1 ping')[0]
    require(item['source'] == 'local' and item['raw']['from_session_id'] == a, f'B: wrong sender {item}')
    again, _ = h.alice.deliveries(b, 2)
    require(not mentions(again, 'G1 ping'), f'B got the ping again after ack: {again}')
    for other in (a, c):
        require(not mentions(h.alice.deliveries(other, 1)[0], 'G1 ping'), 'the ping reached a session it was not for')
    h.alice.ok('local_send', {'from_session_id': b, 'to_session_id': a, 'body': 'G1 pong', 'reply_to': sent['id']})
    got_a = h.alice.wait_item(a, 'G1 pong', 10)
    pong = mentions(got_a, 'G1 pong')
    require(len(pong) == 1 and pong[0]['raw']['from_session_id'] == b and pong[0]['raw'].get('reply_to') == sent['id'],
            f'A: reply missing, duplicated or unthreaded: {got_a}')
    require(not mentions(h.alice.deliveries(c, 1)[0], 'G1 pong'), 'the reply reached C')
    for sid in (a, b, c):
        h.alice.close(sid)
    return f'local_send {sent["state"]}; B got 1 item ("{item["label"]}"); A got the reply_to={sent["id"]}'


def g2_cross_person(h):
    """Alice -> @bob in project alpha: one live Bob session of alpha, never beta, once; reply to the asking session."""
    gaps = Gaps()
    a1 = h.alice.open(h.folders['alice', 'alpha'], 'G2 Alice asking')[0]
    a2 = h.alice.open(h.folders['alice', 'alpha'], 'G2 Alice other')[0]
    b_alpha = h.bob.open(h.folders['bob', 'alpha'], 'G2 Bob alpha')[0]
    b_beta = h.bob.open(h.folders['bob', 'beta'], 'G2 Bob beta')[0]   # newest: wins a project-blind election
    for p, sid in ((h.alice, a1), (h.alice, a2), (h.bob, b_alpha), (h.bob, b_beta)):
        p.drain(sid)
    # a2 had the latest human input: a reply that ignored the thread would go there.
    h.alice.local('PUT', '/v1/sessions/' + a2, {'busy': False, 'last_input_at': time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())}, expected=204)
    out = h.alice.ok('send', {'session_id': a1, 'to': '@partner', 'body': 'G2 question for Bob', 'project_id': h.projects['alpha']})
    got = h.bob.wait_item(b_alpha, 'G2 question for Bob', 15)
    hits = mentions(got, 'G2 question for Bob')
    require(len(hits) == 1, f'Bob alpha got {len(hits)} copies: {out} {got}')
    item = hits[0]
    require(item['raw'].get('from_owner_id') and item['raw'].get('author_session') == a1, f'sender not attested: {item["raw"]}')
    require(not mentions(h.bob.deliveries(b_beta, 2)[0], 'G2 question'), 'the message reached Bob\'s beta session')
    require(not mentions(h.bob.deliveries(b_alpha, 2)[0], 'G2 question'), 'Bob alpha got it twice')
    # Bob answers in the thread. The id the model is shown in the label:
    shown = re.search(r'· id (\w+)$', item['label'])[1]
    err, by_label = h.bob.mcp('send', {'session_id': b_alpha, 'to': '@founder', 'body': 'G2 answer by label id', 'reply_to': shown})
    gaps.check(not err, f'reply_to=<the "id" printed in the label> ({shown}) is refused: {by_label}. The label shows the wake id '
                        f'(server/internal/megamind/omni_chat.go:1051 item["id"]=wake.Id; node/internal/labels/labels.go:37 prefers item["id"]), '
                        f'send.reply_to wants the message id (raw.reply_ref "{item["raw"].get("reply_ref")}")')
    message_id = item['raw']['reply_ref'].split(':', 1)[1]
    h.bob.ok('send', {'session_id': b_alpha, 'to': '@founder', 'body': 'G2 answer from Bob', 'reply_to': message_id})
    got_a1 = h.alice.wait_item(a1, 'G2 answer from Bob', 15)
    answer = mentions(got_a1, 'G2 answer from Bob')
    require(len(answer) == 1, f'asking session got {len(answer)} answers: {got_a1}')
    require(not mentions(h.alice.deliveries(a2, 2)[0], 'G2 answer from Bob'), 'the answer went to Alice\'s other session')
    require('partner' in answer[0]['label'], f'answer not attributed to Bob: {answer[0]["label"]}')
    for p, sid in ((h.alice, a1), (h.alice, a2), (h.bob, b_alpha), (h.bob, b_beta)):
        p.close(sid)
    return gaps.done(f'delivered to Bob alpha only ("{item["label"]}"); answer back to the asking session only ("{answer[0]["label"]}")')


def g3_dead_target(h):
    """Replies and messages for a session that ended: where do they go (current behaviour)."""
    gaps = Gaps()
    alpha = h.projects['alpha']
    asker = h.alice.open(h.folders['alice', 'alpha'], 'G3 Alice asker')[0]
    heir = h.alice.open(h.folders['alice', 'alpha'], 'G3 Alice heir')[0]
    doomed = h.alice.open(h.folders['alice', 'alpha'], 'G3 Alice doomed')[0]
    bob = h.bob.open(h.folders['bob', 'alpha'], 'G3 Bob')[0]
    for p, sid in ((h.alice, asker), (h.alice, heir), (h.alice, doomed), (h.bob, bob)):
        p.drain(sid)
    # The heir is where Alice typed last: the hub's tie-break among her live sessions of the project.
    h.alice.local('PUT', '/v1/sessions/' + heir, {'busy': False, 'last_input_at': time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())}, expected=204)
    notes = []

    # (a) A thread reply whose origin session ended goes to a live session of the same person and project at once.
    h.alice.ok('send', {'session_id': asker, 'to': '@partner', 'body': 'G3a ping', 'project_id': alpha})
    ping = mentions(h.bob.wait_item(bob, 'G3a ping'), 'G3a ping')
    require(ping, 'Bob never got G3a ping')
    # (b) An ask whose asking session ends before the answer.
    ask = h.alice.ok('send', {'session_id': asker, 'to': '@partner', 'body': 'G3b question', 'project_id': alpha, 'ask': {'title': 'G3b'}})
    ask_id = re.search(r'Sent (\w+)', ask)[1]
    require(mentions(h.bob.wait_item(bob, 'G3b question'), 'G3b question'), 'Bob never got the G3b ask')
    h.alice.close(asker)                      # mm sends bye: the session ended
    h.bob.ok('send', {'session_id': bob, 'to': '@founder', 'body': 'G3a answer', 'reply_to': ping[0]['raw']['reply_ref'].split(':', 1)[1]})
    got = h.alice.wait_item(heir, 'G3a answer', 15)
    require(len(mentions(got, 'G3a answer')) == 1, f'(a) thread reply to an ended origin did not reach the heir once: {got}')
    require(not mentions(h.alice.deliveries(doomed, 1)[0], 'G3a answer'), '(a) thread reply also reached another session')
    notes.append('(a) thread reply to ended origin -> live session of same person+project at once')
    h.bob.ok('reply', {'session_id': bob, 'id': ask_id, 'status': 'done', 'result': 'G3b answer'})
    for held in h.bob.local('GET', '/v1/outbox')['items']:       # skip mm's 30 s hold (see G6)
        h.bob.local('POST', f'/v1/outbox/{held["id"]}/send')

    # (c) A message addressed to an ended session's UUID, with a live heir (same person, project).
    # (d) The same with no live session of Alice in that project (beta).
    lonely = h.alice.open(h.folders['alice', 'beta'], 'G3 Alice beta only')[0]
    h.alice.close(doomed)
    h.alice.close(lonely)
    sent_c = h.bob.ok('send', {'session_id': bob, 'to': doomed, 'body': 'G3c to an ended session'})
    sent_d = h.bob.ok('send', {'session_id': bob, 'to': lonely, 'body': 'G3d to an ended session, no heir'})
    early = h.alice.deliveries(heir, 5)[0] + h.alice.deliveries(heir, 0)[0]
    require(not mentions(early, 'G3c'), 'G3c moved before the 1 h resume window (behaviour changed: update G3)')
    notes.append(f'(c,d) sender told "{sent_c}" / "{sent_d}" (no sign the session ended); held for a resume for 1 h '
                 '(omniEndedRerouteAfter, server/internal/megamind/omni_delivery_rules.go:42)')
    # One hour later (simulated: the ended sessions' last_seen moved back 2 h; the hub's own
    # per-minute cron "omni-delivery-rehome" does the rest).
    launched_before = set(os.listdir(h.agent_out))
    for sid in (doomed, lonely):
        agents = h.superuser_rows(CO, 'mm_agents', f'session_id="{sid}"')
        h.superuser_patch(CO, 'mm_agents', agents[0]['id'], {'last_seen': time.strftime('%Y-%m-%d %H:%M:%S.000Z', time.gmtime(time.time() - 7200))})
    started = time.monotonic()
    moved = h.alice.wait_item(heir, 'G3c to an ended session', 80)
    require(len(mentions(moved, 'G3c to an ended session')) == 1, f'(c) never reached the heir after the window: {moved}')
    require(not mentions(moved, 'G3d'), '(d) a beta item went to an alpha session')
    notes.append(f'(c) then moved to the heir by the rehome cron ({time.monotonic() - started:.0f} s after the simulated hour)')
    opened = until(lambda: [json.loads((h.agent_out / f).read_text()) for f in set(os.listdir(h.agent_out)) - launched_before
                            if f.endswith('.json')], '(d) Alice\'s mm opened an Agent for the item without heir', 70)
    require(any(Path(o['cwd']).resolve() == Path(h.folders['alice', 'beta']).resolve() for o in opened),
            f'(d) the Agent was opened outside beta: {opened}')
    # The opened Agent is a fixture script that never says hello; a session that does gets the item.
    fresh_beta = h.alice.open(h.folders['alice', 'beta'], 'G3 Alice beta reopened')[0]
    got_d = h.alice.wait_item(fresh_beta, 'G3d to an ended session', 70)
    require(len(mentions(got_d, 'G3d')) == 1, f'(d) the item did not move to the new beta session: {got_d}')
    notes.append(f'(d) no heir: Alice\'s mm launched an Agent in beta (open command, cwd {opened[0]["cwd"]}); '
                 'the item moved to the first beta session that said hello')
    h.alice.close(fresh_beta)

    # (b) result: the answer to the ended asker.
    asked = h.superuser_rows(CO, 'mm_agents', f'session_id="{asker}"')
    h.superuser_patch(CO, 'mm_agents', asked[0]['id'], {'last_seen': time.strftime('%Y-%m-%d %H:%M:%S.000Z', time.gmtime(time.time() - 7200))})
    late = h.alice.wait_item(heir, 'G3b answer', 70)
    fresh = h.alice.open(h.folders['alice', 'alpha'], 'G3 Alice fresh')[0]
    late += h.alice.wait_item(fresh, 'G3b answer', 5)
    status = h.alice.ok('status', {'session_id': heir})
    in_status = 'G3b answer' in json.dumps(status)
    gaps.check(bool(mentions(late, 'G3b answer')),
               'an answer (reply to an ask) whose asking session ended is never delivered to any session, even after the 1 h '
               'window and a new session in the project: request updates are read only by from_session '
               '(server/internal/megamind/omni_store.go:1669 "from_session = {:s} AND ... notified_status != status") and the '
               'rehome moves only items addressed TO a session (omni_delivery_rules.go:152-160, to_kind = \'session\'). '
               f'It is visible only by pulling status/delegations (found there: {in_status})')
    notes.append(f'(b) answer to an ask whose asker ended: delivered={bool(mentions(late, "G3b answer"))}, in status={in_status}')
    for p, sid in ((h.alice, heir), (h.alice, fresh), (h.bob, bob)):
        p.close(sid)
    return gaps.done('; '.join(notes))


def g4_isolation(h):
    """Bob can't see Alice's personal sessions; another company's member gets nothing; readonly can't write."""
    personal = h.alice.open(h.folders['alice', 'personal'], 'G4 Alice personal')[0]
    alice_co = h.alice.open(h.folders['alice', 'alpha'], 'G4 Alice company')[0]
    bob = h.bob.open(h.folders['bob', 'alpha'], 'G4 Bob')[0]
    carol = h.carol.open(h.folders['carol', 'gamma'], 'G4 Carol')[0]
    h.alice.drain(personal), h.alice.drain(alice_co)
    until(lambda: any(s['session_id'] == personal for s in h.site_api(h.alice.browser, h.alice.token, 'GET', '/me/personal')['sessions']),
          'Alice personal session reported to the site', 30)
    # (a) Bob: the site, the hub and his mm.
    require(not any(s['session_id'] == personal for s in h.site_api(h.bob.browser, h.bob.token, 'GET', '/me/personal')['sessions']),
            'Bob sees Alice\'s personal session on the site')
    err, out = h.bob.mcp('who', {'session_id': bob})
    require(not err and personal not in json.dumps(out), 'Bob\'s who lists Alice\'s personal session')
    err, out = h.bob.mcp('send', {'session_id': bob, 'to': personal, 'body': 'G4 Bob into personal'})
    require(err and out['error']['code'] == 'not_found', f'Bob could address Alice\'s personal session: {out}')
    err, out = h.bob.mcp('local_send', {'from_session_id': bob, 'to_session_id': personal, 'body': 'G4 Bob local'})
    require(err, f'Bob\'s mm reached Alice\'s personal session: {out}')
    status, _, out = h.bob.browser.request('POST', h.site + '/api/me/personal/commands', (404,), token=h.bob.token,
                                            body={'kind': 'read', 'session_id': personal})
    require(out.get('error') == 'unknown_session', f'Bob queued a command on Alice\'s personal session: {out}')
    # (b) Carol, a member of another company only.
    require(set(h.carol.companies()) == {OTHER}, 'Carol\'s mm has a company she is not in')
    status = h.client().request('POST', h.hubs[CO] + base.PREFIXES[CO] + '/mcp', None, token=h.carol.bearer[OTHER],
                                body={'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call', 'params': {'name': 'who', 'arguments': {}}})[0]
    require(status in base.DENIED, f'Carol\'s credential was accepted by {CO}: HTTP {status}')
    err, out = h.carol.mcp('who', {'session_id': carol})
    require(not err and alice_co not in json.dumps(out) and bob not in json.dumps(out), 'Carol sees sessions of the other company')
    for to in (alice_co, '@partner'):
        err, out = h.carol.mcp('send', {'session_id': carol, 'to': to, 'body': 'G4 Carol leak'})
        require(err and out['error']['code'] == 'not_found', f'Carol could address {to}: {out}')
    err, out = h.carol.mcp('send', {'session_id': carol, 'to': alice_co, 'body': 'G4 Carol leak', 'company': CO})
    require(err, f'Carol could pick {CO}: {out}')
    # (c) A readonly member (role set on the hub: the site only has owner and creator, control/directory.go:63).
    dana_device, dana_user = h.exchange(h.dana.browser, h.dana.token, CO, 'creator')
    h.superuser_patch(CO, 'users', dana_user, {'role': 'readonly'})
    tool = lambda name, args: h.client().request('POST', h.hubs[CO] + base.PREFIXES[CO] + '/mcp', None, token=dana_device, body={
        'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call', 'params': {'name': name, 'arguments': args}})
    st, _, who = tool('who', {})
    require(st == 200 and not who['result'].get('isError'), f'readonly cannot read who: {who}')
    refused = {}
    for name, args in (('hello', {'session_id': str(uuid.uuid4()), 'label': 'Dana readonly', 'harness': 'pi', 'project_id': h.projects['alpha']}),
                       ('send', {'to': '@founder', 'body': 'G4 readonly write'}),
                       ('send', {'to': alice_co, 'body': 'G4 readonly write'})):
        st, _, out = tool(name, args)
        refused[name + ' ' + args.get('to', '')] = (st, out.get('result', {}).get('isError'), out.get('result', {}).get('content', [{}])[0].get('text', '')[:120])
        require(st in base.DENIED or out.get('result', {}).get('isError'), f'readonly {name} was accepted: {out}')
    require(not mentions(h.alice.deliveries(alice_co, 3)[0] + h.alice.deliveries(personal, 0)[0], 'G4 '), 'something from G4 reached Alice')
    require(not mentions(h.bob.deliveries(bob, 0)[0], 'G4 '), 'something from G4 reached Bob')
    for p, sid in ((h.alice, personal), (h.alice, alice_co), (h.bob, bob), (h.carol, carol)):
        p.close(sid)
    return f'readonly refusals: {refused}'


def g5_acting_as_me(h):
    """Alice's Duet credential (broker): sees Alice's company and personal sessions, speaks as Alice, can't touch Bob's."""
    gaps = Gaps()
    personal = h.alice.open(h.folders['alice', 'personal'], 'G5 Alice personal')[0]
    alice_co = h.alice.open(h.folders['alice', 'alpha'], 'G5 Alice company')[0]
    bob = h.bob.open(h.folders['bob', 'alpha'], 'G5 Bob')[0]
    bob_personal = h.bob.open(h.folders['bob', 'personal'], 'G5 Bob personal')[0]
    for p, sid in ((h.alice, personal), (h.alice, alice_co), (h.bob, bob), (h.bob, bob_personal)):
        p.drain(sid)
    token = h.duet_login(h.alice, CO)
    names = h.broker_tools(token)
    call = lambda name, **args: h.broker_call(token, name, args)
    # Sees all of Alice's sessions.
    err, who = call('who')
    require(not err and alice_co in who, f'Duet who misses Alice\'s company session: {who[:400]}')
    until(lambda: personal in call('pessoal_sessoes')[1], 'Duet sees Alice\'s personal session', 30)
    err, mine = call('pessoal_sessoes')
    require(not err and bob_personal not in mine, f'Duet lists Bob\'s personal session: {mine[:300]}')
    # Speaks as Alice, into her company session ...
    err, out = call('send', to=f'{CO}:{alice_co}', body='G5 from my Duet (company)')
    require(not err, f'Duet send to own company session: {out}')
    got = mentions(h.alice.wait_item(alice_co, 'G5 from my Duet (company)'), 'G5 from my Duet (company)')
    require(len(got) == 1, f'company session got {len(got)} copies')
    raw = got[0]['raw']
    require(raw.get('from_owner_id') == h.alice.companies()[CO]['user'] and raw.get('from_via') == 'oauth',
            f'not attested as Alice via the connector: {raw.get("from_owner_id")} {raw.get("from_via")}')
    gaps.check(raw.get('author_kind') == 'person' and 'agent' not in got[0]['label'].split('·')[0],
               f'Duet message to my own session is labelled "{got[0]["label"]}" (author_kind={raw.get("author_kind")}), '
               'not as me (the owner) speaking')
    # ... and into her personal session, as her own input.
    err, out = call('pessoal_enviar', session_id=personal, text='G5 from my Duet (personal)')
    require(not err, f'Duet pessoal_enviar: {out}')
    got_p = mentions(h.alice.wait_item(personal, 'G5 from my Duet (personal)', 30), 'G5 from my Duet (personal)')
    require(len(got_p) == 1, f'personal session got {len(got_p)} copies')
    # Cannot touch Bob.
    touched = {}
    err, own = call('session_transcript', session_id=f'{CO}:{alice_co}')
    touched['session_transcript (own, control)'] = ('refused: ' if err else 'allowed: ') + own[:80]
    for name, args in (('session_transcript', {'session_id': f'{CO}:{bob}'}),
                       ('session_close', {'session_id': f'{CO}:{bob}'}),
                       ('pessoal_enviar', {'session_id': bob_personal, 'text': 'G5 into Bob personal'}),
                       ('pessoal_ler', {'session_id': bob_personal})):
        if name not in names:
            touched[name] = 'not offered'
            continue
        err, out = call(name, **args)
        touched[name] = out[:100]
        require(err, f'Duet {name} on Bob\'s session was accepted: {out[:300]}')
    require(not mentions(h.bob.deliveries(bob, 3)[0] + h.bob.deliveries(bob_personal, 0)[0], 'G5'), 'something from Alice\'s Duet reached Bob\'s session')
    require(any(x['session_id'] == bob for x in h.bob.local('GET', '/v1/local/sessions')['items']), 'Bob\'s session was closed by Alice\'s Duet')
    for p, sid in ((h.alice, personal), (h.alice, alice_co), (h.bob, bob), (h.bob, bob_personal)):
        p.close(sid)
    return gaps.done(f'own company item label: "{got[0]["label"]}"; personal: "{got_p[0]["label"]}"; refusals on Bob: {touched}')


def g6_one_call_answer(h):
    """Answering a question with a result marks it done in one call."""
    gaps = Gaps()
    alpha = h.projects['alpha']
    a = h.alice.open(h.folders['alice', 'alpha'], 'G6 Alice asker')[0]
    b = h.bob.open(h.folders['bob', 'alpha'], 'G6 Bob')[0]
    h.alice.drain(a), h.bob.drain(b)
    # (a) A session answers through mm: one reply call.
    ask = h.alice.ok('send', {'session_id': a, 'to': '@partner', 'body': 'G6 what is 2+2?', 'project_id': alpha, 'ask': {'title': 'G6 sum'}})
    ask_id = re.search(r'Sent (\w+)', ask)[1]
    require(mentions(h.bob.wait_item(b, 'G6 what is 2+2?'), 'G6 what'), 'Bob never got the ask')
    answered = h.bob.ok('reply', {'session_id': b, 'id': ask_id, 'status': 'done', 'result': 'G6 four'})
    started = time.monotonic()
    got = mentions(h.alice.wait_item(a, 'G6 four', 45), 'G6 four')
    took = time.monotonic() - started
    require(len(got) == 1 and got[0]['raw'].get('ask', {}).get('status') == 'done', f'asker did not get one done answer: {got}')
    gaps.check('partner' in got[0]['label'],
               f'the answer from Bob is labelled "{got[0]["label"]}": likely cause: author_name is taken from the request\'s '
               'from_owner_name (the asker), server/internal/megamind/omni_labels.go:35')
    # (b) Alice answers a question for her with her Duet (the hub directly): one reply call.
    a_any = h.alice.open(h.folders['alice', 'alpha'], 'G6 Alice receiver')[0]
    h.alice.drain(a_any)
    q = h.bob.ok('send', {'session_id': b, 'to': '@founder', 'body': 'G6 Duet question', 'project_id': alpha, 'ask': {'title': 'G6 duet'}})
    q_id = re.search(r'Sent (\w+)', q)[1]
    token = h.duet_login(h.alice, CO) if not hasattr(h, '_duet') else h._duet
    err, out = h.broker_call(token, 'reply', {'id': f'{CO}:{q_id}', 'status': 'done', 'result': 'G6 answered by Duet'})
    gaps.check(not err, f'the Duet (hub, no mm outbox) needs two calls: reply done on a "sent" ask -> {out[:200]}; '
                        'transitions sent -> accepted|declined only (server/internal/megamind/omni_store.go:1204, enforced in '
                        'omni_user_requests.go:125). mm hides it by sending accepted then done (node/internal/engine/outbox.go:613-643)')
    for p, sid in ((h.alice, a), (h.alice, a_any), (h.bob, b)):
        p.close(sid)
    return gaps.done(f'mm: one reply call "{answered}", done at the asker after {took:.0f} s (mm outbox hold 30 s)')


GUARANTEES = [
    ('G1 local: A -> B on one machine, once; reply to A', g1_local),
    ('G2 cross-person: @bob in project, one right session, once; reply to the asker', g2_cross_person),
    ('G3 dead target: items for an ended session (current behaviour)', g3_dead_target),
    ('G4 isolation: personal, other company, readonly', g4_isolation),
    ('G5 acting as me: Duet sees mine, speaks as me, cannot touch Bob', g5_acting_as_me),
    ('G6 answering takes one call', g6_one_call_answer),
]

if __name__ == '__main__':
    raise SystemExit(main())
