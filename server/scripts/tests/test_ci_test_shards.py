"""Offline tests: python3 -B -m unittest discover -s server/scripts/tests"""
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest


WRAPPER = Path(__file__).resolve().parents[1] / 'ci-test-shards.py'

GO_TEST = r'''package account
import ("fmt"; "os"; "testing")

func TestA(t *testing.T) {
    t.Run("child", func(t *testing.T) {
        t.Run("nested", func(t *testing.T) {})
    })
}
func TestAB(t *testing.T) {
    if os.Getenv("FAIL_FIXTURE") == "yes" { t.Fatal("deliberate failure") }
}
func TestC(t *testing.T) {}
func TestD(t *testing.T) {}
func TestE(t *testing.T) {}
func FuzzSeed(f *testing.F) {
    f.Add(1)
    f.Fuzz(func(t *testing.T, n int) {})
}
func Example() {
    fmt.Println("example")
    // Output: example
}
func BenchmarkNotSelected(b *testing.B) { b.Fatal("unexpected benchmark") }
'''

STUB = r'''#!/usr/bin/env python3
import os, signal, sys, time
args = sys.argv[1:]
if args == ['-test.list=.']:
    print(os.environ['LISTING'])
    sys.exit(int(os.environ.get('LIST_STATUS', 0)))
if not args or not args[-1].startswith(('-test.skip=^', '-test.run=^')):
    print('original', *args)
    sys.exit(0)
name = args[-1]
print('begin', name, flush=True)
time.sleep(.05)
print('end', name, file=sys.stderr)
if name == '-test.run=^(TestTerminated)$':
    os.kill(os.getpid(), signal.SIGTERM)
sys.exit(7 if name.startswith('-test.run') else 0)
'''


class Shards(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.package = root / 'internal/account'
        self.package.mkdir(parents=True)
        (root / 'scripts').mkdir()
        self.wrapper = shutil.copy(WRAPPER, root / 'scripts')
        self.env = dict(os.environ, GOPROXY='off', GOWORK='off',
                        GOFLAGS='', GOTOOLCHAIN='local', FAIL_FIXTURE='')

    def invoke(self, *args, **env):
        return subprocess.run(args, cwd=self.package, env={**self.env, **env},
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                              text=True, timeout=60)

    def test_go_exec(self):
        (self.package / 'go.mod').write_text('module fixture\n\ngo 1.20\n')
        (self.package / 'fixture_test.go').write_text(GO_TEST)
        go = ['go', 'test', '-count=1', '-tags=testing', '-timeout', '40m', '-p', '2', '-v']
        serial = self.invoke(*go, '.')
        self.assertEqual(serial.returncode, 0, serial.stdout)
        expected = ['TestA', 'TestA/child', 'TestA/child/nested', 'TestAB', 'TestC',
                    'TestD', 'TestE', 'FuzzSeed', 'FuzzSeed/seed#0', 'Example']

        def runs(output):
            return re.findall(r'^=== RUN\s+(\S+)', output, re.M)

        self.assertCountEqual(runs(serial.stdout), expected)
        for fail in ('', 'yes'):
            with self.subTest(fail=fail):
                result = self.invoke(*go, '-exec', self.wrapper, '.', FAIL_FIXTURE=fail)
                self.assertEqual(result.returncode, int(bool(fail)), result.stdout)
                self.assertCountEqual(runs(result.stdout), expected)
                if (os.cpu_count() or 1) > 1:
                    self.assertIn('account shard 1/', result.stdout)
                if fail:
                    self.assertIn('deliberate failure', result.stdout)

    def stub(self, *args, listing='TestA\nTestB', status=0):
        binary = self.package / 'stub'
        binary.write_text(STUB)
        binary.chmod(0o700)
        # Exercise sharding even on a single-core development machine.
        launch = ('import os,runpy,sys; os.cpu_count=lambda: 4; '
                  'sys.argv.pop(0); runpy.run_path(sys.argv[0], run_name="__main__")')
        return self.invoke(sys.executable, '-c', launch, self.wrapper, binary, *args,
                           LISTING=listing, LIST_STATUS=str(status))

    def test_output_and_status(self):
        result = self.stub(listing='TestA\nTestB\nTestC\nTestD')
        self.assertEqual(result.returncode, 7, result.stdout)
        self.assertEqual(len(re.findall(r'^begin (.*)\nend \1\n', result.stdout, re.M)), 4)
        self.assertEqual(result.stdout.count('exit 7'), 3)
        self.assertEqual(result.stdout.count('exit 0'), 1)

    def test_terminated_shard(self):
        result = self.stub(listing='TestA\nTestTerminated')
        self.assertEqual(result.returncode, 143, result.stdout)
        self.assertIn('exit -15', result.stdout)
        self.assertIn('exit 0', result.stdout)

    def test_discovery_failure(self):
        result = self.stub(listing='init failed', status=2)
        self.assertEqual(result.returncode, 2)
        self.assertEqual(result.stdout, 'init failed\n')

    def test_fallback(self):
        for arg in ('-test.run=TestA', '--test.skip=TestB', '-test.list=TestA',
                    '-test.bench=.', '-test.fuzz=Fuzz', '-test.v=test2json',
                    '-test.gocoverdir=dir', '-test.coverprofile=file', '-test.testlogfile=x',
                    '-test.trace=x', '-test.failfast', '-test.shuffle=on', '-test.count=2',
                    '-test.cpu=1,2', 'custom'):
            with self.subTest(arg=arg):
                result = self.stub(arg, status=2)  # must not even probe the list
                self.assertEqual(result.returncode, 0, result.stdout)
                self.assertEqual(result.stdout, f'original {arg}\n')
        for listing in ('', 'TestA', 'TestA\nTestA', 'TestA\nnot a test'):
            self.assertEqual(self.stub(listing=listing).stdout, 'original\n')
        self.package = self.package.parent / 'other'
        self.package.mkdir()
        self.assertEqual(self.stub(status=2).stdout, 'original\n')


if __name__ == '__main__':
    unittest.main()
