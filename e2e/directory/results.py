"""A session opened with a task answers who opened it, across two computers.

Ana has two computers in one company. A session on the first, and her personal
agent, open sessions on the second. The real server and two real mm daemons; the
Agent is played at mm's local API, with a process of its own for each session.

It begins on the server that is live today (LIVE_SERVER, built from its commit),
with this mm and mm 0.6.0, and goes on with this server on the same data.

    e2e/directory/results.sh
"""
import contextlib
import json
import re
import shutil
import subprocess
import tempfile
import time
import traceback
import uuid
from pathlib import Path

import acceptance as acc
import guarantees as g
import run as base
import upgrade
from run import require, until

LIVE_SERVER = '28cced1'
MM_060 = 'v0.6.0'
CO, ANA = acc.CO, acc.ANA


class Results(upgrade.Upgrade):
    def computer(self, name, project, person=g.Person, exe='mm'):
        p = person(self, name, ANA)
        p.bin = self.work / exe
        p.start_mm()
        p.login_mm()
        p.wait_enrolled((CO,))
        p.folder = self.work / f'{name}-{project}'
        p.folder.mkdir()
        p.local('PUT', f'/v1/companies/{CO}/projects/{project}/folder', {'folder': str(p.folder)})
        return p

    def restart_mm(self, p, exe=None):
        p.mm('stop')
        self.children['mm-' + p.name].wait(timeout=20)
        if exe:
            p.bin = self.work / exe
        p.start_mm()
        p.wait_enrolled((CO,))

    # -- the Agent
    def comes(self, command, results=True):
        """The Agent mm started for command opens its session."""
        def launched():
            for f in self.agent_out.glob('*.json'):
                if json.loads(f.read_text())['open'] == command:
                    return f
        file = until(launched, 'the Agent is started on the second computer', 30)
        self.prompt = json.loads(until(lambda: file.with_name(file.name + '.prompt').exists() and file.with_name(file.name + '.prompt').read_text(), 'the prompt', 10))['message']
        process = subprocess.Popen(['sleep', '600'])
        self.stack.callback(process.kill)
        child = {'id': str(uuid.uuid4()), 'process': process, 'command': command}
        self.register(child, results)
        require(self.inbox_of(child) == [], 'the prompt came twice')
        return child

    def register(self, child, results=True):
        body = {'session_id': child['id'], 'cwd': str(self.two.folder), 'pid': child['process'].pid, 'harness': 'pi', 'label': 'The child',
                'open_command_id': child['command']}
        out = self.two.local('POST', '/v1/sessions', body | ({'results': True} if results else {}))
        require(out['hub']['state'] == 'mirrored', f'the child is not in the company: {out}')

    def inbox_of(self, child):
        return self.two.deliveries(child['id'])[0]

    def says(self, child, outcome, text):
        self.two.local('POST', f'/v1/sessions/{child["id"]}/result', {'outcome': outcome, 'text': text}, expected=204)

    def busy(self, child, busy):
        self.two.local('PUT', f'/v1/sessions/{child["id"]}', {'busy': busy}, expected=(200, 204))

    # -- the opener
    def ask_open(self, prompt, tracked=True):
        out = self.one.ok('start_session', {'project': 'alpha', 'prompt': prompt}, self.one.session)
        require(bool(out.get('task_id')) == tracked, f'task_id: {out}')
        return out

    def opened(self, prompt='', results=True):
        """start_session waits for the session: the Agent comes meanwhile. The same words twice in a minute are one start."""
        self.asked = prompt = prompt or f'count the files {uuid.uuid4().hex[:6]}'
        seen = {json.loads(f.read_text())['open'] for f in self.agent_out.glob('*.json')}
        with base.ThreadPoolExecutor(max_workers=1) as worker:
            starting = worker.submit(self.ask_open, prompt, self.tracked)
            command = until(lambda: next((c for f in self.agent_out.glob('*.json') if (c := json.loads(f.read_text())['open']) not in seen), None), 'the launch', 30)
            child = self.comes(command, results)
            out = starting.result(timeout=40)
        require(out['state'] == 'started' and out['session']['session_id'] == child['id'], f'started: {out}')
        self.task = out.get('task_id')
        return child

    def told(self, *words, seconds=40):
        """The one item that reaches the opener."""
        got = self.one.wait_item(self.one.session, words[0], seconds)
        require(len(got) == 1 and all(w in got[0]['text'] for w in words), f'the opener got {[i["text"] for i in got]}, not one item with {words}')
        return got[0]

    def nothing(self, seconds=6):
        time.sleep(seconds)
        got, _ = self.one.deliveries(self.one.session)
        require(not got, f'the opener is woken again: {[i["text"] for i in got]}')

    def waits(self, seconds=0):
        out = self.one.ok('wait_for', {'ids': [self.task], 'timeout_s': seconds}, self.one.session)
        return out['ready'][0] if out['ready'] else None

    # -- steps
    def begin(self):
        self.go_build('megamind-live', self.source('src-live', LIVE_SERVER, 'server') / 'server', 'cmd/megamind')
        self.go_build('mm060', self.source('src060', MM_060, 'node') / 'node', 'cmd/mm')
        self.server_exe = 'megamind-live'
        self.boot_server()
        self.owner_link = self.add_company(CO, ANA, 'Acme')
        self.hubs = {CO: self.site}
        self.one = one = acc.Owner(self, 'ana', ANA)
        one.bin = self.work / 'mm'
        one.start_mm()
        one.login_mm()
        one.wait_enrolled((CO,))
        for repo in ('alpha', 'home-base'):
            self.hub(self.client(), CO, 'POST', '/projects', token=one.bearer[CO], body={'repo_url': f'https://github.com/local-fixture/{repo}'})
        one.folder = self.work / 'ana-home'
        one.folder.mkdir()
        one.local('PUT', f'/v1/companies/{CO}/projects/home-base/folder', {'folder': str(one.folder)})
        # Only the second computer has the project.
        self.two = self.computer('ana2', 'alpha')
        one.session = one.open(one.folder, 'the opener')[0]
        one.drain(one.session)
        self.muse = self.connect_agent(one.browser, 'Muse', 'https://agents.muse.example/oauth/callback', (CO,))

    def live(self):
        """This mm with the live server: sessions open as before, and no task is promised."""
        self.tracked = False
        child = self.before = self.opened('opened before the update')
        self.says(child, 'ended', 'nobody asked for this')
        self.nothing()
        require(self.prompt == 'opened before the update', f'the prompt changed: {self.prompt}')

    def update_server(self):
        self.stop_server()
        self.server_exe = 'megamind'
        self.start_server()
        for p in (self.one, self.two):
            p.wait_enrolled((CO,))
        # The session of before goes on, without a task.
        self.one.ok('send_message', {'to': self.before['id'], 'body': 'still there?'}, self.one.session)
        require(g.mentions(self.two.wait_item(self.before['id'], 'still there?'), 'still there?'), 'the session of before is lost')
        self.says(self.before, 'ended', 'yes')
        self.nothing()

    def mm060(self):
        """0.6.0 on the computer that opens it: it never says that it reports, so nothing hangs. As the
        opener's computer, it shows that the task is not done."""
        self.restart_mm(self.two, 'mm060')
        self.tracked = False
        self.opened('to a computer with 0.6.0', results=False)
        self.nothing(3)
        self.restart_mm(self.two, 'mm')
        self.tracked = True
        self.restart_mm(self.one, 'mm060')
        self.one.session = self.one.open(self.one.folder, 'the opener on 0.6.0')[0]
        self.one.drain(self.one.session)
        child = self.opened()
        self.says(child, 'ended', 'Which files?')
        got = self.told('Which files?', f'your request {self.task} is in_progress')
        require('done' not in got['label'], f'0.6.0 shows a success: {got["label"]}')
        child['process'].kill()
        child['process'].wait()
        self.told('Which files?', f'your request {self.task} is failed', seconds=60)
        self.restart_mm(self.one, 'mm')
        self.one.session = self.one.open(self.one.folder, 'the opener')[0]
        self.one.drain(self.one.session)

    def question_and_report(self):
        child = self.opened()
        require(self.prompt.endswith(f'id {self.task}\n\n{self.asked}') and 'finish with reply_request' in self.prompt, f'the prompt: {self.prompt}')
        require(self.waits() is None, 'ready before anything was said')
        self.busy(child, True)
        self.busy(child, False)
        self.says(child, 'ended', 'Which database?')
        self.says(child, 'ended', 'Which database?')
        self.told('Which database?', 'last message from', 'not a confirmed result', 'still open')
        ready = self.waits()
        require((ready['state'], ready['ended_by']) == ('in_progress', 'turn_ended'), f'{ready}')
        self.one.ok('send_message', {'to': child['id'], 'body': 'Postgres', 'reply_to': self.task}, self.one.session)
        require(self.waits() is None, 'the question is still its answer')
        require(g.mentions(self.two.wait_item(child['id'], 'Postgres'), 'Postgres'), 'the child never got it')
        # It reports by itself, and mm sees its turn end and its close.
        self.two.ok('reply_request', {'id': self.task, 'status': 'done', 'result': '42 files in Postgres'}, child['id'])
        self.says(child, 'ended', 'I reported.')
        self.told('42 files in Postgres', f'your task {self.task} is done')
        self.two.close(child['id'])
        self.nothing(20)
        ready = self.waits()
        require((ready['state'], ready['ended_by'], ready['result']) == ('done', 'reported', '42 files in Postgres'), f'{ready}')

    def gone(self):
        """Killed; closed; closed and back; stopped by the opener; never started."""
        child = self.opened()
        child['process'].kill()
        child['process'].wait()
        self.told('its process ended without a report', seconds=60)
        require(self.waits()['ended_by'] == 'crashed', f'{self.waits()}')

        child = self.opened()
        self.two.close(child['id'])
        self.register(child)  # /reload
        self.nothing(20)
        self.two.close(child['id'])
        self.told('the session closed without a report', seconds=60)
        self.register(child)
        self.two.ok('reply_request', {'id': self.task, 'status': 'done', 'result': 'after all'}, child['id'])
        self.told('after all', 'is done')

        child = self.opened()
        self.one.ok('stop_session', {'session': child['id']}, self.one.session)
        self.two.close(child['id'])
        self.nothing(20)
        require(self.waits()['ended_by'] == 'closed', f'{self.waits()}')

        away = self.two.folder.with_name('away')
        self.two.folder.rename(away)
        out = self.ask_open('no folder')
        self.task = out['task_id']
        self.told('the session never started', 'path_rejected')
        away.rename(self.two.folder)

    def server_away(self):
        """What the child says while the server is away and mm restarts arrives once."""
        child = self.opened()
        self.stop_server()
        self.says(child, 'ended', 'said to nobody')
        time.sleep(4)
        self.two.mm('stop')
        self.children['mm-ana2'].wait(timeout=20)
        self.two.start_mm()
        self.start_server()
        for p in (self.one, self.two):
            p.wait_enrolled((CO,))
        self.register(child)
        self.told('said to nobody', 'last message from', seconds=90)
        self.nothing(10)
        self.two.ok('reply_request', {'id': self.task, 'status': 'failed', 'result': 'no access'}, child['id'])
        self.told('no access', 'is failed')

    def personal_agent(self):
        """The owner's words, one version; the answer in the agent's inbox; and by the task's id after it connects again."""
        def told(token, name, **args):
            refused, text = self.agent_call(token, name, args)
            require(not refused, f'{name}: {text}')
            return json.loads(text)
        seen = {json.loads(f.read_text())['open'] for f in self.agent_out.glob('*.json')}
        with base.ThreadPoolExecutor(max_workers=1) as worker:
            starting = worker.submit(told, self.muse, 'start_session', project='alpha', prompt='review the site')
            command = until(lambda: next((c for f in self.agent_out.glob('*.json') if (c := json.loads(f.read_text())['open']) not in seen), None), 'the launch', 30)
            child = self.comes(command)
            task = starting.result(timeout=40)['task_id']
        require(re.fullmatch(rf'\[megamind\] message from ana \[person\] · company {CO} · project alpha · .* · id {task}\n\nreview the site', self.prompt), f'the prompt: {self.prompt}')
        self.says(child, 'ended', 'Which page?')
        items = until(lambda: told(self.muse, 'read_inbox', wait_s=5)['items'], 'the agent reads the question', 60)
        require(len(items) == 1 and items[0]['ended_by'] == 'turn_ended' and 'not a confirmed result' in items[0]['note'], f'{items}')
        told(self.muse, 'send_message', to=child['id'], body='The home page', reply_to=task)
        got = g.mentions(self.two.wait_item(child['id'], 'The home page'), 'The home page')
        require(len(got) == 1 and '[person]' in got[0]['label'], f'{got}')
        again = self.connect_agent(self.one.browser, 'Muse', 'https://agents.muse.example/oauth/callback', (CO,))
        self.two.ok('reply_request', {'id': task, 'status': 'done', 'result': 'the home page is fine'}, child['id'])
        ready = told(again, 'wait_for', ids=[task], timeout_s=10)['ready']
        require((ready[0]['state'], ready[0]['ended_by'], ready[0]['result']) == ('done', 'reported', 'the home page is fine'), f'{ready}')

    def scenario(self):
        self.make_cert()
        self.build(('megamind',), False)
        self.build_mm()
        self.watch()
        for name, step in STEPS:
            print(f'… {name}', flush=True)
            step(self)
        self.quiet()


STEPS = [
    ('two computers of Ana on the live server', Results.begin),
    ('this mm with the live server: as before', Results.live),
    ('the server is updated on the same data', Results.update_server),
    ('mm 0.6.0 on either side', Results.mm060),
    ('a question, an answer, a report: each told once', Results.question_and_report),
    ('killed, reloaded, closed, back, stopped, never started', Results.gone),
    ('the server away and mm restarted', Results.server_away),
    ("Ana's personal agent, also after it connects again", Results.personal_agent),
]


def main():
    temp = Path(tempfile.mkdtemp(prefix='mm-results-')).resolve()
    passed = False
    with contextlib.ExitStack() as stack:
        # Registered first, so it runs after every process of the test ended.
        stack.callback(lambda: passed and shutil.rmtree(temp, True))
        try:
            Results(temp, stack).scenario()
        except Exception:
            traceback.print_exc()
            print(f'FAIL    workspace {temp}')
            return 1
        passed = True
    print('PASS    a session opened with a task answers its opener on another computer and in a personal agent')
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
