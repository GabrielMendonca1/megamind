"""The day each company's hub becomes a server of its own, for a person on mm 0.5.0.

Before: one site, whose two companies are reached at addresses of their own.
mm 0.5.0, built from its commit, signed in to the site and never heard of
another server. The site is the last server that spoke to it (OLD_SERVER, also
from its commit).

The move: the site stops signing people in. It answers 503, except for the
files of /mm, where 0.5.0 looks for updates (docs/mm-releases.md). Each company
gets today's server at the address it had, with a copy of the accounts and
sign-ins, and its own company only.

0.5.0 must go on, also after a restart, and update itself from what is left of
the site. The new mm must go on from the state it finds: signed in to both
servers without a browser, on the same computers, with the same folders, also
when one of the two is away at that moment.

Delete this with the bridge. It needs both commits in the clone.
"""
import contextlib
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import shutil
import sqlite3
import ssl
import subprocess
import tempfile
import threading
import time
from pathlib import Path

import acceptance as acc
import github
import run as base
from run import require, until

MM_050 = '0eada10'
OLD_SERVER = '8d50f11'
SLUGS = CO, SECOND = acc.CO, acc.SECOND


class Site(BaseHTTPRequestHandler):
    """What is left of the site."""
    def log_message(self, *args):
        pass

    def answer(self):
        self.rfile.read(int(self.headers.get('Content-Length', '0')))
        self.server.asked.append(self.path)
        body = self.server.files.get(self.path.removeprefix('/mm/')) if self.path.startswith('/mm/') else None
        self.send_response(200 if body else 503)
        self.send_header('Content-Length', str(len(body or b'')))
        self.end_headers()
        self.wfile.write(body or b'')
    do_GET = do_POST = do_PUT = do_DELETE = answer


