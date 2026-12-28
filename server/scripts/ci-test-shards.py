#!/usr/bin/env python3
"""go test -exec wrapper. Run only the two slow suites in separate processes.

Each shard gets the same compiled binary, race instrumentation and package
working directory. Do not enable t.Parallel: fixtures set process-wide state.
"""
import os
from pathlib import Path
import re
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor


def main(command):
    package = Path.cwd()
    server = Path(__file__).resolve().parents[1]
    if package not in (server / 'internal/megamind', server / 'internal/account'):
        os.execv(command[0], command)
    # Do not override a caller's own selections, profiling or coverage files.
    if any(arg.startswith(('-test.run', '-test.skip', '-test.list', '-test.fuzz', '-test.bench'))
           or 'profile' in arg or 'testlogfile' in arg for arg in command[1:]):
        os.execv(command[0], command)

    names = subprocess.check_output([command[0], '-test.list=.'], text=True).splitlines()
    workers = min(4, os.cpu_count() or 1, len(names))
    if workers < 2 or len(names) != len(set(names)) or not all(re.fullmatch(r'(Test|Example|Benchmark|Fuzz)\w*', n) for n in names):
        os.execv(command[0], command)

    # The first process runs everything except what was explicitly assigned to
    # the others. Subtests stay with their parents. Unknown tests cannot vanish.
    groups = [names[i::workers] for i in range(workers)]

    def run(i):
        selected = groups[i] if i else [n for group in groups[1:] for n in group]
        flag = '-test.run' if i else '-test.skip'
        pattern = '^(' + '|'.join(selected) + ')$'
        start = time.monotonic()
        result = subprocess.run([*command, flag + '=' + pattern])
        print(f'{package.name} shard {i+1}/{workers}: {len(groups[i])} entries, '
              f'{time.monotonic() - start:.1f}s, exit {result.returncode}', flush=True)
        return result.returncode

    with ThreadPoolExecutor(max_workers=workers) as pool:
        results = list(pool.map(run, range(workers)))
    return 1 if any(results) else 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
