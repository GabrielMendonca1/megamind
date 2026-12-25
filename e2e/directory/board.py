"""The company board, on the day the live server gets it.

Before: the server that is live (OLD_SERVER, from its commit) with two companies.
Ana has today's mm, Bob 0.6.0 and Caio 0.5.0, who signed in before it. They have notes on a project's
board, an open question and a claim. Ana's mm against that server has no board
and says so.

Then the server is replaced on the same data. Nothing of before is lost, the older
mm go on, and the board works for all of them: a post, a task taken once, a
thread, the answer to the poster, an offer to an idle session, a taker that
vanishes, the event on the Desktop's stream, a company that sees nothing of the
other. A step back to the old server and forward again keeps it all.

    e2e/directory/board.sh
"""
import contextlib
import http.client
import json
import shutil
import subprocess
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from urllib.parse import urlsplit

import acceptance as acc
import guarantees as g
import run as base
from run import require, until
from upgrade import Upgrade

OLD_SERVER, MM_060, MM_050 = '28cced1', 'v0.6.0', '0eada10'
SIGN_IN_050 = '8d50f11'  # the last server where 0.5.0 could sign in
CO, SECOND = acc.CO, acc.SECOND
FEATURE = 'company_board_v1'


class Person(g.Person):
    exe = 'mm'

    def start_mm(self):
        self.bin = self.h.work / self.exe
        self.env['MEGAMIND_AUTO_UPDATE'] = '0'
        super().start_mm()

    def hub(self, method, path, body=None, expected=200, slug=CO):
        return self.local(method, f'/hub/{slug}{path}', body, expected)

    def board(self, query='', slug=CO):
        return self.hub('GET', '/board' + query, slug=slug)['items']

    def watch_events(self):
        """The Desktop's stream of mm: every board event."""
        self.events = []
        endpoint = json.loads((self.root / 'mm' / 'api.json').read_text())
        conn = http.client.HTTPConnection(urlsplit(endpoint['url']).netloc)
        conn.request('GET', '/v1/events', headers={'Authorization': 'Bearer ' + endpoint['token']})
        reply = conn.getresponse()

        def read():
            kind = ''
            with contextlib.suppress(OSError, ValueError, AttributeError):
                for line in reply:
                    line = line.decode().strip()
                    if line.startswith('event: '):
                        kind = line[7:]
                    elif line.startswith('data: ') and kind == 'board':
                        self.events.append(json.loads(line[6:]))
        threading.Thread(target=read, daemon=True).start()


class Bob(Person):
    exe = 'mm060'


class Caio(Person):
    """0.5.0 has the tools under their old names, and takes the session as an argument."""
    exe = 'mm050'
    old = {'send_message': ('send', {}), 'reply_request': ('reply', {}), 'claim_area': ('task', {'op': 'claim'}), 'read_board': ('task', {'op': 'board'})}

    def mcp(self, name, args, session):
        name, extra = self.old[name]
        args = {{'project': 'project_id'}.get(k, k): v for k, v in args.items()}
        return super().mcp(name, args | extra | {'session_id': session}, session)


