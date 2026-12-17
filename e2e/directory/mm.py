"""mm against the real site and hubs of the directory harness.

Covers: browser PKCE login through `mm login`, /me/companies, device
exchange, Agent company files (read back by the Agent's own profile.ts when
the Agent checkout is present), device prefs without paths, inbox_open v2 to
a headless Agent and to an App subscriber of the local API, operator
`open` through the hub (session_open) to an App subscriber and headless,
account switch, removal (files gone and hub access lost in under 10 s),
logout and POST /v1/shutdown.

mm is built with the `testing` tag and trusts the harness CA through
MEGAMIND_TEST_CA; release builds ignore that variable.
"""
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import shutil
import sqlite3
import stat
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import urlsplit
from urllib.request import ProxyHandler, build_opener
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
import run as base  # noqa: E402
from run import FOUNDER, P3, ROOT, b64, port, require, split_callback, until  # noqa: E402
from urllib.parse import urlencode  # noqa: E402
import secrets  # noqa: E402

SLUGS = ('arca-test', 'lumen')
AGENT_DIR = Path(os.environ.get('MEGAMIND_E2E_AGENT_DIR', '/Users/biel/Projects/agent'))
FAKE_AGENT = '''#!/bin/sh
out="$MM_E2E_AGENT_OUT/$MEGAMIND_SPAWN_COMMAND$MEGAMIND_OPEN_COMMAND_ID.json"
printf '{"cwd":"%s","config":"%s","spawn":"%s","open":"%s","home":"%s"}' "$(pwd -P)" "$MEGAMIND_CONFIG" "$MEGAMIND_SPAWN_COMMAND" "$MEGAMIND_OPEN_COMMAND_ID" "$HOME" > "$out.tmp"
mv "$out.tmp" "$out"
exec cat >/dev/null
'''


