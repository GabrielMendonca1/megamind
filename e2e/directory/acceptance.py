"""The owner's acceptance test: a team that has only Megamind.

One server process with an empty data directory. A company and its first owner
made with one command, without e-mail. A second person invited. Two real `mm`
daemons signed in by the server's address. A message and a question each way.
A restart that loses nothing. No request to any address outside this machine.

    e2e/directory/acceptance.sh
    MEGAMIND_E2E_KEEP=1 ...     keep the workspace

How an outside request is caught: each binary resolves names through a fixture
that writes the name down and answers "no such host" (local.go); programs that
honour a proxy get one that writes the host down and refuses; and on macOS the
processes run in a sandbox that can only connect to this machine, so an address
that needs no name fails too.

Updating is part of the owner's finish line and does not pass yet. It is
reported as XFAIL and does not fail the run. (An mm outside its installed place
never checks by itself, so the step runs `mm update` for the same request.)
"""
import contextlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import socketserver
import subprocess
import sys
import tempfile
import threading
import traceback

sys.path.insert(0, str(Path(__file__).resolve().parent))
import guarantees as g  # noqa: E402
import run as base  # noqa: E402
from run import require, until  # noqa: E402

CO = 'acme'
ANA, BOB = 'ana@example.test', 'bob@example.test'
LOCAL = ('localhost', '127.0.0.1', '::1')
SANDBOX = '''(version 1)(allow default)(deny network-outbound (remote ip "*:*"))
(allow network-outbound (remote ip "localhost:*"))'''
base.PREFIXES[CO] = '/api/' + CO


class DNS(socketserver.BaseRequestHandler):
    def handle(self):
        data, sock = self.request
        labels, at = [], 12
        while data[at]:
            labels.append(data[at + 1:at + 1 + data[at]].decode())
            at += 1 + data[at]
        self.server.calls.append('.'.join(labels))
        # Same id and question, response + recursion available, NXDOMAIN.
        sock.sendto(data[:2] + b'\x81\x83' + data[4:6] + b'\0' * 6 + data[12:at + 5], self.client_address)


class Proxy(socketserver.StreamRequestHandler):
    def handle(self):
        parts = self.rfile.readline(8192).decode(errors='replace').split(' ')
        self.server.calls.append(parts[1] if len(parts) > 1 else 'unreadable')
        self.wfile.write(b'HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n')


class Ana(g.Person):
    """The first owner: signs in with the link the command printed. No e-mail."""
    def sign_in(self):
        self.h.link_login(self.browser, self.h.owner_link)
        require(not self.h.smtp.mails, 'the first owner needed an e-mail')
        return self.h.desktop_tokens(self.browser)


class Bob(g.Person):
    """Opens the invitation from the e-mail, signs in with a code, accepts."""
    def sign_in(self):
        h, c = self.h, self.browser
        mail = until(lambda: next((m for to, m in h.smtp.mails if to == BOB and '/invites/' in m), None), 'invitation e-mail', 15)
        invite = re.search(r'https://\S+/invites/[\w-]+', mail)[0]
        status, headers, _ = c.request('GET', invite, 303)
        require('/login?next=' in headers['Location'], 'the invitation must ask Bob to sign in')
        h.email_login(c, BOB)
        require('Acme' in c.request('GET', invite)[2], 'the invitation does not name the company')
        c.request('POST', invite, 303, form={}, headers={'Origin': h.site})
        return h.desktop_tokens(c)


