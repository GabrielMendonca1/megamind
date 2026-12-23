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

The team is of a fork: its mm, installers and server carry another release
origin and key, and that origin is a stand-in for GitHub (github.py). One
person installs from there, the other from the server's own files, and both
computers then update from there.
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
import github  # noqa: E402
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
                if any(str(arg).startswith(str(self.work)) for arg in args[:2]):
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

    def build_team(self):
        """A person installs a production build, so nothing it would do at home is off."""
        self.make_cert()
        self.fork = github.Fork(self)
        self.overlay = self.fork.overlay
        self.build(('megamind',), False)
        self.build_mm()
        self.old, self.new = (self.fork.build_mm(name, v) for name, v in (('mm', '1.0.0'), ('mm-next', '1.1.0')))

    def installer(self, name):
        return self.client().request('GET', f'{self.site}/{name}')[2]

    def installs_mm(self):
        """Bob before the operator has any mm files, Ana after. The installers are the real ones."""
        page = self.fork.github
        for p in (self.ana, self.bob):
            # The hourly check would race the steps below, which run `mm update`
            # (the same code; node/cmd/mm/update_e2e_test.go has the schedule).
            p.env['MEGAMIND_AUTO_UPDATE'] = '0'
        files = self.fork.sign('1.0.0', self.old)
        self.fork.publish('1.0.0', files)
        said = self.fork.install(self.bob, self.installer('install.sh'))
        require(self.bob.bin.read_bytes() == self.old, 'Bob did not get the published mm')
        require(('1.0.0', 'SHA256SUMS.sig') in page.served, 'Bob did not install from the release page')
        require(f'mm login {self.site}' in said, f'the installer does not say where to sign in: {said}')

        asked = len(page.asked)
        self.fork.offer('1.0.0', files)
        visitor = self.client()
        for name in ('install.sh', 'install.ps1'):
            script = self.installer(name)
            others = [u for u in re.findall(r"https?://[^'\"\s]+", script) if not u.startswith((self.site, 'http://www.apple.com/DTDs/', 'http://127\\.0'))]
            require(self.site in script and not others, f'{name} names another server: {others}')
        require(visitor.request('GET', self.site + '/mm/latest')[2] == '1.0.0\n', 'latest version')
        for name in ('SHA256SUMS', 'SHA256SUMS.sig', 'mm-darwin-arm64'):
            with visitor.request('GET', f'{self.site}/mm/1.0.0/{name}', stream=True, timeout=20) as reply:
                require(reply.read() == files[name], f'{name} is not the published file')
        self.fork.install(self.ana, self.installer('install.sh'))
        require(self.ana.bin.read_bytes() == self.old, 'Ana did not get the mm of her server')
        require(len(page.asked) == asked, f'installing from the server asked the release page: {page.asked[asked:]}')
        require('install.sh | sh' in visitor.request('GET', self.site + '/login')[2], 'the login page does not say how to install mm')

    def no_server_of_ours(self):
        """mm knows no server until somebody names one."""
        done = subprocess.run([str(self.ana.bin), 'login', '--no-browser'], env=base.ENV | self.ana.env, capture_output=True, text=True)
        require(done.returncode == 1 and 'mm login <server address>' in done.stderr, f'mm login without an address: {done}')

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

    def refuses(self):
        """A release page that lies changes nothing on the computers."""
        page = self.fork.github
        good, old = self.fork.sign('1.1.0', self.new), self.fork.sign('0.9.0', self.old)

        def update(case, said, code=1):
            for p in (self.ana, self.bob):
                done = subprocess.run([str(p.bin), 'update'], env=base.ENV | p.env, capture_output=True, text=True)
                require(done.returncode == code and said in done.stdout + done.stderr, f'{case}: {p.name} got {done}')
                require(p.bin.read_bytes() == self.old and github.running(p) == '1.0.0', f'{case}: {p.name} changed mm')

        self.fork.publish('1.1.0', self.fork.sign('1.1.0', self.new, self.fork.new_key('stranger')))
        update('another key', 'bad release signature')
        self.fork.publish('1.1.0', good | {name: b'evil' for name in github.ASSETS})
        update('another binary', 'SHA-256 mismatch')
        self.fork.publish('0.9.0', old)
        update('an older release as latest', 'is up to date', 0)
        self.fork.publish('1.1.0', old | {'latest': b'1.1.0\n'})
        update('an older release under a newer name', 'does not match latest')
        page.leak = True
        self.fork.publish('1.1.0', good)
        update('a redirect to http', 'https only')
        require(not page.insecure, f'mm asked over http: {page.insecure}')
        page.leak = False

    def update(self):
        """Both computers update from the release page and go on as before."""
        page = self.fork.github
        for p in (self.ana, self.bob):
            page.served.clear()
            before = p.bearer[CO], p.companies()[CO]['device_id']
            require('Installed mm 1.1.0' in p.mm('update'), f'{p.name}: mm update')
            require([name for _, name in page.served][:3] == ['latest', 'SHA256SUMS', 'SHA256SUMS.sig'], f'{p.name} read {page.served}')
            until(lambda: github.running(p) == '1.1.0', f'{p.name} runs the new mm', 30)
            require(p.bin.read_bytes() == self.new, f'{p.name} has another binary')
            require(p.bin.with_name('mm.previous').read_bytes() == self.old, f'{p.name} lost the previous mm')
            p.wait_enrolled((CO,))
            require((p.bearer[CO], p.companies()[CO]['device_id']) == before, f'{p.name} had to register again')
            p.session = p.open(self.work / f'{p.name}-alpha', f'{p.name} after the update')[0]
            p.drain(p.session)
        for one, other in ((self.ana, self.bob), (self.bob, self.ana)):
            self.message(one, other, f'{one.name} is on the new mm')

    def quiet(self):
        require(not self.outside, f'requests outside this machine: {sorted(set(self.outside))}')


STEPS = [
    ('one server, empty data; one command makes the company and its owner, who signs in without e-mail', Team.boot_team),
    ('the owner sets a password and signs in with it on another device', Team.comes_back),
    ('the owner invites a second person by e-mail', Team.invite_bob),
    ('mm is installed from the release page, and from the server itself', Team.installs_mm),
    ('mm login without an address asks for one', Team.no_server_of_ours),
    ('two mm daemons sign in by the server address', Team.sign_in_computers),
    ('a message and a question, each way', Team.talk),
    ('personal sessions: own account only, never in the company file', Team.personal),
    ('restart: same computers, browsers, tokens, messages; an open question is answered', Team.restart),
    ('refused: bad signature, other binary, older version, redirect to http', Team.refuses),
    ('both computers update from the release page', Team.update),
    ('no request left this machine', Team.quiet),
]


def main():
    keep = os.environ.get('MEGAMIND_E2E_KEEP') == '1'
    temp = str(Path(tempfile.mkdtemp(prefix='mm-acceptance-')).resolve())
    rows = []
    with contextlib.ExitStack() as stack:
        stack.callback(lambda: None if keep or rows[-1][0] == 'FAIL' else shutil.rmtree(temp, True))
        stack.callback(lambda: subprocess.run(['pkill', '-f', temp + '.*mm agent-host'], check=False))
        h = Team(Path(temp), stack)
        try:
            print('Building the server and mm', flush=True)
            h.build_team()
            h.watch()
            h.watch_works()
            for name, step in STEPS:
                print(f'… {name}', flush=True)
                step(h)
                rows.append(('PASS', name, ''))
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
