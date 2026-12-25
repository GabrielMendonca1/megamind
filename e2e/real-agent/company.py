"""Run by company.sh, from e2e/directory."""
import contextlib
import faulthandler
import json
import os
import queue
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import traceback
from pathlib import Path

sys.path.insert(0, os.getcwd())
import acceptance as acc  # noqa: E402
import guarantees as g  # noqa: E402
import results  # noqa: E402
from run import require, until  # noqa: E402

HERE = Path(__file__).resolve().parent
NODE = os.environ.get('NODE') or str(Path.home() / '.local/share/agent/node/current/bin/node')


class RealAgent(g.Person):
    """A computer whose mm starts the real Agent."""
    def __init__(self, h, *args):
        super().__init__(h, *args)
        self.env = self.env | {'MEGAMIND_AGENT_COMMAND': str(self.home / 'agent.sh'), 'HOME': str(self.home)}


class Company(results.Results):
    def agents(self, *homes):
        self.model = subprocess.Popen([NODE, str(HERE / 'results.mjs'), 'serve', *map(str, homes)], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.stack.callback(self.model.kill)
        self.lines = queue.Queue()
        threading.Thread(target=lambda: [self.lines.put(json.loads(line)) for line in self.model.stdout], daemon=True).start()
        self.lines.get(timeout=60)

    def heard(self, *words, seconds=90):
        """The first thing the opener's model reads that has these words."""
        end = time.time() + seconds
        got = []
        while time.time() < end:
            try:
                text = self.lines.get(timeout=1)['heard']
            except queue.Empty:
                continue
            got.append(text)
            if all(w in text for w in words):
                return text
        raise AssertionError(f'the opener never read {words}: {got}')

    def scenario(self):
        self.make_cert()
        self.build(('megamind',), False)
        self.build_mm()
        self.server_exe = 'megamind'
        self.boot_server()
        self.owner_link = self.add_company(results.CO, results.ANA, 'Acme')
        self.hubs = {results.CO: self.site}
        self.one = one = acc.Owner(self, 'ana', results.ANA)
        one.bin = self.work / 'mm'
        one.start_mm()
        one.login_mm()
        one.wait_enrolled((results.CO,))
        self.hub(self.client(), results.CO, 'POST', '/projects', token=one.bearer[results.CO], body={'repo_url': 'https://github.com/local-fixture/alpha'})
        self.hub(self.client(), results.CO, 'POST', '/projects', token=one.bearer[results.CO], body={'repo_url': 'https://github.com/local-fixture/home-base'})
        one.folder = self.work / 'ana-home'
        one.folder.mkdir()
        one.local('PUT', f'/v1/companies/{results.CO}/projects/home-base/folder', {'folder': str(one.folder)})
        self.two = self.computer('ana2', 'alpha', RealAgent)
        self.agents(one.home, self.two.home)
        log = open(self.work / 'opener.log', 'w')
        opener = subprocess.Popen([str(one.home / 'agent.sh')], cwd=one.folder, stdin=subprocess.PIPE, stdout=log, stderr=log, text=True,
                                  env={'PATH': os.environ['PATH'], 'HOME': str(one.home), 'MEGAMIND_HOME': str(one.root), 'TMPDIR': str(self.work)})
        self.stack.callback(opener.kill)

        def sessions(p):
            return p.local('GET', '/v1/local/sessions')['items']
        until(lambda: any(s['harness'] == 'pi' for s in sessions(one)), "the opener's session", 60)

        def give(name):
            opener.stdin.write(json.dumps({'type': 'prompt', 'message': f'START alpha SCENARIO {name}'}) + '\n')
            opener.stdin.flush()
        for name, words in (('reports', ('42 files', 'is done')), ('silent', ('COMECO', 'FIM', 'not a confirmed result')),
                            ('error', ('scripted model error', 'ended with an error'))):
            give(name)
            text = self.heard(*words)
            require(text.count('[megamind]') == 1, f'more than one message: {text[:600]}')
            print(f'ok   {name}', flush=True)
        require(not [s for s in sessions(one) if s.get('origin_session_id')], 'a child ran on the first computer')
        require(len([s for s in sessions(self.two) if s['harness'] == 'pi']) == 3, 'the children did not run on the second computer')


def main():
    faulthandler.dump_traceback_later(400, exit=True)
    temp = Path(tempfile.mkdtemp(prefix='mm-real-company-')).resolve()
    with contextlib.ExitStack() as stack:
        stack.callback(lambda: subprocess.run(['pkill', '-f', f'{temp}.*mm agent-host'], check=False))
        try:
            Company(temp, stack).scenario()
        except Exception:
            traceback.print_exc()
            print(f'FAIL    workspace {temp}')
            return 1
        stack.callback(shutil.rmtree, temp, True)
    print('PASS    a real Agent hears from a real Agent on another computer, through the company')
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
