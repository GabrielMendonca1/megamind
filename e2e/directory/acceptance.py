"""The owner's acceptance test: a team that has only Megamind.

One server process with an empty data directory. A company and its first owner
made with one command, without e-mail. A second person invited. Two real `mm`
daemons signed in by the server's address. A message and a question each way.
Two personal agents of the owner, of the kind Claude's Duet is, connected.
A restart that loses nothing. A second, independent server with another company,
which one of the two people uses on the same computer, and a third of her own,
without a company, for her personal sessions. No request to any address outside
this machine.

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
import copy
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socketserver
import subprocess
import sys
import tempfile
import threading
import time
import traceback

sys.path.insert(0, str(Path(__file__).resolve().parent))
import github  # noqa: E402
import guarantees as g  # noqa: E402
import run as base  # noqa: E402
from run import require, until  # noqa: E402

CO, SECOND = 'acme', 'beta'
ANA, BOB = 'ana@example.test', 'bob@example.test'
LOCAL = ('localhost', '127.0.0.1', '::1')
# ps is setuid, which a sandboxed process may not start; mm asks it who a process is.
SANDBOX = '''(version 1)(allow default)(deny network-outbound (remote ip "*:*"))
(allow network-outbound (remote ip "localhost:*"))
(allow process-exec (literal "/bin/ps") (with no-sandbox))'''
base.PREFIXES |= {CO: '/api/' + CO, SECOND: '/api/' + SECOND}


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


class Owner(g.Person):
    """The first owner: signs in with the link the command printed. No e-mail."""
    def sign_in(self):
        self.h.link_login(self.browser, self.h.owner_link)
        require(not self.h.smtp.mails, 'the first owner needed an e-mail')
        return self.h.desktop_tokens(self.browser)


def accept_invite(h, browser, email, company):
    """Opens the invitation from the e-mail, signs in with a code, accepts."""
    mail = until(lambda: next((m for to, m in h.smtp.mails if to == email and '/invites/' in m), None), 'invitation e-mail', 15)
    invite = re.search(r'https://\S+/invites/[\w-]+', mail)[0]
    status, headers, _ = browser.request('GET', invite, 303)
    require('/login?next=' in headers['Location'], 'the invitation must ask the person to sign in')
    h.email_login(browser, email)
    require(company in browser.request('GET', invite)[2], 'the invitation does not name the company')
    browser.request('POST', invite, 303, form={}, headers={'Origin': h.site})
    return h.desktop_tokens(browser)


class Bob(g.Person):
    def sign_in(self):
        return accept_invite(self.h, self.browser, BOB, 'Acme')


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
        self.ana = Owner(self, 'ana', ANA)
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

    def send_invite(self, owner, slug, email):
        page = owner.browser.request('POST', f'{self.site}/companies/{slug}/invites', form={'email': email, 'role': 'creator'},
                                     headers={'Origin': self.site})[2]
        require('/invites/' in page, 'the owner is not shown the invitation link')

    def invite_bob(self):
        self.send_invite(self.ana, CO, BOB)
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
        """Board also uses this with an older mm; rely only on reply and delivery."""
        other.ok('reply_request', {'id': ask, 'status': 'done', 'result': text}, other.session)
        self.wait_answer(one, text)

    def reply(self, person, ask, text, slug=CO, *, send_now=False):
        """Use the desktop's Send now only for this question's scheduled draft."""
        person.ok('reply_request', {'id': ask, 'status': 'done', 'result': text}, person.session)
        box = person.local('GET', '/v1/outbox')
        drafts = [i for i in box['items'] if i['company'] == slug and i['request_id'] == ask]
        require(len(drafts) == 1, f'{person.name} in {slug}: expected one reply draft, found {len(drafts)}')
        draft = drafts[0]
        require(box['auto'] and draft['send_at'] and draft['status'] == 'done' and draft['result'] == text,
                f'{person.name} in {slug}: finished answer not scheduled')
        action = 'send now' if send_now else 'wait for auto-send'
        print(f'  {person.name} in {slug}: {action} (hold {box["hold_seconds"]}s)', flush=True)
        if send_now:
            person.local('POST', f'/v1/outbox/{draft["id"]}/send')

    def wait_answer(self, one, text):
        got = g.mentions(one.wait_item(one.session, text, 60), text)
        require(len(got) == 1 and got[0]['raw'].get('ask', {}).get('status') == 'done', f'no single finished answer: {got}')

    def talk(self):
        # Exercise both real auto-send timers together. Finish reading both
        # questions first: wait_item acknowledges everything in a delivery.
        pending = []
        for one, other in ((self.ana, self.bob), (self.bob, self.ana)):
            self.message(one, other, f'hello from {one.name}')
            ask = self.ask(one, other, f'question from {one.name}')
            pending.append((one, other, ask, f'answer from {other.name}'))
        for _, other, ask, text in pending:
            self.reply(other, ask, text)
        # Start both 60 s delivery waits together, one reader per session.
        with base.ThreadPoolExecutor(max_workers=len(pending)) as pool:
            waits = [pool.submit(self.wait_answer, one, text) for one, _, _, text in pending]
            for wait in waits:
                wait.result()

    def stay_here(self):
        """Signing in to a company's server sends it nothing personal, and mm says so."""
        for p in (self.ana, self.bob):
            require('stay on this computer' in p.mm('home') and 'stay on this computer' in p.mm('status'), f'{p.name} is not told')
            p.local('POST', '/v1/sync')
        time.sleep(8)  # mm reports 3 s after it starts and when a session opens
        for p in (self.ana, self.bob):
            require(self.site_api(p.browser, p.token, 'GET', '/me/personal') == {'devices': [], 'sessions': []}, f'{p.name}: mm chose a home')
            require(p.mm('home', self.site).strip() == self.site, 'mm home')
            p.home_at = self, p.browser

    def personal_at(self, h, browser):
        """The first tokens live 15 minutes: take another."""
        return [s['session_id'] for s in h.site_api(browser, h.desktop_tokens(browser)[0], 'GET', '/me/personal')['sessions']]

    def personal(self):
        for p, other in ((self.ana, self.bob), (self.bob, self.ana)):
            until(lambda: p.personal in self.personal_at(*p.home_at), f'{p.name} personal session', 30)
            require(other.personal not in self.personal_at(*p.home_at), f'{p.name} sees a personal session of {other.name}')
        for file in (self.data / 'companies' / CO).glob('*.db*'):
            require(self.ana.personal.encode() not in file.read_bytes(), 'a personal session reached the company file')

    def agents(self):
        """Two personal agents of Ana, as different programs with different addresses. Neither is
        registered anywhere before: no setting names them. One speaks the newer MCP, the other only tools."""
        # The owner publishes a skill from their computer; a member cannot.
        skill = self.work / 'my-skills' / f'{CO}-ops' / 'SKILL.md'
        skill.parent.mkdir(parents=True)
        skill.write_text(f'---\nname: {CO}-ops\ndescription: How to operate Acme.\n---\nRestart it gently.\n')
        self.skill = f'skill://{CO}/{CO}-ops/SKILL.md'
        for file in ('.env', 'draft.md', '.skillignore'):
            (skill.parent / file).write_text('draft.md\n')
        refused = subprocess.run([str(self.bob.bin), 'skills', 'publish', str(skill.parent)], env=base.ENV | self.bob.env, capture_output=True, text=True)
        require(refused.returncode == 1 and 'only an owner' in refused.stderr, f'Bob: {refused.stdout}{refused.stderr}')
        require('files: 1.' in self.ana.mm('skills', 'publish', str(skill.parent)), 'not published')
        for p in (self.ana, self.bob):
            require(f'{CO}-ops' in p.mm('skills'), f'{p.name} does not see the skill')
        ana, bob = self.ana, self.bob
        self.muse = self.connect_agent(ana.browser, 'Muse', 'https://agents.muse.example/oauth/callback', (CO,), personal=True)
        self.dots = self.connect_agent(ana.browser, 'Dots', f'http://127.0.0.1:{base.port()}/callback', (CO,), personal=True)
        self.bobs = self.connect_agent(bob.browser, 'Claude', 'https://claude.ai/api/mcp/auth_callback', (CO,), personal=True)
        listed = json.loads(ana.mm('integrations', '--json'))['integrations']
        require([i['title'] for i in listed if i['name'].startswith('agent-')] == ['Dots', 'Muse'], f'mm integrations: {listed}')
        for agent in (self.muse, self.dots):
            companies = json.loads(self.told(agent, 'empresas'))['empresas']
            require([(c['id'], c['label'], c['identity']['handle']) for c in companies] == [(CO, 'Acme', 'ana')], f'companies {companies}')

    def told(self, agent, name, **args):
        refused, text = self.agent_call(agent, name, args)
        require(not refused, f'{name}: {text}')
        return text

    def modern(self, agent, method, **params):
        """One request of the 2026-07-28 protocol, from a client with the skills extension."""
        params['_meta'] = {'io.modelcontextprotocol/protocolVersion': '2026-07-28',
                           'io.modelcontextprotocol/clientCapabilities': {'extensions': {'io.modelcontextprotocol/skills': {}}}}
        headers = {'MCP-Protocol-Version': '2026-07-28', 'Mcp-Method': method}
        if params.get('name') or params.get('uri'):
            headers['Mcp-Name'] = params.get('name') or params['uri']
        return self.client().request('POST', self.site + '/mcp', token=agent, headers=headers, timeout=30,
                                     body={'jsonrpc': '2.0', 'id': 1, 'method': method, 'params': params})[2]

    def agents_speak(self):
        """What an agent sends to its owner's sessions is the owner speaking; to others it is their agent's."""
        ana, bob = self.ana, self.bob
        for name, agent in (('Muse', self.muse), ('Dots', self.dots)):
            text = f'written by Ana through {name}'
            self.told(agent, 'send_message', to=ana.session, body=text)
            got = g.mentions(ana.wait_item(ana.session, text), text)
            require(len(got) == 1 and got[0]['label'].startswith('[megamind] message from ana [person] · company acme'), f'{got}')
            self.told(agent, 'pessoal_enviar', session_id=ana.personal, text=text + ', personal')
            got = g.mentions(ana.wait_item(ana.personal, text + ', personal'), text)
            require(len(got) == 1 and got[0]['label'].startswith('[megamind] message from you (the owner) · '), f'{got}')
            require(ana.personal in self.told(agent, 'pessoal_sessoes') and bob.personal not in self.told(agent, 'pessoal_sessoes'), 'personal sessions')
            # A question to a colleague, who is told that an agent asks, and the answer.
            ask = json.loads(self.told(agent, 'send_message', to='@bob', project='alpha', body=f'question of {name}', ask=True))['id']
            asked = g.mentions(bob.wait_item(bob.session, f'question of {name}'), f'question of {name}')
            require(asked and f'{name} (personal agent)' in asked[0]['label'], f'Bob is not told who asks: {asked}')
            self.reply(bob, ask, f'answer for {name}', send_now=True)
            until(lambda: f'answer for {name}' in self.told(agent, 'read_inbox', wait_s=5), f'{name} reads the answer', 60)
            # Not a colleague's sessions.
            for tool, args in (('stop_session', {'session': bob.session}), ('steer_session', {'session': bob.session, 'input': 'x'}),
                               ('pessoal_enviar', {'session_id': bob.personal, 'text': 'x'}), ('pessoal_fechar', {'session_id': bob.personal})):
                refused, out = self.agent_call(agent, tool, args)
                require(refused, f'{name} controlled a session of Bob with {tool}: {out}')

    def agent_opens(self):
        """A session an agent opens starts with the owner's words, and the server says to the computer that
        they are the owner's. In a terminal of the Desktop, mm shows them so (node, TestOwnersAgentOpensACompanySession)."""
        ana = self.ana

        def start(prompt, take):
            with base.ThreadPoolExecutor(max_workers=1) as worker:
                opening = worker.submit(self.agent_call, self.muse, 'start_session', {'project': 'alpha', 'prompt': prompt})
                taken = until(take, 'the computer takes the command', 30)
                opening.result(timeout=60)
                return taken
        prompt = start('review the plan', lambda: next((f.read_text() for f in self.agent_out.glob('*.prompt') if f.stat().st_size), None))
        # Hers, with the id its answer goes back with (results.py has the answers).
        words = json.loads(prompt)
        require(words['type'] == 'prompt' and re.fullmatch(r'\[megamind\] message from ana \[person\] · company acme · project alpha · .* · id [a-z0-9]{15}\n\nreview the plan', words['message']),
                f'the prompt is not what the owner wrote: {prompt}')
        # With mm paused, read what the server hands to this computer.
        mm = self.children['mm-ana']
        mm.send_signal(signal.SIGSTOP)
        try:
            def take():
                items = self.hub(self.client(), CO, 'GET', '/device/commands', token=ana.bearer[CO])[2]['items']
                for item in items:
                    self.hub(self.client(), CO, 'POST', f'/device/commands/{item["id"]}/result', 204, token=ana.bearer[CO], body={'ok': False, 'error_code': 'execution_failed'})
                return items
            items = start('second', take)
        finally:
            mm.send_signal(signal.SIGCONT)
        require([i.get('owner_input') for i in items] == [{'account': ana.account, 'name': 'ana'}], f'not attested: {items}')

    def agents_skills_and_events(self):
        # One reads the skill with the extension, the other with a plain tool.
        listed = self.modern(self.muse, 'skills/list')['result']['skills']
        require([(s['uri'], s['company']) for s in listed] == [(self.skill, CO)], f'{listed}')
        text = self.modern(self.muse, 'resources/read', uri=self.skill)['result']['contents'][0]['text']
        size, digest = listed[0]['resources'][0]['size'], listed[0]['resources'][0]['digest']
        require(len(text) == size and digest == 'sha256:' + hashlib.sha256(text.encode()).hexdigest() and 'gently' in text, 'the skill is not the published one')
        require(self.skill in self.told(self.dots, 'skills') and 'gently' in self.told(self.dots, 'skills', uri=self.skill), 'the plain tool')
        # mm reads the same, through the same server.
        reply = self.ana.local('POST', '/mcp?session=' + self.ana.session, {'jsonrpc': '2.0', 'id': 1, 'method': 'resources/read', 'params': {'uri': self.skill}})
        require(reply['result']['contents'][0]['text'] == text, f'mm: {reply}')
        # One waits for an event with a tool, the other polls the MCP Events feed.
        turn = 'megamind.session.turn_finished'
        start = self.modern(self.muse, 'events/poll', name=turn, cursor=None)['result']['cursor']
        with base.ThreadPoolExecutor(max_workers=1) as worker:
            waiting = worker.submit(self.agent_call, self.dots, 'aguardar_evento', {'session': f'{CO}:{self.ana.session}', 'timeout_s': 60})
            time.sleep(1)
            for busy in (True, False):
                self.ana.local('PUT', f'/v1/sessions/{self.ana.session}', {'busy': busy}, expected=(200, 204))
                time.sleep(3)
            refused, out = waiting.result(timeout=70)
        require(not refused and json.loads(out)['eventos'][0]['data']['session_id'] == f'{CO}:{self.ana.session}', f'no event: {out}')
        events = until(lambda: self.modern(self.muse, 'events/poll', name=turn, cursor=start)['result']['events'], 'the event in the feed', 10)
        require(any(e['data']['session_id'] == f'{CO}:{self.ana.session}' for e in events), f'{events}')

    def agent_leaves(self):
        """Ending one agent leaves the other, and the older name still means Claude's."""
        name = next(i['name'] for i in json.loads(self.ana.mm('integrations', '--json'))['integrations'] if i['title'] == 'Muse')
        self.ana.mm('integrations', 'disconnect', name)
        self.agent_rpc(self.muse, 'tools/list', expected=401)
        self.told(self.dots, 'send_message', to=self.ana.session, body='Dots is still here')
        require(g.mentions(self.ana.wait_item(self.ana.session, 'Dots is still here'), 'still here'), 'the other agent stopped')
        require('gently' in self.told(self.bobs, 'skills', uri=self.skill), "Bob's agent stopped")

    def member_leaves(self):
        """Bob leaves the company: his agent, which stays connected, gets nothing more from it."""
        with base.ThreadPoolExecutor(max_workers=1) as worker:
            waiting = worker.submit(self.agent_call, self.bobs, 'aguardar_evento', {'empresa': CO, 'timeout_s': 60})
            time.sleep(1)
            self.site_api(self.ana.browser, self.ana.token, 'DELETE', f'/companies/{CO}/members/{self.bob.account}', 204)
            refused, out = waiting.result(timeout=70)
        require(refused and self.ana.session not in out, f'a wait outlived the membership: {out}')
        require(json.loads(self.told(self.bobs, 'empresas'))['empresas'] == [], 'Bob still reaches the company')
        for name, args in (('list_sessions', {}), ('send_message', {'to': self.ana.session, 'body': 'x'}), ('skills', {'uri': self.skill}), ('aguardar_evento', {'empresa': CO})):
            refused, out = self.agent_call(self.bobs, name, args)
            require(refused and 'gently' not in out, f'{name} still answers: {out}')
        absent = self.modern(self.bobs, 'resources/read', uri=self.skill.replace(f'{CO}-ops', 'nothing'))
        require(self.modern(self.bobs, 'resources/read', uri=self.skill)['error'] == absent['error'], 'a non-member learns that the skill exists')
        require(self.modern(self.bobs, 'skills/list')['result']['skills'] == [], 'a non-member lists the skills')
        require('error' in self.modern(self.bobs, 'events/poll', name='megamind.session.turn_finished', arguments={'empresa': CO}), 'a non-member reads events')
        require(self.bob.personal in self.told(self.bobs, 'pessoal_sessoes'), 'his personal sessions are his')
        self.bob.mm('integrations', 'disconnect', 'duet')
        self.agent_rpc(self.bobs, 'tools/list', expected=401)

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
        self.reply(self.bob, pending, 'answered after the restart', send_now=True)
        self.wait_answer(self.ana, 'answered after the restart')
        self.message(self.bob, self.ana, 'still here')
        self.told(self.dots, 'empresas')  # the agent did not have to connect again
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
            p.personal = p.open(self.work / f'{p.name}-personal', f'{p.name} personal')[0]
        for one, other in ((self.ana, self.bob), (self.bob, self.ana)):
            self.message(one, other, f'{one.name} is on the new mm')
        self.personal()

    def another(self, name):
        """A server that shares nothing with the others but the programs."""
        h = Team(self.work / name, self.stack)
        h.work.mkdir()
        for exe in ('megamind', 'mm', 'proxy'):
            (h.work / exe).symlink_to(self.work / exe)
        for attr in ('cert', 'key', 'ssl', 'agent', 'agent_out'):
            setattr(h, attr, getattr(self, attr))
        h.boot_server()
        return h

    def second_server(self):
        """Another program, another data directory, another address. Carl owns Beta there. Ana, who keeps
        her Acme computer, has another e-mail there and adds the server to her mm."""
        h = self.other = self.another(SECOND)
        h.hubs = {SECOND: h.site}
        h.owner_link = h.add_company(SECOND, 'carl@example.test', 'Beta')
        self.carl = Owner(h, 'carl', 'carl@example.test')
        self.carl.start_mm()
        self.carl.login_mm()
        self.carl.wait_enrolled((SECOND,))
        h.send_invite(self.carl, SECOND, 'ana@beta.test')
        self.ana_there = h.client()
        _, there = accept_invite(h, self.ana_there, 'ana@beta.test', 'Beta')
        require(there != self.ana.account, 'the two servers know Ana by one id')

        ana, before = self.ana, self.computer(CO)
        said = ana.login_mm(h=h, browser=self.ana_there)
        require(f'Signed in to {h.site}' in said and 'ana@beta.test' in said, f'mm login: {said}')
        ana.wait_enrolled((CO, SECOND))
        require(self.computer(CO) == before, 'adding a server registered the computer again at the first')
        require(json.loads((ana.root / 'active.json').read_text()) == {'account': ana.account}, 'the Agent sees another account')
        status = json.loads(ana.mm('status', '--json'))['status']
        require([(s['site'], s['signed_in'], s['companies']) for s in status['servers']] == [(self.site, True, 1), (h.site, True, 1)], f'{status}')
        require(status['home'] == self.site, 'a second server changed the home')

        project = h.hub(h.client(), SECOND, 'POST', '/projects', token=self.carl.bearer[SECOND],
                        body={'repo_url': 'https://github.com/local-fixture/beta'})[2]['id']
        self.ana2 = copy.copy(ana)  # Ana at work in Beta: same mm, another session
        for p in (self.ana2, self.carl):
            p.beta = self.work / f'{p.name}-beta'
            p.beta.mkdir()
            p.local('PUT', f'/v1/companies/{SECOND}/projects/{project}/folder', {'folder': str(p.beta)})
            p.session = p.open(p.beta, f'{p.name} at Beta')[0]
            p.drain(p.session)

    def own_server(self):
        """Ana's own, with no company in it: it receives her personal sessions, and no company's server does."""
        h, ana, browser = self.another('own'), self.ana, self.client()
        self.own = h
        h.email_login(browser, 'ana@home.test')
        ana.login_mm(h=h, browser=browser)
        require(ana.mm('home', h.site).strip() == h.site, 'mm home')
        ana.home_at = h, browser
        until(lambda: ana.personal in self.personal_at(h, browser), 'the personal session at her own server', 40)
        require(set(ana.companies()) == {CO, SECOND}, f'{ana.companies()}')
        status = json.loads(ana.mm('status', '--json'))['status']
        require([(s['site'], s['companies']) for s in status['servers']] == [(self.site, 1), (self.other.site, 1), (h.site, 0)] and status['home'] == h.site, f'{status}')
        said = ana.mm('status')
        require(all(s in said for s in (self.site, self.other.site, h.site, 'ana@home.test', 'ana@beta.test')), f'mm status: {said}')
        self.private()

    def private(self):
        """Neither company's server has anything of Ana's personal sessions."""
        for h, browser in ((self, self.ana.browser), (self.other, self.ana_there)):
            require(self.ana.personal not in self.personal_at(h, browser), 'a company server lists a personal session')
        for file in self.other.data.rglob('*.db*'):
            require(self.ana.personal.encode() not in file.read_bytes(), 'a personal session reached the second server')

    def computer(self, slug):
        """This computer of Ana as a company knows it."""
        return self.ana.companies()[slug]['device_id'], (self.ana.root / 'accounts' / self.ana.account / 'companies' / f'{slug}.token').read_text()

    def pairs(self):
        return (self.ana, self.bob), (self.ana2, self.carl)

    def both_at_once(self):
        """Every message is on its way before the first one is read."""
        sent = [(a, b, f'{a.name} to {b.name} {secrets.token_hex(4)}') for pair in self.pairs() for a, b in (pair, pair[::-1])]
        with base.ThreadPoolExecutor(max_workers=len(sent)) as pool:
            list(pool.map(lambda m: m[0].ok('send_message', {'to': '@' + m[1].name, 'body': m[2]}, m[0].session), sent))
        got = {}
        for one, other, text in sent:
            seen = got.setdefault(other.session, [])
            if not g.mentions(seen, text):
                seen += other.wait_item(other.session, text)
            found = g.mentions(seen, text)
            require(len(found) == 1 and one.name in found[0]['label'], f'"{text}": {found}')
        for one, other in self.pairs():
            texts = json.dumps(got[one.session])
            foreign = [t for a, b, t in sent if b.session != one.session and t in texts]
            require(not foreign, f'a session received a message of the other company: {foreign}')
        # Each server knows its own company only.
        for h, browser, slug in ((self, self.ana.browser, CO), (self.other, self.ana_there, SECOND)):
            rows = h.site_api(browser, h.desktop_tokens(browser)[0], 'GET', '/me/companies')
            require([r['slug'] for r in rows] == [slug], f'companies at the server of {slug}: {rows}')
        self.private()

    def one_stops(self):
        """Either server away: the other company works. Back: same computers, nothing lost."""
        for away, (one, other), (here, there), slug in ((self.other, *self.pairs()[::-1], SECOND), (self, *self.pairs(), CO)):
            before = self.computer(CO), self.computer(SECOND)
            pending = self.ask(one, other, f'asked in {slug} before it stops')
            away.stop_server()
            self.ana.local('POST', '/v1/sync')  # the Desktop's: one server that is away is no failure
            self.message(here, there, f'{slug} is away')
            self.message(there, here, f'{slug} is still away')
            listed = self.ana.companies()
            require(set(listed) == {CO, SECOND} and all(c['enrolled'] for c in listed.values()), f'{slug} away: {listed}')
            require(json.loads(self.ana.mm('status', '--json'))['status']['signed_in'], 'signed out')
            refused, _ = one.mcp('send_message', {'to': '@' + other.name, 'body': 'nobody is there'}, one.session)
            require(refused, 'a message to a server that is away was accepted')
            away.start_server()
            for p in {self.ana.name: self.ana, other.name: other}.values():
                p.wait_enrolled((CO, SECOND) if p is self.ana else (slug,))
            require((self.computer(CO), self.computer(SECOND)) == before, f'{slug}: another computer')
            text = f'answered in {slug} after it is back'
            self.reply(other, pending, text, slug, send_now=True)
            self.wait_answer(one, text)
            self.message(other, one, f'{slug} is back')
        self.own.stop_server()
        self.ana.local('POST', '/v1/sync')
        for one, other in self.pairs():
            self.message(one, other, f'{one.name}: her own server is away')
        self.own.start_server()
        self.private()

    def leaves_second(self):
        ana, before = self.ana, self.computer(CO)
        bearer = self.computer(SECOND)[1].strip()
        said = ana.mm('logout', self.other.site)
        require(self.other.site in said, f'mm logout: {said}')
        self.other.hub(self.other.client(), SECOND, 'GET', '/me/device-prefs', base.DENIED, token=bearer)
        require(set(ana.companies()) == {CO} and self.computer(CO) == before, f'leaving one touched the other: {ana.companies()}')
        require(not list((ana.root / 'accounts' / ana.account / 'companies').glob(SECOND + '*')), 'files of the company left')
        self.message(ana, self.bob, 'after leaving Beta')
        self.message(self.bob, ana, 'still in Acme')
        self.other.stop_server()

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
    ('personal sessions stay on the computer until the person chooses a server', Team.stay_here),
    ('personal sessions: own account only, never in the company file', Team.personal),
    ('two personal agents of the owner connect, each from its own address, with no setting', Team.agents),
    ('an agent speaks as its owner, reads the answer, and cannot control a colleague', Team.agents_speak),
    ('a session an agent opens starts with the owner speaking', Team.agent_opens),
    ('both agents read a company skill and receive an event', Team.agents_skills_and_events),
    ('disconnecting one agent leaves the other', Team.agent_leaves),
    ('restart: same computers, browsers, tokens, messages; an open question is answered', Team.restart),
    ('a second server, unknown to the first: Ana adds it, with another e-mail, to the same mm', Team.second_server),
    ("a third server of Ana's own, without a company, receives her personal sessions", Team.own_server),
    ('messages in both companies at once; each server knows only its own; none has a personal session', Team.both_at_once),
    ('each server stops in turn: the others work, and nothing is lost when it returns', Team.one_stops),
    ('refused: bad signature, other binary, older version, redirect to http', Team.refuses),
    ('both computers update from the release page', Team.update),
    ('Ana leaves the second server: the first does not notice', Team.leaves_second),
    ('who leaves the company loses it in their agent, with its skills and events', Team.member_leaves),
    ('no request left this machine', Team.quiet),
]


def main():
    keep = os.environ.get('MEGAMIND_E2E_KEEP') == '1'
    temp = str(Path(tempfile.mkdtemp(prefix='mm-acceptance-')).resolve())
    rows = []
    with contextlib.ExitStack() as stack:
        stack.callback(lambda: None if keep or (rows and rows[-1][0] == 'FAIL') else shutil.rmtree(temp, True))
        h = Team(Path(temp), stack)
        try:
            print('Building the server and mm', flush=True)
            h.build_team()
            h.watch()
            h.watch_works()
            for name, step in STEPS:
                print(f'… {name}', flush=True)
                started = time.monotonic()
                try:
                    step(h)
                finally:
                    print(f'  acceptance.{step.__name__}: {time.monotonic() - started:.2f}s', flush=True)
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