class Team(g.G):
    server_extra_env = {}

    def watch(self):
        """Everything below runs with these; see the module text."""
        dns = self.stack.enter_context(socketserver.ThreadingUDPServer(('127.0.0.1', 0), DNS))
        proxy = self.stack.enter_context(socketserver.ThreadingTCPServer(('127.0.0.1', 0), Proxy))
        self.outside = []
        for server in (dns, proxy):
            server.calls = self.outside
            threading.Thread(target=server.serve_forever, daemon=True).start()
            self.stack.callback(server.shutdown)
        address = f'http://127.0.0.1:{proxy.server_address[1]}'
        base.ENV.update({'MM_E2E_DNS': f'127.0.0.1:{dns.server_address[1]}', 'NO_PROXY': '127.0.0.1,localhost'}
                        | {k: address for k in ('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY')})
        if shutil.which('sandbox-exec'):
            real = subprocess.Popen

            def sandboxed(args, *rest, **kw):
                if str(args[0]).startswith(str(self.work)):
                    args = ['sandbox-exec', '-p', SANDBOX, *args]
                return real(args, *rest, **kw)
            subprocess.Popen = sandboxed
            self.stack.callback(setattr, subprocess, 'Popen', real)

    def watch_works(self):
        """The trap itself: a name from the server's own binary must be written down."""
        self.run(self.work / 'mm', 'login', '--no-browser', 'https://trap.invalid', cfg={
            'HOME': str(self.work), 'MEGAMIND_HOME': str(self.work / 'trap'), 'MEGAMIND_VAULT': 'file'}, check=False)
        require(any('trap.invalid' in c for c in self.outside), f'an outside request was not recorded: {self.outside}')
        self.outside.clear()

    def boot_team(self):
        require(not any(self.work.glob('data*')), 'the data directory must start empty')
        self.boot_server()
        self.owner_link = self.add_company(CO, ANA, 'Acme')
        self.hubs = {CO: self.site}
        self.ana = Ana(self, 'ana', ANA)
        rows = self.site_api(self.ana.browser, self.ana.token, 'GET', '/me/companies')
        require([(r['slug'], r['name'], r['role']) for r in rows] == [(CO, 'Acme', 'owner')], f'owner companies {rows}')

    def comes_back(self):
        """Without e-mail: the owner sets a password and signs in with it elsewhere."""
        origin = {'Origin': self.site}
        password = secrets.token_urlsafe(12)
        self.ana.browser.request('POST', self.site + '/app/password', 303, form={'password': password}, headers=origin)
        phone = self.client()
        phone.request('POST', self.site + '/login/password', 400, form={'email': ANA, 'password': password + 'x'}, headers=origin)
        phone.request('POST', self.site + '/login/password', 303, form={'email': ANA, 'password': password}, headers=origin)
        require('Acme' in phone.request('GET', self.site + '/app')[2], 'the password signs in to another account')
        require(not self.smtp.mails, 'coming back needed an e-mail')

    def offers_mm(self):
        """The operator puts a release in the data folder; anybody installs from this address."""
        release = self.data / 'mm' / '0.5.0'
        release.mkdir(parents=True)
        (self.data / 'mm' / 'latest').write_text('0.5.0\n')
        files = {name: secrets.token_bytes(1 << 20) for name in ('SHA256SUMS', 'SHA256SUMS.sig', 'mm-darwin-arm64')}
        for name, body in files.items():
            (release / name).write_bytes(body)
        visitor = self.client()
        for name in ('install.sh', 'install.ps1'):
            script = visitor.request('GET', f'{self.site}/{name}')[2]
            require(self.site in script and not re.search(r'https?://[\w.-]*(ogtecnologia|github)', script), f'{name} names another server')
        require(visitor.request('GET', self.site + '/mm/latest')[2] == '0.5.0\n', 'latest version')
        for name, body in files.items():
            with visitor.request('GET', f'{self.site}/mm/0.5.0/{name}', stream=True, timeout=20) as reply:
                require(reply.read() == body, f'{name} is not the published file')
        require('install.sh | sh' in visitor.request('GET', self.site + '/login')[2], 'the login page does not say how to install mm')

    def invite_bob(self):
        page = self.ana.browser.request('POST', f'{self.site}/companies/{CO}/invites', form={'email': BOB, 'role': 'creator'},
                                        headers={'Origin': self.site})[2]
        require('/invites/' in page, 'the owner is not shown the invitation link')
        self.bob = Bob(self, 'bob', BOB)

    def sign_in_computers(self):
        for p in (self.ana, self.bob):
            p.start_mm()
            p.login_mm()
            p.wait_enrolled((CO,))
        project = self.hub(self.client(), CO, 'POST', '/projects', token=self.ana.bearer[CO],
                           body={'repo_url': 'https://github.com/local-fixture/alpha'})[2]['id']
        for p in (self.ana, self.bob):
            folder = self.work / f'{p.name}-alpha'
            folder.mkdir()
            p.local('PUT', f'/v1/companies/{CO}/projects/{project}/folder', {'folder': str(folder)})
            p.session = p.open(folder, f'{p.name} at work')[0]
            p.drain(p.session)
            personal = self.work / f'{p.name}-personal'
            personal.mkdir()
            p.personal = p.open(personal, f'{p.name} personal')[0]

    def message(self, one, other, text):
        one.ok('send_message', {'to': '@' + other.name, 'body': text}, one.session)
        got = g.mentions(other.wait_item(other.session, text), text)
        require(len(got) == 1, f'{other.name} got {len(got)} copies of "{text}"')
        require(one.name in got[0]['label'], f'the message does not say who sent it: {got[0]["label"]}')

    def ask(self, one, other, text):
        ask = one.ok('send_message', {'to': '@' + other.name, 'body': text, 'ask': True}, one.session)
        require(g.mentions(other.wait_item(other.session, text), text), f'{other.name} never got the question')
        return ask['id']

    def answer(self, one, other, ask, text):
        """other answers the question of one."""
        other.ok('reply_request', {'id': ask, 'status': 'done', 'result': text}, other.session)
        got = g.mentions(one.wait_item(one.session, text, 60), text)
        require(len(got) == 1 and got[0]['raw'].get('ask', {}).get('status') == 'done', f'no single finished answer: {got}')

    def talk(self):
        for one, other in ((self.ana, self.bob), (self.bob, self.ana)):
            self.message(one, other, f'hello from {one.name}')
            self.answer(one, other, self.ask(one, other, f'question from {one.name}'), f'answer from {other.name}')

    def personal(self):
        def listed(p):
            return [s['session_id'] for s in self.site_api(p.browser, p.token, 'GET', '/me/personal')['sessions']]
        for p, other in ((self.ana, self.bob), (self.bob, self.ana)):
            until(lambda: p.personal in listed(p), f'{p.name} personal session', 30)
            require(other.personal not in listed(p), f'{p.name} sees a personal session of {other.name}')
        for file in (self.data / 'companies' / CO).glob('*.db*'):
            require(self.ana.personal.encode() not in file.read_bytes(), 'a personal session reached the company file')

    def restart(self):
        pending = self.ask(self.ana, self.bob, 'asked before the restart')
        before = {p.name: (p.bearer[CO], p.companies()[CO]['device_id']) for p in (self.ana, self.bob)}
        self.stop_server()
        # Sent while the server is away: mm keeps it.
        self.start_server()
        for p in (self.ana, self.bob):
            p.wait_enrolled((CO,))
            require((p.bearer[CO], p.companies()[CO]['device_id']) == before[p.name], f'{p.name} had to register again')
            require(p.browser.signed_in(self.site), f'{p.name} is signed out of the browser')
            require(self.site_api(p.browser, p.token, 'GET', '/me')['id'] == p.account, f'{p.name} lost the account token')
        self.answer(self.ana, self.bob, pending, 'answered after the restart')
        self.message(self.bob, self.ana, 'still here')
        history = json.dumps(self.ana.ok('read_inbox', {'with': '@bob'}, self.ana.session))
        require('hello from ana' in history and 'hello from bob' in history, f'old messages are gone: {history[:400]}')

    def quiet(self):
        require(not self.outside, f'requests outside this machine: {sorted(set(self.outside))}')

    def update(self):
        """Both computers update from their own server. Not built yet."""
        manifest = base.ROOT / 'node/internal/update/manifest.go'
        line = next(n for n, text in enumerate(manifest.read_text().splitlines(), 1) if text.startswith('const ReleaseSite'))
        for p in (self.ana, self.bob):
            done = subprocess.run([str(self.work / 'mm'), 'update', '--check'], env=base.ENV | p.env, capture_output=True, text=True)
            if done.returncode or self.outside:
                raise g.XFail(f'mm asks {sorted(set(self.outside))} for updates, not the server it is signed in to '
                              f'(node/internal/update/manifest.go:{line} ReleaseSite). mm said: {(done.stderr or done.stdout).strip()}')