class Board(Upgrade):
    def programs(self):
        self.make_cert()
        self.overlay = {}
        self.build(('megamind',), False)
        self.build_mm()
        for name, commit in (('megamind-old', OLD_SERVER), ('megamind-050', SIGN_IN_050)):
            self.go_build(name, self.source('src-' + name, commit, 'server') / 'server', 'cmd/megamind')
        self.go_build('mm060', self.source('src060', MM_060, 'node') / 'node', 'cmd/mm', '-ldflags', '-X megamind/node/internal/engine.Version=0.6.0')

    def before(self):
        self.server_exe = 'megamind-050'
        self.boot_server()
        self.hubs = dict.fromkeys((CO, SECOND), self.site)
        # 0.5.0 knows one address, fixed when it was built.
        node = self.source('src050', MM_050, 'node') / 'node'
        engine = node / 'internal/engine/engine.go'
        text = engine.read_text()
        require(text.count('https://megamind.ogtecnologia.com.br') == 1, '0.5.0 is not what this test expects')
        engine.write_text(text.replace('https://megamind.ogtecnologia.com.br', self.site))
        self.go_build('mm050', node, 'cmd/mm', '-ldflags', '-X megamind/node/internal/engine.ReleaseChannel=production -X megamind/node/internal/engine.Version=0.5.0')

        for slug in (CO, SECOND):
            self.add_company(slug, acc.ANA)
        self.ana, self.bob, self.caio = (cls(self, name, f'{name}@example.test') for cls, name in ((Person, 'ana'), (Bob, 'bob'), (Caio, 'caio')))
        for p in (self.bob, self.caio):
            self.invite(self.ana.browser, self.ana.token, p.browser, p.token, CO, p.email)
        for p, slugs in ((self.caio, (CO,)), (self.ana, (CO, SECOND)), (self.bob, (CO,))):
            p.start_mm()
            p.login_mm('' if p is self.caio else None)
            p.wait_enrolled(slugs)
            if p is self.caio:
                self.stop_server()
                self.server_exe = 'megamind-old'
                self.start_server()
        self.caio.wait_enrolled((CO,))
        self.project = self.hub(self.client(), CO, 'POST', '/projects', token=self.ana.bearer[CO],
                                body={'repo_url': 'https://github.com/local-fixture/alpha'})[2]['id']
        for p in (self.ana, self.bob, self.caio):
            p.folder = self.work / f'{p.name}-alpha'
            p.folder.mkdir()
            p.local('PUT', f'/v1/companies/{CO}/projects/{self.project}/folder', {'folder': str(p.folder)})
            p.session = p.open(p.folder, f'{p.name} at work')[0]
            p.drain(p.session)
        outside = self.work / 'ana-outside'
        outside.mkdir()
        self.outside_session = self.ana.open(outside, 'ana outside')[0]

        self.ana.ok('post_note', {'kind': 'decision', 'text': 'We use postgres'}, self.ana.session)
        self.caio.ok('claim_area', {'task': 'api', 'areas': ['server/']}, self.caio.session)
        self.pending = self.ask(self.ana, self.bob, 'asked before the board')
        require(FEATURE not in self.ana.companies()[CO]['features'], 'the old server announces a board')
        for tool, args in (('send_message', {'to': 'board', 'body': 'x'}), ('delegate_task', {'to': 'board', 'title': 't', 'body': 'x'})):
            refused, out = self.ana.mcp(tool, args, self.ana.session)
            require(refused and out['error']['code'] == 'unsupported_feature', f'{tool} against the old server: {out}')
        require('We use postgres' in json.dumps(self.ana.ok('read_board', {'project': self.project}, self.ana.session)), 'the board of a project')
        require('We use postgres' in json.dumps(self.ana.ok('read_board', {}, self.ana.session)), 'read_board against the old server')

    def replace(self, exe):
        self.stop_server()
        self.server_exe = exe
        self.start_server()
        for p, slugs in ((self.ana, (CO, SECOND)), (self.bob, (CO,)), (self.caio, (CO,))):
            p.wait_enrolled(slugs)

    def goes_on(self, when):
        for one, other in ((self.ana, self.caio), (self.caio, self.bob), (self.bob, self.ana)):
            self.message(one, other, f'{when}: {one.name} to {other.name}')

    def after(self):
        self.replace('megamind')
        ana, bob, caio = self.ana, self.bob, self.caio
        until(lambda: FEATURE in ana.companies()[CO]['features'], 'the company announces its board', 90)
        require(FEATURE not in json.loads(ana.mm('status', '--json'))['status']['features'], 'mm offers the board to the Desktop')
        self.answer(ana, bob, self.pending, 'answered after the board')
        self.goes_on('after')
        items = ana.board()
        require([(i['kind'], i['body'], i['project']) for i in items] == [('decision', 'We use postgres', self.project)], f'{items}')
        require(items[0]['by']['id'] == ana.companies()[CO]['user'], f'by.id is not the user of /v1/companies: {items[0]}')
        for p in (bob, caio):
            out = json.dumps(p.ok('read_board', {'project': self.project}, p.session))
            require('We use postgres' in out and 'server/' in out, f'{p.exe}: {out}')

    def works_together(self):
        """A task posted by an agent, taken by an older mm, with a thread."""
        ana, bob, caio = self.ana, self.bob, self.caio
        ana.watch_events()
        for p in (ana, bob, caio):  # busy: nothing is offered here
            p.local('PUT', f'/v1/sessions/{p.session}', {'busy': True}, expected=(200, 204))
        time.sleep(3)
        task = ana.ok('delegate_task', {'to': 'board', 'title': 'Port the build', 'body': 'To arm64', 'project': self.project}, ana.session)['id']
        ana.hub('POST', '/send', {'to': 'board', 'body': 'docker does not work here', 'reply_to': task, 'request_id': '01000000-0000-4000-8000-000000000001'})
        with ThreadPoolExecutor(2) as pool:
            tries = list(pool.map(lambda p: p.mcp('reply_request', {'id': task, 'status': 'accepted'}, p.session), (bob, caio)))
        require(sorted(refused for refused, _ in tries) == [False, True], f'one of two takes it: {tries}')
        winner, loser = (bob, caio) if not tries[0][0] else (caio, bob)
        lost = next(out for refused, out in tries if refused)
        require(lost['error']['code'] == 'already_taken' and winner.name in lost['error']['message'], f'{lost}')
        require('docker does not work here' in json.dumps(next(out for refused, out in tries if not refused)), 'the taker did not get the thread')
        taker = ana.hub('GET', f'/board/{task}')['post']['taken_by']
        require((taker['name'], taker['session_id']) == (winner.name, winner.session), f'{taker}')

        ana.hub('POST', '/send', {'to': 'board', 'body': 'use the cache', 'reply_to': task})
        for p in (ana, winner):
            got = g.mentions(p.wait_item(p.session, 'use the cache'), 'use the cache')
            require(len(got) == 1 and got[0]['wake'] and '[person]' in got[0]['label'], f'{p.name}: {got}')
        require(not g.mentions(loser.deliveries(loser.session)[0], 'use the cache'), 'a reply reached somebody else')
        winner.ok('reply_request', {'id': task, 'status': 'done', 'result': 'commit abc'}, winner.session)
        got = g.mentions(ana.wait_item(ana.session, 'commit abc'), 'commit abc')
        require(len(got) == 1 and winner.name in got[0]['label'], f'{got}')
        ready = ana.ok('wait_for', {'ids': [task], 'timeout_s': 5}, ana.session)['ready']
        require(ready[0]['state'] == 'done' and ready[0]['result'] == 'commit abc', f'{ready}')
        want = {'company': CO, 'account': ana.account, 'project': self.project, 'id': task}
        until(lambda: ana.events.count(want) >= 5, 'post, two replies, take and result on /v1/events', 10)
        self.task = task

    def person(self):
        """What the Desktop does, through mm."""
        ana, bob = self.ana, self.bob
        body = {'to': 'board', 'title': 'Buy paper', 'body': 'A4', 'ask': True, 'request_id': '01000000-0000-4000-8000-000000000002'}
        one, two = (ana.hub('POST', '/send', body) for _ in range(2))
        require(one['id'] == two['id'], 'a retry posted twice')
        ana.hub('POST', f'/me/requests/{one["id"]}/reply', {'status': 'accepted'})
        # 0.6.0 has no route for the board, but its reply route passes.
        error = bob.hub('POST', f'/me/requests/{one["id"]}/reply', {'status': 'done'}, 409)['error']
        require(error['code'] == 'already_taken' and error['taken_by']['id'] == ana.companies()[CO]['user'], f'{error}')
        ana.hub('POST', f'/me/requests/{one["id"]}/reply', {'status': 'cancelled'})
        require([i['state'] for i in ana.board('?state=done&limit=1')] == ['cancelled'], 'not cancelled')
        require(ana.board(slug=SECOND) == [], 'a post of one company is on the board of the other')
        ana.hub('GET', f'/board/{one["id"]}', expected=404, slug=SECOND)

    def outside(self):
        """A session of no company says which board; mm does not guess."""
        ana = self.ana
        refused, out = ana.mcp('send_message', {'to': 'board', 'body': 'private thought'}, self.outside_session)
        require(refused and (out['error']['code'], out['error']['candidates']) == ('ambiguous_company', [CO, SECOND]), f'{out}')
        ana.ok('send_message', {'to': 'board', 'body': 'only for beta', 'company': SECOND}, self.outside_session)
        require([i['body'] for i in ana.board(slug=SECOND)] == ['only for beta'], 'not in the company it named')
        require('only for beta' not in json.dumps(ana.board()), 'in the other company')

    def offered(self):
        """An idle session of the poster is asked; it vanishes with the task, which opens again."""
        ana, bob = self.ana, self.bob
        ana.drain(ana.session)
        for p in (ana, bob):
            p.local('PUT', f'/v1/sessions/{p.session}', {'busy': False}, expected=(200, 204))
        time.sleep(3)
        post = ana.hub('POST', '/send', {'to': 'board', 'title': 'Sweep the logs', 'body': 'Older than a year', 'ask': True, 'project': self.project})['id']
        got = g.mentions(ana.wait_item(ana.session, 'Sweep the logs'), 'Sweep the logs')
        require(len(got) == 1 and got[0]['wake'] and 'Megamind [system]' in got[0]['label'] and "person's OK" in got[0]['text'], f'{got}')
        require(not g.mentions(bob.deliveries(bob.session)[0], 'Sweep the logs'), 'offered to another person')
        ana.ok('reply_request', {'id': post, 'status': 'accepted'}, ana.session)
        ana.close(ana.session)
        self.set_row(CO, 'mm_agents', 'session_id', ana.session, last_seen='2026-01-01 00:00:00.000Z')
        until(lambda: ana.hub('GET', f'/board/{post}')['post']['state'] == 'open', 'the task opens again by itself', 90)
        thread = ana.hub('GET', f'/board/{post}')['thread']
        require([e.get('kind') for e in thread] == ['system'] and 'no heartbeat' in thread[0]['body'], f'{thread}')
        ana.session = ana.open(ana.folder, 'ana again')[0]

    def back_and_forward(self):
        before = self.ana.board()
        self.replace('megamind-old')
        self.goes_on('old server again')
        self.replace('megamind')
        self.goes_on('new server again')
        after = self.ana.board()
        require(after == before, f'the board changed:\n{before}\n{after}')
        require(self.ana.hub('GET', f'/board/{self.task}')['post']['result'] == 'commit abc', 'the result')


STEPS = [
    ('the live server, with mm of today, 0.6.0 and 0.5.0', Board.before),
    ('the new server on the same data: nothing lost, the older mm go on', Board.after),
    ('a task of an agent: one taker, its thread, the answer', Board.works_together),
    ('a person posts, takes, is refused and cancels; the companies are apart', Board.person),
    ('a session outside the companies names one', Board.outside),
    ('an offer to an idle session; its taker vanishes', Board.offered),
    ('back to the live server and forward again', Board.back_and_forward),
]


def main():
    temp = Path(tempfile.mkdtemp(prefix='mm-board-')).resolve()
    with contextlib.ExitStack() as stack:
        stack.callback(shutil.rmtree, temp, True)
        stack.callback(lambda: subprocess.run(['pkill', '-f', f'{temp}.*mm agent-host'], check=False))
        h = Board(temp, stack)
        print('Building the servers and the three mm', flush=True)
        h.programs()
        for name, step in STEPS:
            print(f'… {name}', flush=True)
            step(h)
    print('PASS    the company board, from the live server')


if __name__ == '__main__':
    main()