class Upgrade(acc.Team):
    def source(self, name, commit, *paths):
        folder, archive = self.work / name, self.work / f'{name}.tar'
        folder.mkdir()
        self.run('git', '-C', base.ROOT, 'archive', '-o', archive, commit, *paths)
        self.run('tar', '-xf', archive, '-C', folder)
        return folder

    def build_050(self):
        node = self.source('src050', MM_050, 'node') / 'node'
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

    def before(self):
        """The site, two companies at addresses of their own, and Ana's 0.5.0 in both."""
        self.go_build('megamind-old', self.source('src-server', OLD_SERVER, 'server') / 'server', 'cmd/megamind')
        self.server_exe = 'megamind-old'
        self.boot_smtp()
        self.site, addr = self.proxy('site')
        self.hubs = {slug: self.proxy(slug, addr)[0] for slug in SLUGS}
        self.data = self.work / 'data'
        self.server_env = {'MEGAMIND_URL': self.site, 'MEGAMIND_LISTEN': addr, 'MEGAMIND_DATA': str(self.data),
                           'SMTP_FROM': 'login@example.test', 'SMTP_HOST': '127.0.0.1', 'SMTP_PORT': str(self.smtp.server_address[1]),
                           } | {f'{slug.upper()}_PUBLIC_URL': origin for slug, origin in self.hubs.items()}
        self.start_server()
        self.owner_link = self.add_company(CO, acc.ANA, 'Acme')
        self.add_company(SECOND, acc.ANA, 'Beta')
        self.build_050()
        ana = self.ana = acc.Owner(self, 'ana', acc.ANA)
        bob = self.client()
        token, _ = self.login(bob, acc.BOB)
        for slug in SLUGS:
            self.invite(ana.browser, ana.token, bob, token, slug, acc.BOB)

        ana.bin = ana.home / '.local/bin/mm'
        ana.bin.parent.mkdir(parents=True)
        shutil.copy(self.work / 'mm050', ana.bin)
        ana.env['MEGAMIND_AUTO_UPDATE'] = '0'
        require('MEGAMIND_DIRECTORY_URL' not in ana.env, 'the fixture names a server')
        ana.start_mm()
        ana.login_mm('')
        ana.wait_enrolled(SLUGS)
        self.folders = {}
        for slug in SLUGS:
            project = self.hub(self.client(), slug, 'POST', '/projects', token=ana.bearer[slug],
                               body={'repo_url': f'https://github.com/local-fixture/{slug}-app'})[2]['id']
            folder = self.work / f'ana-{slug}'
            folder.mkdir()
            ana.local('PUT', f'/v1/companies/{slug}/projects/{project}/folder', {'folder': str(folder)})
            self.folders[slug] = folder, project
        self.private = self.work / 'ana-private'
        self.private.mkdir()
        personal = ana.open(self.private, 'private')[0]
        until(lambda: personal in json.dumps(self.site_api(ana.browser, ana.token, 'GET', '/me/personal')), 'the personal area at the site', 40)
        self.known = self.computers()
        require(github.running(ana) == '0.5.0', 'not 0.5.0')
        self.works('0.5.0 before the move')

    def move(self):
        """Stop, copy, start. The personal area goes to neither."""
        self.stop_server()
        self.servers = {}
        for slug in SLUGS:
            h = self.servers[slug] = acc.Team(self.work / f'server-{slug}', self.stack)
            h.work.mkdir()
            for name in ('megamind', 'proxy'):
                (h.work / name).symlink_to(self.work / name)
            h.cert, h.key, h.ssl, h.smtp = self.cert, self.key, self.ssl, self.smtp
            h.site, h.data = self.hubs[slug], h.work / 'data'
            shutil.copytree(self.data, h.data)
            other = next(s for s in SLUGS if s != slug)
            shutil.rmtree(h.data / 'companies' / other)
            with contextlib.closing(sqlite3.connect(h.data / 'server.db')) as db, db:
                db.execute("UPDATE companies SET state='closed' WHERE slug=?", (other,))
                db.execute('DELETE FROM personal_sessions')  # not for a company's server
                db.execute('DELETE FROM personal_devices')
            self.end(f'{slug}-tls')
            origin, addr = h.proxy(slug, listen=h.site.removeprefix('https://'))
            require(origin == h.site, f'{slug} lost its address')
            h.server_env = {k: v for k, v in self.server_env.items() if not k.endswith('_PUBLIC_URL')} | {
                'MEGAMIND_URL': h.site, 'MEGAMIND_LISTEN': addr, 'MEGAMIND_DATA': str(h.data)}
            h.start_server()
            with contextlib.closing(sqlite3.connect(h.data / 'companies' / slug / 'data.db')) as db:
                ran = {name[:4] for name, in db.execute('SELECT file FROM _migrations')}
                require({'0002', '0003', '0004'} <= ran, f'{slug} is not a company from before the baseline: {ran}')
                require(db.execute("SELECT 1 FROM sqlite_master WHERE name = 'teams'").fetchone(), f'{slug} has no teams table')
        self.end('site-tls')
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(self.cert, self.key)
        self.left = self.stack.enter_context(ThreadingHTTPServer(('127.0.0.1', int(self.site.rsplit(':', 1)[1])), Site))
        self.left.socket = ctx.wrap_socket(self.left.socket, server_side=True)
        self.left.asked, self.left.files = [], {}
        threading.Thread(target=self.left.serve_forever, daemon=True).start()
        self.stack.callback(self.left.shutdown)

    def end(self, name):
        self.children[name].terminate()
        self.children[name].wait(timeout=10)

    def restart_mm(self):
        self.ana.mm('stop')
        self.children['mm-ana'].wait(timeout=20)
        self.ana.start_mm()

    def status(self):
        return json.loads(self.ana.mm('status', '--json'))['status']

    def computers(self):
        folder = self.ana.root / 'accounts' / self.ana.account / 'companies'
        return {slug: (row['device_id'], (folder / f'{slug}.token').read_text(), (folder / f'{slug}.json').read_text(), row['projects'])
                for slug, row in self.ana.companies().items()}

    def works(self, when, slugs=SLUGS):
        """Same computers, live, and a message arrives in each company."""
        ana = self.ana
        until(lambda: all(self.status()['streams'].get(s) == 'sse' for s in slugs), f'{when}: streams', 90)
        require(self.status()['signed_in'] and self.status()['account']['id'] == ana.account, f'{when}: signed out')
        require(self.computers() == self.known, f'{when}: other computers, files or folders\n{self.computers()}\n{self.known}')
        for slug in slugs:
            text = f'{when}, in {slug}'
            ana.local('POST', f'/v1/companies/{slug}/messages', {'to': '@bob', 'body': text})
            require(text in json.dumps(ana.local('GET', f'/v1/companies/{slug}/conversations')), f'{when}: no message in {slug}')
            folder, project = self.folders[slug]
            opened = ana.open(folder, when)[1]
            require((opened['company'], opened['project_id'], opened['hub']['state']) == (slug, project, 'mirrored'), f'{when}: {opened}')

    def goes_on(self, version):
        until(lambda: github.running(self.ana) == version, f'mm {version} runs', 30)
        until(lambda: (self.ana.local('POST', '/v1/sync'), all(s['signed_in'] and not s.get('error') for s in self.status()['servers']))[1], 'both servers', 30)
        status = self.status()
        require([s['site'] for s in status['servers']] == [self.hubs[s] for s in SLUGS], f'{status}')
        self.works(version)
        # What she does outside the companies went to the site. No company's server gets it.
        require('home' not in status and 'stay on this computer' in self.ana.mm('home'), f'mm chose a home: {status}')
        self.ana.open(self.private, f'private {version}')
        time.sleep(5)
        for slug, h in self.servers.items():
            if slug not in self.tokens:
                self.tokens[slug] = h.login(h.client(), acc.ANA)[0]
            require(h.site_api(h.client(), self.tokens[slug], 'GET', '/me/personal') == {'devices': [], 'sessions': []}, f'{slug} has personal sessions')

    def scenario(self):
        self.make_cert()
        self.fork = github.Fork(self)
        self.overlay = self.fork.overlay
        self.build(('megamind',), False)
        self.build_mm()
        first, second = self.fork.build_mm('mm', '1.0.0'), self.fork.build_mm('mm-next', '1.1.0')
        self.tokens = {}
        self.watch()
        ana = self.ana = None

        print('… 0.5.0 signs in to the site, in two companies with addresses of their own', flush=True)
        self.before()
        ana = self.ana

        print('… the move: 0.5.0 goes on, also after a restart', flush=True)
        self.move()
        self.works('0.5.0 after the move')
        ana.local('POST', '/v1/sync', expected=502)
        self.restart_mm()
        require(github.running(ana) == '0.5.0', 'not 0.5.0')
        self.works('0.5.0 started after the move')
        require(any(p.startswith('/.well-known') for p in self.left.asked), '0.5.0 never tried the site')

        print('… 0.5.0 updates itself from what is left of the site, while one company is away', flush=True)
        self.servers[SECOND].stop_server()
        files = self.fork.sign('1.0.0', first)
        name = 'mm-darwin-amd64' if b'amd64' in self.run('go', 'env', 'GOARCH') else 'mm-darwin-arm64'
        self.left.files = {'latest': files['latest']} | {f'1.0.0/{k}': files[k] for k in ('SHA256SUMS', 'SHA256SUMS.sig', name)}
        require('Installed mm 1.0.0' in ana.mm('update'), 'mm 0.5.0 did not update')
        until(lambda: github.running(ana) == '1.0.0', 'mm 1.0.0 runs', 30)
        self.left.asked.clear()
        until(lambda: (lambda s: s and not s[0].get('error') and s[1].get('error'))(self.status()['servers']), 'one server converted, one waiting', 30)
        self.works('1.0.0 with one server away', (CO,))
        require('home' not in self.status(), 'a home was guessed')
        self.restart_mm()  # in the middle of the conversion
        self.servers[SECOND].start_server()

        print('… it returns: signed in to both, no browser, same computers', flush=True)
        self.goes_on('1.0.0')
        print('… a cold start of the new mm', flush=True)
        self.restart_mm()
        self.goes_on('1.0.0')

        print('… the next update comes from the release page', flush=True)
        self.fork.publish('1.1.0', self.fork.sign('1.1.0', second))
        require('Installed mm 1.1.0' in ana.mm('update'), 'the new mm did not update')
        self.goes_on('1.1.0')
        require(not self.left.asked, f'the new mm still asks the site: {self.left.asked}')
        self.quiet()


def main():
    temp = Path(tempfile.mkdtemp(prefix='mm-upgrade-')).resolve()
    with contextlib.ExitStack() as stack:
        stack.callback(shutil.rmtree, temp, True)
        stack.callback(lambda: subprocess.run(['pkill', '-f', f'{temp}.*mm agent-host'], check=False))
        Upgrade(temp, stack).scenario()
    print('PASS    mm 0.5.0 goes on after its site became two servers, and the new mm is signed in to both without a browser')


if __name__ == '__main__':
    main()