STEPS = [
    ('one server, empty data; one command makes the company and its owner, who signs in without e-mail', Team.boot_team),
    ('the owner sets a password and signs in with it on another device', Team.comes_back),
    ('mm is installed from the server itself', Team.offers_mm),
    ('the owner invites a second person by e-mail', Team.invite_bob),
    ('two mm daemons sign in by the server address', Team.sign_in_computers),
    ('a message and a question, each way', Team.talk),
    ('personal sessions: own account only, never in the company file', Team.personal),
    ('restart: same computers, browsers, tokens, messages; an open question is answered', Team.restart),
    ('no request left this machine', Team.quiet),
    ('both computers update from their server', Team.update),
]


def main():
    keep = os.environ.get('MEGAMIND_E2E_KEEP') == '1'
    temp = str(Path(tempfile.mkdtemp(prefix='mm-acceptance-')).resolve())
    rows = []
    with contextlib.ExitStack() as stack:
        stack.callback(lambda: None if keep or rows[-1][0] == 'FAIL' else shutil.rmtree(temp, True))
        stack.callback(lambda: subprocess.run(['pkill', '-f', temp + '/mm agent-host'], check=False))
        h = Team(Path(temp), stack)
        try:
            print('Building the server and mm', flush=True)
            h.build(('megamind',), False)
            # The build a person installs: production channel, so nothing it would do at home is off.
            h.build_mm('-ldflags', '-X megamind/node/internal/engine.ReleaseChannel=production '
                                   '-X megamind/node/internal/engine.Version=0.5.0')
            h.watch()
            h.watch_works()
            for name, step in STEPS:
                print(f'… {name}', flush=True)
                try:
                    step(h)
                    rows.append(('PASS', name, ''))
                except g.XFail as gap:
                    rows.append(('XFAIL', name, str(gap)))
        except Exception as error:  # noqa: BLE001
            traceback.print_exc()
            rows.append(('FAIL', name if 'name' in locals() else 'build', f'{type(error).__name__}: {error}'))
            print(f'Workspace: {temp}', flush=True)
        print('\nResult  Step')
        for status, name, detail in rows:
            print(f'{status:6}  {name}' + (f'\n        {detail}' if detail else ''))
    return 1 if rows[-1][0] == 'FAIL' else 0


if __name__ == '__main__':
    raise SystemExit(main())
