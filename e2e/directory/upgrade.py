"""A person who signed in with mm 0.5.0 and never named a server.

mm 0.5.0 is built from its commit. It carries one address for everything: the
server it signs in to and the site it updates from. Here that address is the
local server's. Ana signs in with no address, 0.5.0 updates itself from the
files the site must keep (docs/mm-releases.md, "mm 0.5.0"), and the new mm, which
knows no server by itself, goes on from the state 0.5.0 left on disk. Its next
update comes from the release page.

Delete this with the bridge. It needs the commit in the clone.
"""
import contextlib
import json
import shutil
import subprocess
import tempfile
from pathlib import Path

import acceptance as acc
import github
import run as base
from run import require, until

COMMIT = '0eada10'  # mm 0.5.0
CO = acc.CO


class Upgrade(acc.Team):
    def build_050(self):
        source = self.work / 'src050'
        source.mkdir()
        archive = self.work / 'mm050.tar'
        self.run('git', '-C', base.ROOT, 'archive', '-o', archive, COMMIT, 'node')
        self.run('tar', '-xf', archive, '-C', source)
        node = source / 'node'
        for name, old, new in (
            ('internal/engine/engine.go', 'https://megamind.ogtecnologia.com.br', self.site),
            ('internal/update/manifest.go', 'https://megamind.ogtecnologia.com.br', self.site),
            ('internal/update/manifest.go', 'case "darwin/arm64", "darwin/amd64":', 'case "linux/arm64", "linux/amd64", "darwin/arm64", "darwin/amd64":'),
        ):
            text = (node / name).read_text()
            require(text.count(old) == 1, f'0.5.0 {name} is not what this test expects')
            (node / name).write_text(text.replace(old, new))
        shutil.copy(self.fork.dir / 'node/release/key.pub.pem', node / 'internal/update/mm-release.pub.pem')
        self.go_build('mm050', node, 'cmd/mm', '-ldflags',
                      '-X megamind/node/internal/engine.ReleaseChannel=production -X megamind/node/internal/engine.Version=0.5.0')

    def scenario(self):
        self.make_cert()
        self.fork = github.Fork(self)
        self.overlay = self.fork.overlay
        self.build(('megamind',), False)
        self.build_mm()
        first, second = self.fork.build_mm('mm', '1.0.0'), self.fork.build_mm('mm-next', '1.1.0')
        self.watch()
        self.boot_team()
        self.build_050()
        ana = self.ana

        print('… 0.5.0 signs in without an address', flush=True)
        ana.bin = ana.home / '.local/bin/mm'
        ana.bin.parent.mkdir(parents=True)
        shutil.copy(self.work / 'mm050', ana.bin)
        ana.env['MEGAMIND_AUTO_UPDATE'] = '0'
        require('MEGAMIND_DIRECTORY_URL' not in ana.env, 'the fixture names a server')
        ana.start_mm()
        ana.login_mm('')
        ana.wait_enrolled((CO,))
        require(github.running(ana) == '0.5.0', 'not 0.5.0')
        before = ana.bearer[CO], ana.companies()[CO]['device_id']

        print('… 0.5.0 updates itself from the site', flush=True)
        files = self.fork.sign('1.0.0', first)
        name = 'mm-darwin-amd64' if b'amd64' in self.run('go', 'env', 'GOARCH') else 'mm-darwin-arm64'
        self.fork.offer('1.0.0', {k: files[k] for k in ('latest', 'SHA256SUMS', 'SHA256SUMS.sig', name)})
        require('Installed mm 1.0.0' in ana.mm('update'), 'mm 0.5.0 did not update')
        self.goes_on('1.0.0', before)
        require(not self.fork.github.asked, 'mm 0.5.0 knows the release page')

        print('… a cold start of the new mm, from what is on disk', flush=True)
        ana.mm('stop')
        self.children['mm-ana'].wait(timeout=20)
        ana.start_mm()
        self.goes_on('1.0.0', before)

        print('… the next update comes from the release page', flush=True)
        self.fork.publish('1.1.0', self.fork.sign('1.1.0', second))
        require('Installed mm 1.1.0' in ana.mm('update'), 'the new mm did not update')
        self.goes_on('1.1.0', before)
        self.quiet()

    def goes_on(self, version, before):
        ana = self.ana
        until(lambda: github.running(ana) == version, f'mm {version} runs', 30)
        status = json.loads(ana.mm('status', '--json'))['status']
        require(status['signed_in'] and status['account']['id'] == ana.account and status['site'] == self.site, f'signed out: {status}')
        ana.mm('sync')  # needs a fresh access token, so the refresh token works
        ana.wait_enrolled((CO,))
        require((ana.bearer[CO], ana.companies()[CO]['device_id']) == before, 'the computer had to register again')
        folder = self.work / f'on-{version}'
        folder.mkdir(exist_ok=True)
        session = ana.open(folder, version)[0]
        ana.ok('list_projects', {}, session)  # answered by the company


def main():
    temp = Path(tempfile.mkdtemp(prefix='mm-upgrade-')).resolve()
    with contextlib.ExitStack() as stack:
        stack.callback(shutil.rmtree, temp, True)
        stack.callback(lambda: subprocess.run(['pkill', '-f', f'{temp}.*mm agent-host'], check=False))
        Upgrade(temp, stack).scenario()
    print('PASS    mm 0.5.0, never told a server, stays signed in through two updates')


if __name__ == '__main__':
    main()
