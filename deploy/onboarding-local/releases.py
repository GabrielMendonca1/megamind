"""Mirror verified desktop packages. Keep binary downloads on the stage host."""
import concurrent.futures
import hashlib
import json
import pathlib
import re
import sys
import urllib.request

root = pathlib.Path(sys.argv[1]) / 'app'
base = 'https://megamind.ogtecnologia.com.br/app-releases/app/'
stage = 'https://localhost:18443/app-releases/app/'


def fetch(path, limit):
    with urllib.request.urlopen(base + path, timeout=60) as r:
        if r.status != 200 or r.url != base + path:
            raise RuntimeError(path)
        data = r.read(limit + 1)
        if not 0 < len(data) <= limit:
            raise ValueError(path)
        return data


release = json.loads(fetch('latest.json', 65536))
version = release['version']
if not re.fullmatch(r'v?\d+\.\d+\.\d+(-[a-zA-Z0-9.-]+)?', version):
    raise ValueError('invalid desktop release')
(root / version).mkdir(parents=True, exist_ok=True)


def download(platform):
    target = release['targets'][platform]
    suffix = 'ps1' if platform.startswith('windows') else 'sh'
    name = version + '/herdr-app-' + platform + '.tar.gz'
    if target['url'] != base + name:
        raise ValueError('unexpected origin')
    package = root / name
    if not package.exists() or hashlib.sha256(package.read_bytes()).hexdigest() != target['sha256']:
        data = fetch(name, 200 * 1024 * 1024)
        if hashlib.sha256(data).hexdigest() != target['sha256']:
            raise ValueError('digest mismatch')
        package.write_bytes(data)
    script = 'install.' + suffix
    (root / version / script).write_bytes(fetch(version + '/' + script, 1 << 20))
    print(version, platform, package.stat().st_size, 'bytes SHA256 OK')
    return platform, {**target, 'url': stage + name}


with concurrent.futures.ThreadPoolExecutor(2) as pool:
    targets = dict(pool.map(download, ['windows-x86_64', 'macos-aarch64']))
# The desktop shell installer expects the version key first and compact JSON.
manifest = {'version': version, 'targets': targets}
(root / 'latest.tmp').write_text(json.dumps(manifest, separators=(',', ':')) + '\n')
(root / 'latest.tmp').replace(root / 'latest.json')
