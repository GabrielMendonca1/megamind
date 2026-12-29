#!/usr/bin/env python3
"""go test -exec wrapper. Run only the two slow suites in separate processes.

Each shard gets the same compiled binary, race instrumentation and package
working directory. Do not enable t.Parallel: fixtures set process-wide state.
"""
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor


def supported(arg):
    # Only CI's flags and plain verbose output. In particular, JSON, coverage,
    # selection, fail-fast, repeated runs and custom flags need one process.
    return (arg in ('-test.paniconexit0', '-test.count=1', '-test.v', '-test.v=true')
            or arg.startswith('-test.timeout='))


def exit_status(code):
    return 128 - code if code < 0 else code  # subprocess reports signals as -N


def main(command):
    package = Path.cwd()
    server = Path(__file__).resolve().parents[1]
    if package not in (server / 'internal/megamind', server / 'internal/account'):
        os.execv(command[0], command)
    if not all(map(supported, command[1:])):
        os.execv(command[0], command)

    workers = min(4, os.cpu_count() or 1)
    if workers < 2:
        os.execv(command[0], command)
    listing = subprocess.run([command[0], '-test.list=.'], stdout=subprocess.PIPE)
    if listing.returncode:
        # A panic or race in package initialization must not be retried away.
        sys.stdout.buffer.write(listing.stdout)
        return exit_status(listing.returncode)
    names = listing.stdout.decode(errors='replace').splitlines()
    workers = min(workers, len(names))
    if (workers < 2 or len(names) != len(set(names)) or
            not all(re.fullmatch(r'(Test|Example|Benchmark|Fuzz)\w*', n) for n in names)):
        os.execv(command[0], command)

    # The first process runs everything except what was explicitly assigned to
    # the others. Subtests stay with their parents. Unknown tests cannot vanish.
    groups = [names[i::workers] for i in range(workers)]

    output_lock = threading.Lock()

    def run(i):
        selected = groups[i] if i else [n for group in groups[1:] for n in group]
        flag = '-test.run' if i else '-test.skip'
        pattern = '^(' + '|'.join(selected) + ')$'
        start = time.monotonic()
        # Keep each shard's mixed stdout/stderr together without holding large
        # race reports in memory. Publish completed shards even if another hangs.
        with tempfile.TemporaryFile() as log:
            result = subprocess.run([*command, flag + '=' + pattern],
                                    stdout=log, stderr=subprocess.STDOUT)
            elapsed = time.monotonic() - start
            with output_lock:
                log.seek(0)
                shutil.copyfileobj(log, sys.stdout.buffer)
                print(f'{package.name} shard {i+1}/{workers}: {len(groups[i])} entries, '
                      f'{elapsed:.1f}s, exit {result.returncode}', flush=True)
        return exit_status(result.returncode)

    with ThreadPoolExecutor(max_workers=workers) as pool:
        results = list(pool.map(run, range(workers)))
    return next((code for code in results if code), 0)


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