class MM(base.Harness):
    # Space sessions v1 is behind a hub flag; this harness turns it on.
    hub_extra_env = {'MEGAMIND_SPACE_SESSIONS': '1'}

    def build_mm(self):
        self.run('go', 'build', '-tags', 'testing', '-o', self.work / 'mm', './cmd/mm', cwd=ROOT / 'node')
        self.agent_out = self.work / 'agent-out'
        self.agent_out.mkdir()
        agent = self.work / 'fake-agent.sh'
        agent.write_text(FAKE_AGENT)
        agent.chmod(0o755)
        self.agent = agent
        self.home = self.work / 'p3-home'
        self.root = self.home / '.config' / 'megamind'

    def configure_mm(self):
        self.mm_env = {
            'MEGAMIND_HOME': str(self.root), 'MEGAMIND_DIRECTORY_URL': self.site,
            'MEGAMIND_VAULT': 'file', 'MEGAMIND_AGENT_COMMAND': str(self.agent),
            'MM_E2E_AGENT_OUT': str(self.agent_out),
            'MEGAMIND_TEST_CA': str(self.cert),
        }

    def mm(self, *args):
        return self.run(self.work / 'mm', *args, cfg=self.mm_env).decode()

    def mm_json(self, *args):
        return json.loads(self.mm(*args, '--json'))

    def companies(self):
        return {row['slug']: row for row in self.mm_json('companies')}

    def boot(self):
        self.owner = self.client()
        self.owner_token, self.acc_founder = self.login(self.owner, FOUNDER)
        self.hub_launch = {}
        jobs = {slug: self.register(self.owner, self.owner_token, slug, projects_v1=True) for slug in SLUGS}
        for slug, job in jobs.items():
            until(lambda: self.site_api(self.owner, self.owner_token, 'GET', job)['state'] == 'done',
                  f'{slug} external verification', 25)
        self.p3 = self.client()
        token3, self.acc3 = self.login(self.p3, P3)
        for slug in SLUGS:
            self.invite(self.owner, self.owner_token, self.p3, token3, slug, P3)
        self.configure_mm()
        self.start('mm-daemon', 'mm', ('daemon',), self.mm_env)
        until(lambda: (self.root / 'mm' / 'api.json').exists(), 'mm local API', 10)

    def mm_login(self, browser=None, account=None):
        browser, account = browser or self.p3, account or self.acc3
        proc = subprocess.Popen([str(self.work / 'mm'), 'login', '--no-browser'], env=base.ENV | self.mm_env,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            url = ''
            while not url.startswith('https://'):
                line = proc.stdout.readline()
                require(line, 'mm login printed no authorization URL')
                url = line.strip()
            _, headers, _ = self.desktop_consent(browser, url)
            callback = headers['Location']
            require(callback.startswith('http://127.0.0.1:') and '/callback?' in callback,
                    'site did not redirect to the mm loopback')
            with build_opener(ProxyHandler({})).open(callback, timeout=5) as reply:
                require(reply.status == 200, 'mm loopback refused the callback')
            _, err = proc.communicate(timeout=30)
            require(proc.returncode == 0, f'mm login failed: {err.strip()}')
            require(self.mm_json('status')['status']['account']['id'] == account, 'wrong signed-in account')
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()

    def companies_written(self):
        rows = until(lambda: (lambda c: c if all(c.get(s, {}).get('enrolled') for s in SLUGS) else None)(self.companies()),
                     'both companies enrolled by mm', 40)
        active = (self.root / 'active.json').read_bytes()
        require(active == json.dumps({'account': self.acc3}, separators=(',', ':')).encode(), 'active.json bytes')
        folder = self.root / 'accounts' / self.acc3 / 'companies'
        require(stat.S_IMODE(folder.stat().st_mode) == 0o700, 'company folder is not 0700')
        self.bearers = {}
        for slug in SLUGS:
            api = self.hubs[slug] + base.PREFIXES[slug]
            view = {k: rows[slug].get(k) for k in ('origin', 'api_prefix', 'mcp_url', 'events_url')}
            require(view == dict(origin=self.hubs[slug], api_prefix=base.PREFIXES[slug], mcp_url=api + '/mcp',
                                 events_url=api + '/events'), f'{slug} CompanyView endpoints {view}')
            token_file = folder / f'{slug}.token'
            expected = dict(slug=slug, name=rows[slug]['name'], account=self.acc3, mcp_url=api + '/mcp',
                            events_url=api + '/events', token_file=str(token_file))
            raw = (folder / f'{slug}.json').read_bytes()
            require(raw == json.dumps(expected, separators=(',', ':'), ensure_ascii=False).encode(),
                    f'{slug}.json is not the JSON.stringify form the Agent reads')
            for path in (folder / f'{slug}.json', token_file):
                require(stat.S_IMODE(path.stat().st_mode) == 0o600, f'{path.name} is not 0600')
            bearer = token_file.read_text()
            require(bearer.endswith('\n') and len(bearer.strip()) == 43, 'token file format')
            self.bearers[slug] = bearer.strip()
            prefs = self.hub(self.client(), slug, 'GET', '/me/device-prefs', token=self.bearers[slug])[2]
            require(prefs == {'auto_open': 'projects', 'home_set': False, 'os': 'darwin' if sys.platform == 'darwin' else 'linux'},
                    f'{slug} device prefs {prefs}')
        self.users = {slug: row['user'] for slug, row in rows.items()}

    def person_chat(self):
        # Provision only the catalog entry at the hub. Everything below it is
        # the Herdr contract, using the temporary daemon's loopback token.
        slug = 'arca-test'  # non-default hub API prefix
        project = self.hub(self.client(), slug, 'POST', '/projects', token=self.bearers[slug],
                           body={'repo_url': 'https://github.com/local-fixture/chat-test'})[2]['id']
        host, auth = self.local_api()

        def call(method, path, body=None):
            conn = http.client.HTTPConnection(host, timeout=10)
            try:
                conn.request(method, '/v1/companies/' + slug + path, body=json.dumps(body) if body else None,
                             headers=auth | {'Megamind-Account': self.acc3, 'Content-Type': 'application/json'})
                reply = conn.getresponse()
                require(reply.status == 200, f'{method} {path}: HTTP {reply.status}')
                return json.loads(reply.read())
            finally:
                conn.close()

        require(call('GET', '/people')['items'], 'empty company directory')
        space = call('POST', '/spaces', {'project': project, 'name': 'Teste', 'branch': 'main'})['id']
        channel = 'space:' + space
        until(lambda: self.companies()[slug].get('stream') == 'sse', 'mm connected to hub events', 15)
        stream, hints = self.subscribe('', 'chat')
        sent = call('POST', '/messages', {'to': channel, 'body': 'teste local'})
        until(lambda: any(h == {'company': slug, 'account': self.acc3} for h in hints), 'local chat event', 10)
        stream.close()
        history = '/conversations/' + channel + '/messages'
        message = call('GET', history)['items'][-1]
        require(message['id'] == sent['message_id'] and message['author_kind'] == 'human', 'wrong chat author')
        require(not call('GET', history + '?since=' + message['id'])['items'], 'cursor repeated a message')
        require(any(c['channel'] == channel and c['last_message']['id'] == message['id']
                    for c in call('GET', '/conversations')['items']), 'missing space preview')
        call('DELETE', '/spaces/' + space)

    def space_sessions(self):
        """Space sessions v1 end to end: real mm, real hub, two Spaces of one
        project, launch hints, space_work replace/clear, lists, GET /spaces,
        guest refusal and the stdio connection binding."""
        slug = 'arca-test'
        project = self.hub(self.client(), slug, 'POST', '/projects', token=self.bearers[slug],
                           body={'repo_url': 'https://github.com/local-fixture/space-sessions'})[2]['id']
        host, auth = self.local_api()

        def local(method, path, body=None, expected=200, headers=None):
            conn = http.client.HTTPConnection(host, timeout=15)
            try:
                conn.request(method, path, body=json.dumps(body) if body is not None else None,
                             headers=auth | {'Megamind-Account': self.acc3, 'Content-Type': 'application/json'} | (headers or {}))
                reply = conn.getresponse()
                data = reply.read()
                require(reply.status == expected, f'{method} {path}: HTTP {reply.status} {data[:200]!r}')
                return json.loads(data) if data else None
            finally:
                conn.close()

        def mcp(name, args):
            reply = local('POST', '/mcp', {'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
                                          'params': {'name': name, 'arguments': args}})
            result = reply['result']
            return result.get('isError', False), json.loads(result['content'][0]['text'])

        status = local('GET', '/v1/status')
        require('space_sessions_v1' in status['features'], f'mm features {status["features"]}')
        until(lambda: 'space_sessions_v1' in self.companies()[slug].get('features', []), 'hub announced space_sessions_v1', 30)
        folder = self.work / 'space-sessions-checkout'
        folder.mkdir()
        local('PUT', f'/v1/companies/{slug}/projects/{project}/folder', {'folder': str(folder)})
        spaces = [local('POST', f'/v1/companies/{slug}/spaces', {'project': project, 'name': name, 'branch': 'main'})['id']
                  for name in ('Space one', 'Space two')]
        sessions = [str(uuid.uuid4()) for _ in spaces]
        for sid, space in zip(sessions, spaces):
            opened = local('POST', '/v1/sessions', {'session_id': sid, 'cwd': str(folder), 'pid': os.getpid(),
                                                    'harness': 'pi', 'space': f'{slug}:{space}'})
            require(opened['space'] == {'state': 'linked', 'company': slug, 'space_id': space}, f'open space {opened}')
            require(local('GET', f'/v1/sessions/{sid}/space')['state'] == 'linked', 'GET space view')
            require(local('GET', f'/v1/sessions/{sid}')['space']['state'] == 'linked', 'session_info space view')
        plain = str(uuid.uuid4())
        require('space' not in local('POST', '/v1/sessions', {'session_id': plain, 'cwd': str(folder), 'pid': os.getpid(), 'harness': 'pi'}),
                'space without a hint')
        bad = str(uuid.uuid4())
        opened = local('POST', '/v1/sessions', {'session_id': bad, 'cwd': str(folder), 'pid': os.getpid(), 'harness': 'pi', 'space': 'not a space'})
        require(opened['space'] == {'state': 'rejected', 'reason': 'invalid_space'} and opened['hub']['state'] == 'mirrored', f'invalid hint {opened}')

        tasks = [{'title': 'write tests', 'state': 'working'}, {'title': 'docs', 'state': 'blocked'}]
        err, out = mcp('space_work', {'session_id': sessions[0], 'goal': 'Ship space sessions', 'tasks': tasks})
        require(not err and out['tasks'] == tasks, f'space_work {out}')
        err, out = mcp('space_work', {'session_id': plain, 'goal': 'x'})
        require(err and out['error']['code'] == 'space_required', f'unlinked space_work {out}')

        def listed(sid, space=None):
            args = {'session_id': sid} | ({'space_id': space} if space else {})
            err, out = mcp('space_work_list', args)
            require(not err, f'space_work_list {out}')
            return {item['session_id']: item for item in out['sessions']}

        one, two = listed(sessions[0]), listed(sessions[1])
        require(set(one) == {sessions[0]} and one[sessions[0]]['goal'] == 'Ship space sessions', f'space one list {one}')
        require(set(two) == {sessions[1]}, f'space two lists session one: {two}')
        require(set(listed(sessions[1], spaces[0])) == {sessions[0]}, 'explicit space_id list')
        for space, sid in zip(spaces, sessions):
            detail = local('GET', f'/v1/companies/{slug}/spaces/{space}')
            require({s['session_id'] for s in detail['sessions']} == {sid}, f'GET /spaces/{space} sessions {detail["sessions"]}')
            agents = {a['session_id'] for m in detail['members'] for a in m['agents']}
            require(agents == {sid}, f'GET /spaces/{space} members[].agents {agents}')

        err, out = mcp('space_work', {'session_id': sessions[0], 'goal': 'Replaced', 'tasks': [{'title': 'only', 'state': 'done'}]})
        require(not err, f'replace {out}')
        require(listed(sessions[0])[sessions[0]]['tasks'] == [{'title': 'only', 'state': 'done'}], 'replace kept old tasks')
        err, out = mcp('space_work', {'session_id': sessions[0], 'goal': '', 'tasks': []})
        item = listed(sessions[0])[sessions[0]]
        require(not err and item['goal'] == '' and item['tasks'] == [], f'clear {item}')

        # A guest pass never sees sessions and cannot reach the MCP surface.
        pass_ = local('POST', f'/v1/companies/{slug}/spaces/{spaces[0]}/passes', {'guest_name': 'Guest', 'ttl_hours': 1}, expected=201)
        guest = self.hub(self.client(), slug, 'POST', '/person/passes/exchange', body={'invite_token': pass_['invite_token']})[2]['bearer']
        seen = self.hub(self.client(), slug, 'GET', '/person/spaces/' + spaces[0], token=guest)[2]
        require('sessions' not in seen, 'guest saw space sessions')
        self.hub(self.client(), slug, 'POST', '/mcp', 401, token=guest, body={'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
                 'params': {'name': 'space_work_list', 'arguments': {'session_id': sessions[0]}}})

        # mm mcp (stdio) acts only for its own session.
        proc = subprocess.Popen([str(self.work / 'mm'), 'mcp', '--harness', 'codex'], cwd=folder, env=base.ENV | self.mm_env | {'MEGAMIND_SPACE': f'{slug}:{spaces[1]}'},
                                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            proc.stdin.write(json.dumps({'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
                                         'params': {'name': 'space_work', 'arguments': {'session_id': sessions[0], 'goal': 'hijack'}}}) + '\n')
            proc.stdin.flush()
            reply = json.loads(proc.stdout.readline())
            require(reply['result'].get('isError') and 'not_your_session' in reply['result']['content'][0]['text'], f'stdio foreign session {reply}')
            proc.stdin.write(json.dumps({'jsonrpc': '2.0', 'id': 2, 'method': 'tools/call',
                                         'params': {'name': 'space_work', 'arguments': {'goal': 'from stdio'}}}) + '\n')
            proc.stdin.flush()
            reply = json.loads(proc.stdout.readline())
            require(not reply['result'].get('isError'), f'stdio own space_work {reply}')
        finally:
            proc.stdin.close()
            proc.wait(timeout=15)
        require(listed(sessions[0])[sessions[0]]['goal'] == '', 'stdio wrote into another session')

        if os.environ.get('MM_E2E_SPACE_HOLD') == '1':
            print(json.dumps({'MEGAMIND_HOME': str(self.root), 'company': slug, 'project': project, 'cwd': str(folder),
                              'spaces': spaces}), flush=True)
            print('space sessions fixture held; press Enter to continue', flush=True)
            sys.stdin.readline()
        for sid in sessions + [plain, bad]:
            local('DELETE', '/v1/sessions/' + sid, expected=204)
        for space in spaces:
            local('DELETE', f'/v1/companies/{slug}/spaces/{space}')

    def agent_reads(self):
        profile = AGENT_DIR / 'extensions/megamind/profile.ts'
        if not profile.exists() or not shutil.which('node'):
            print(f'SKIP Agent reader: {profile} or node missing', flush=True)
            return 'skipped'
        folder = self.root / 'accounts' / self.acc3 / 'companies'
        home = json.dumps(str(self.home))
        # The headless launch selects the profile with MEGAMIND_CONFIG=<company json>.
        config = json.dumps(str(folder / 'lumen.json'))
        script = (f'import {{ enrolledCompanies, megamindProfile }} from {json.dumps(profile.as_uri())};'
                  f'console.log(JSON.stringify(megamindProfile({{MEGAMIND_CONFIG: {config}}}, {home}).id));'
                  f'console.log(JSON.stringify(enrolledCompanies({{}}, {home})'
                  '.map(c => [c.id, c.label, c.enrollment?.endpoint, c.enrollment?.tokenFile])))')
        out = subprocess.run(['node', '--input-type=module', '-e', script], check=True, capture_output=True, text=True).stdout
        lines = out.strip().splitlines()
        require(json.loads(lines[-2]) == 'lumen', f'MEGAMIND_CONFIG selected {lines[-2]}')
        seen = json.loads(lines[-1])
        names = {slug: row['name'] for slug, row in self.companies().items()}
        want = [[slug, names[slug], self.hubs[slug] + base.PREFIXES[slug] + '/mcp', str(folder / f'{slug}.token')]
                for slug in sorted(SLUGS)]
        require(seen == want, f'Agent profile.ts read {seen}')
        return 'ok'

    def item(self, slug, project):
        device, _ = self.exchange(self.owner, self.owner_token, slug, 'owner')
        pi = self.hello(self.owner, slug, device, harness='pi', project_id=project, agent_protocol='v7')
        return self.tool(self.owner, slug, device, 'request_create', {
            'from_session': pi, 'to': 'actor:pb:' + self.users[slug], 'title': 'mm review',
            'body': 'Open this in the mapped folder', 'request_id': str(uuid.uuid4())})['id']

    def command_result(self, slug, inbox_item):
        def done():
            db = sqlite3.connect(f'file:{self.work / (slug + "-db") / "data.db"}?mode=ro', uri=True)
            try:
                row = db.execute("SELECT status, result FROM mm_device_commands WHERE kind='inbox_open' "
                                 "AND json_extract(args,'$.inbox_item')=?", (inbox_item,)).fetchone()
            finally:
                db.close()
            return json.loads(row[1]) if row and row[0] == 'done' else None
        return until(done, f'{slug} inbox_open result on the hub', 15)

    def headless_open(self):
        folder = self.work / 'arca-checkout'
        folder.mkdir()
        self.mm('map', '--company', 'arca-test', 'directory-e2e', str(folder))
        item = self.item('arca-test', 'directory-e2e')
        record = until(lambda: next(iter(self.agent_out.glob('*.json')), None), 'headless Agent launch', 30)
        seen = json.loads(record.read_text())
        config = self.root / 'accounts' / self.acc3 / 'companies' / 'arca-test.json'
        require(seen['cwd'] == str(folder.resolve()) and seen['config'] == str(config) and seen['spawn']
                and seen['home'] == str(self.home), f'headless launch {seen}')
        prefs = self.hub(self.client(), 'arca-test', 'GET', '/me/device-prefs', token=self.bearers['arca-test'])[2]
        require(str(folder) not in json.dumps(prefs), 'a local path reached the hub')
        result = self.command_result('arca-test', item)
        require(result.get('ok') is True and result.get('terminal_handle', '').startswith('headless:'),
                f'hub result {result}')

    def app_open(self):
        folder = self.work / 'lumen-checkout'
        folder.mkdir()
        self.mm('map', '--company', 'lumen', 'directory-e2e', str(folder))
        endpoint = json.loads((self.root / 'mm' / 'api.json').read_text())
        host = urlsplit(endpoint['url']).netloc
        auth = {'Authorization': 'Bearer ' + endpoint['token']}
        conn = http.client.HTTPConnection(host, timeout=30)
        conn.request('GET', '/v1/events?handle=inbox_open', headers=auth)
        stream = conn.getresponse()
        require(stream.status == 200, 'local event stream refused')
        events = []

        def read():
            kind = None
            for raw in stream:
                line = raw.decode().rstrip('\n')
                if line.startswith('event: '):
                    kind = line[7:]
                elif line.startswith('data: ') and kind == 'inbox_open':
                    events.append(json.loads(line[6:]))
                    return
        reader = threading.Thread(target=read, daemon=True)
        reader.start()
        until(lambda: json.loads(self.mm('status', '--json'))['status']['app_subscribers'] == 1, 'App subscriber', 5)
        launched = len(list(self.agent_out.glob('*.json')))
        item = self.item('lumen', 'directory-e2e')
        until(lambda: events, 'inbox_open on the local API', 30)
        ev = events[0]
        require(ev['company'] == 'lumen' and ev['inbox_item'] == item and ev['target'] == 'project:directory-e2e'
                and ev['cwd'] == str(folder.resolve()) and ev['env']['MEGAMIND_SPAWN_COMMAND'] == ev['id'],
                f'inbox_open event {ev}')
        post = http.client.HTTPConnection(host, timeout=5)
        post.request('POST', f'/v1/inbox-open/{ev["id"]}/result', body=json.dumps({'ok': True, 'terminal_handle': 'app-pane'}),
                     headers=auth | {'Content-Type': 'application/json'})
        require(post.getresponse().status == 204, 'App result refused')
        conn.close()
        result = self.command_result('lumen', item)
        require(result.get('ok') is True and result.get('terminal_handle') == 'app-pane', f'hub result {result}')
        require(len(list(self.agent_out.glob('*.json'))) == launched, 'mm launched an Agent although the App handled it')

    def local_api(self):
        endpoint = json.loads((self.root / 'mm' / 'api.json').read_text())
        return urlsplit(endpoint['url']).netloc, {'Authorization': 'Bearer ' + endpoint['token']}

    def subscribe(self, handle, kind):
        """Subscribes to the local event stream like the App; returns the frames of kind."""
        host, auth = self.local_api()
        conn = http.client.HTTPConnection(host, timeout=60)
        self.stack.callback(conn.close)
        conn.request('GET', f'/v1/events?handle={handle}', headers=auth)
        stream = conn.getresponse()
        require(stream.status == 200, 'local event stream refused')
        frames = []

        def read():
            event = None
            try:
                for raw in stream:
                    line = raw.decode().rstrip('\n')
                    if line.startswith('event: '):
                        event = line[7:]
                    elif line.startswith('data: ') and event == kind:
                        frames.append(json.loads(line[6:]))
            except Exception:  # noqa: BLE001 - the case closes the stream under the reader
                pass
        threading.Thread(target=read, daemon=True).start()
        return conn, frames

    def local_post(self, path, body=None):
        host, auth = self.local_api()
        conn = http.client.HTTPConnection(host, timeout=30)
        try:
            data = None if body is None else json.dumps(body)
            conn.request('POST', path, body=data, headers=auth | ({'Content-Type': 'application/json'} if data else {}))
            reply = conn.getresponse()
            raw = reply.read()
            return reply.status, json.loads(raw) if raw else None
        finally:
            conn.close()

    def operator_token(self, slug):
        """P3 consents to an operator client with open and close, like Duet (contract O2)."""
        c = self.client()
        browser = self.oidc(self.p3, slug, self.users[slug])
        redirect = f'http://127.0.0.1:{port()}/callback'
        client_id = self.hub(c, slug, 'POST', '/oauth/register', 201, body={
            'client_name': 'mm e2e operator', 'redirect_uris': [redirect],
            'token_endpoint_auth_method': 'none', 'grant_types': ['authorization_code'],
        })[2]['client_id']
        state, verifier = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
        base_q = dict(client_id=client_id, resource=self.hubs[slug] + base.PREFIXES[slug] + '/mcp')
        q = dict(base_q, redirect_uri=redirect, state=state, response_type='code', scope='megamind open close',
                 code_challenge_method='S256', code_challenge=b64(hashlib.sha256(verifier.encode()).digest()))
        path = '/oauth/authorize?' + urlencode(q)
        approved = self.hub(c, slug, 'POST', path, token=browser, form={'action': 'approve', 'operator_scopes': 'open close'})[2]
        location, query = split_callback(approved['redirect_uri'])
        require(location == redirect and query['state'] == state, 'operator OAuth callback')
        return self.hub(c, slug, 'POST', '/oauth/token', form=dict(
            base_q, grant_type='authorization_code', code=query['code'], redirect_uri=redirect,
            code_verifier=verifier))[2]['access_token']

    def operator_status(self, slug, token, command_id):
        def done():
            row = self.tool(self.client(), slug, token, 'operator_command_status', {'command_id': command_id})
            return row if row.get('status') in ('done', 'failed') else None
        return until(done, f'{slug} operator command {command_id} settled', 30)

    def operator_open(self):
        slug = 'lumen'
        folder = (self.work / 'lumen-checkout').resolve()
        token = self.operator_token(slug)
        # With an App subscribed as operator handler, mm forwards the open.
        conn, frames = self.subscribe('inbox_open,operator', 'device_command')
        launched = len(list(self.agent_out.glob('*.json')))
        command = self.tool(self.client(), slug, token, 'session_open',
                            {'harness': 'pi', 'cwd': str(folder), 'title': 'mm operator'})['command_id']
        until(lambda: frames, 'device_command on the local API', 30)
        ev = frames[0]
        require(ev['id'] == command and ev['kind'] == 'open' and ev['company'] == slug and ev['account'] == self.acc3
                and ev['args'].get('cwd') == str(folder) and ev['env'].get('MEGAMIND_OPEN_COMMAND_ID') == command
                and ev['env'].get('MEGAMIND_CONFIG') == ev['config_path'], f'device_command event {ev}')
        code, _ = self.local_post(f'/v1/device-commands/{command}/result', {'ok': True, 'terminal_handle': 'app-operator-pane'})
        require(code == 204, f'App operator result refused ({code})')
        conn.close()
        row = self.operator_status(slug, token, command)
        require(row['status'] == 'done' and row.get('result', {}).get('terminal_handle') == 'app-operator-pane',
                f'hub operator status {row}')
        require(len(list(self.agent_out.glob('*.json'))) == launched, 'mm launched an Agent although the App took the open')
        # Without a subscriber, mm opens Pi headless in the company folder.
        until(lambda: json.loads(self.mm('status', '--json'))['status']['app_subscribers'] == 0, 'App gone', 5)
        command = self.tool(self.client(), slug, token, 'session_open', {'harness': 'pi', 'cwd': str(folder)})['command_id']
        record = until(lambda: next(iter(self.agent_out.glob(f'{command}.json')), None), 'headless operator open', 30)
        seen = json.loads(record.read_text())
        require(seen['cwd'] == str(folder) and seen['open'] == command and not seen['spawn'], f'headless open {seen}')
        row = self.operator_status(slug, token, command)
        require(row['status'] == 'done' and row.get('result', {}).get('terminal_handle', '').startswith('headless:'),
                f'hub headless open status {row}')
        # Open by project: the hub sees project ids only; mm resolves its own folder.
        command = self.tool(self.client(), slug, token, 'session_open', {'harness': 'pi', 'project_id': 'directory-e2e'})['command_id']
        record = until(lambda: next(iter(self.agent_out.glob(f'{command}.json')), None), 'headless open by project', 30)
        seen = json.loads(record.read_text())
        require(seen['cwd'] == str(folder) and seen['open'] == command, f'headless open by project {seen}')
        row = self.operator_status(slug, token, command)
        require(row['status'] == 'done', f'hub open by project status {row}')
        # An unregistered folder is refused, not opened.
        command = self.tool(self.client(), slug, token, 'session_open', {'harness': 'pi', 'cwd': str(self.work)})['command_id']
        row = self.operator_status(slug, token, command)
        require(row['status'] == 'failed' and row.get('result', {}).get('error_code') == 'cwd_not_registered',
                f'unregistered cwd status {row}')

    def account_switch(self):
        folder = self.root / 'accounts'
        self.mm_login(self.owner, self.acc_founder)
        until(lambda: all(r['enrolled'] for r in self.companies().values()) and len(self.companies()) == 2,
              'founder companies enrolled', 40)
        require(json.loads((self.root / 'active.json').read_text()) == {'account': self.acc_founder}, 'active.json after login')
        require(not (folder / self.acc3 / 'companies').exists() or not any((folder / self.acc3 / 'companies').iterdir()),
                'P3 files kept while the founder is active')
        founder_bearer = (folder / self.acc_founder / 'companies' / 'lumen.token').read_text().strip()
        accounts = {a['id']: a for a in json.loads(self.mm('accounts', '--json'))}
        require(set(accounts) == {self.acc3, self.acc_founder} and accounts[self.acc_founder]['active']
                and accounts[self.acc3]['signed_in'] and accounts[self.acc3]['companies'] == 2, f'accounts {accounts}')
        code, status = self.local_post('/v1/account/switch', {'account': self.acc3})
        require(code == 200 and status['account']['id'] == self.acc3, f'switch answered {code} {status}')
        rows = until(lambda: (lambda c: c if len(c) == 2 and all(r['enrolled'] for r in c.values()) else None)(self.companies()),
                     'P3 companies enrolled again', 40)
        require(rows['lumen']['projects'].get('directory-e2e') == str((self.work / 'lumen-checkout').resolve()),
                f'P3 lost its folder map: {rows["lumen"]}')
        require(json.loads((self.root / 'active.json').read_text()) == {'account': self.acc3}, 'active.json after switch')
        require(not (folder / self.acc_founder / 'companies').exists()
                or not any((folder / self.acc_founder / 'companies').iterdir()), 'founder files kept after the switch')
        code = until(lambda: (lambda s: s if s in base.DENIED else None)(
            self.hub(self.client(), 'lumen', 'GET', '/me/device-prefs', None, token=founder_bearer)[0]),
            'founder device revoked', 10)
        for slug in SLUGS:
            self.bearers[slug] = (folder / self.acc3 / 'companies' / f'{slug}.token').read_text().strip()
        return f'founder device refused with {code}'

    def shutdown(self):
        proc = self.children['mm-daemon']
        code, body = self.local_post('/v1/shutdown')
        require(code == 202 and body == {'stopping': True}, f'shutdown answered {code} {body}')
        until(lambda: proc.poll() is not None, 'mm daemon exit', 10)
        require(proc.returncode == 0, f'mm daemon exit code {proc.returncode}')
        require(not (self.root / 'mm' / 'api.json').exists(), 'api.json left after shutdown')

    def removal(self):
        started = time.monotonic()
        self.site_api(self.owner, self.owner_token, 'DELETE', f'/companies/arca-test/members/{self.acc3}', 204)
        folder = self.root / 'accounts' / self.acc3 / 'companies'
        until(lambda: not (folder / 'arca-test.json').exists() and not (folder / 'arca-test.token').exists(),
              'arca-test files removed', 10)
        elapsed = time.monotonic() - started
        require(elapsed < 10, f'removal took {elapsed:.1f}s')
        status = self.hub(self.client(), 'arca-test', 'GET', '/me/device-prefs', None, token=self.bearers['arca-test'])[0]
        require(status in base.DENIED, f'removed device still works ({status})')
        require((folder / 'lumen.json').exists(), 'removal touched another company')
        rows = self.companies()
        require(list(rows) == ['lumen'], f'mm still lists {list(rows)}')
        return f'{elapsed:.1f}s'

    def logout(self):
        out = self.mm('logout')
        require(json.loads((self.root / 'active.json').read_text()) == {'signed_out': True}, 'active.json after logout')
        require(not (self.root / 'accounts' / self.acc3 / 'companies').exists(), 'company files after logout')
        status = json.loads(self.mm('status', '--json'))['status']
        require(not status['signed_in'], 'still signed in')
        code = self.hub(self.client(), 'lumen', 'GET', '/me/device-prefs', None, token=self.bearers['lumen'])[0]
        require(code in base.DENIED, f'lumen device still works after logout ({code})')
        require(status['pending_revocations'] == 0, f'revocation still pending: {status}')
        # Contract §6: self-revoke is idempotent for the revoked bearer.
        code, _, body = self.hub(self.client(), 'lumen', 'POST', '/devices/self/revoke', None, token=self.bearers['lumen'])
        require(code == 200 and body == {'revoked': True}, f'repeated self-revoke: {code} {body}')
        return 'lumen device revoked by devices/self/revoke'


def main():
    keep = os.environ.get('MEGAMIND_E2E_KEEP') == '1'
    temp = tempfile.mkdtemp(prefix='mm-node-')
    failed = False
    with contextlib.ExitStack() as stack:
        # Registered first, so it runs after every child process stopped.
        stack.callback(lambda: None if keep or failed else shutil.rmtree(temp, True))
        h = MM(Path(temp), stack)
        try:
            h.case('Build control, hub and mm with the local TLS root', lambda: (h.build(('control', 'hub'), False), h.build_mm()))
            h.case('Control plane, two hubs, P3 invited to both', lambda: (h.boot_control(), h.boot_ops_fixtures(), h.boot()))
            h.case('mm login: browser PKCE through the loopback', h.mm_login)
            h.case('mm exchanges and writes byte-exact Agent files; prefs carry no paths', h.companies_written)
            h.case('Shared space, human post, preview, cursor and local SSE', h.person_chat)
            h.case('Space sessions: two Spaces of one project, launch hints, work, lists, guest, stdio binding', h.space_sessions)
            if os.environ.get('MM_E2E_SPACE_ONLY') == '1':
                return 0
            if os.environ.get('MM_E2E_CHAT_ONLY') == '1':
                return 0
            print('  Agent reader:', h.case('Agent profile.ts loads the companies mm wrote', h.agent_reads), flush=True)
            h.case('inbox_open v2 without App -> headless Agent in the mapped folder', h.headless_open)
            h.case('inbox_open v2 with App subscribed -> local API event and App result', h.app_open)
            h.case('operator open -> App subscriber (handle=operator), then headless, then by project_id, then cwd_not_registered', h.operator_open)
            print(' ', h.case('Account switch: founder login, list, switch back to P3 with folder map kept', h.account_switch), flush=True)
            print('  Removal took', h.case('Removal: files gone and hub access lost in < 10 s', h.removal), flush=True)
            print(' ', h.case('mm logout removes Agent files', h.logout), flush=True)
            h.case('POST /v1/shutdown stops the daemon and removes api.json', h.shutdown)
        except (AssertionError, OSError, ValueError, KeyError, AttributeError, subprocess.SubprocessError) as error:
            print(f'FAIL: {error}', flush=True)
            print(f'Workspace: {temp}', flush=True)
            failed = True
        finally:
            print('\nResult  Case')
            for name, status in h.rows:
                print(f'{status:6}  {name}')
    return 1 if failed else 0


if __name__ == '__main__':
    raise SystemExit(main())
