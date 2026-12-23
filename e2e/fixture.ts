import { execFileSync } from 'node:child_process';
import { existsSync, mkdirSync, readdirSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { homedir } from 'node:os';
import { cleanEnv, org, type Tenant } from './hub';
import type { Device } from './wire';

export function config(home: string, tenant: Tenant, device: Device, base = device.base) {
  const dir = join(home, '.config', tenant === 'arca' ? 'arca-projects' : 'omni-megamind');
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  writeFileSync(join(dir, 'token'), device.bearer, { mode: 0o600 });
  const path = join(dir, 'config.json');
  writeFileSync(path, JSON.stringify({ endpoint: `${base}/api/${tenant}/mcp`, token_file: join(dir, 'token') }), { mode: 0o600 });
  return path;
}

export function gitFixture(root: string, tenant: Tenant, repo: string, name: string) {
  const remote = join(root, 'remotes', name, org[tenant], `${repo}.git`), cwd = join(root, name);
  mkdirSync(dirname(remote), { recursive: true });
  mkdirSync(cwd, { recursive: true });
  const git = (...args: string[]) => execFileSync('git', args, { cwd, env: cleanEnv(root), stdio: ['ignore', 'pipe', 'pipe'] }).toString().trim();
  git('init', '--bare', '--initial-branch=main', remote);
  git('init', '--initial-branch=main');
  git('config', 'user.email', 'fixture@e2e.test');
  git('config', 'user.name', 'Megamind fixture');
  const canonical = `https://github.com/${org[tenant]}/${repo}.git`;
  git('remote', 'add', 'origin', canonical);
  git('remote', 'set-url', '--push', 'origin', `file://${remote}`);
  git('config', 'protocol.file.allow', 'always');
  writeFileSync(join(cwd, 'README.md'), 'Synthetic Megamind fixture\n');
  git('add', 'README.md');
  git('commit', '-qm', 'Initial fixture');
  git('push', '-q', 'origin', 'main');
  return { cwd, remote, git };
}

// Never delegate to installed deployment clients. Each shim records argv and
// exits without touching a registry, cluster, release service or database.
export function installD2Shims(home: string) {
  const bin = join(home, 'fixture-bin');
  mkdirSync(bin, { recursive: true, mode: 0o700 });
  for (const command of ['kubectl', 'npm', 'gh', 'psql']) {
    writeFileSync(join(bin, command), `#!/bin/sh
set -eu
printf '%s\\n' "$*" >> "$HOME/d2-${command}.log"
printf '%s\\n' 'E2E D2 shim ran'
`, { mode: 0o700 });
  }
  return bin;
}

// Gate only loopback fixture traffic. A test may pause an exact RPC before it
// reaches SQLite, or let it commit then discard its HTTP response.
export class Gateway {
  filter?: (body: any, forward: () => Promise<Response>) => Promise<Response>;
  readonly observed: any[] = [];
  lastHello?: { args: any; error?: string | number };
  private eventsBlocked = false;
  private eventStreams = new Set<AbortController>();
  get dropEvents() { return this.eventsBlocked; }
  set dropEvents(value: boolean) {
    this.eventsBlocked = value;
    if (value) for (const stream of this.eventStreams) stream.abort();
  }
  private server;
  constructor(readonly device: Device) {
    this.server = Bun.serve({ hostname: '127.0.0.1', port: 0, idleTimeout: 0, fetch: async req => {
      const { pathname, search } = new URL(req.url);
      const events = pathname.endsWith('/events');
      if (this.dropEvents && events) return new Response(null, { status: 503 });
      const raw = await req.text();
      const body = raw && req.headers.get('content-type')?.includes('json') ? JSON.parse(raw) : null;
      if (body?.method === 'tools/call') this.observed.push(body.params);
      const headers = new Headers(req.headers);
      headers.delete('host');
      headers.set('x-forwarded-proto', 'https');
      const forward = async () => {
        const stream = events ? new AbortController() : undefined;
        if (stream) {
          this.eventStreams.add(stream);
          req.signal.addEventListener('abort', () => { this.eventStreams.delete(stream); stream.abort(); }, { once: true });
        }
        const signal = stream ? AbortSignal.any([stream.signal, req.signal]) : req.signal;
        const response = await fetch(`${device.base}${pathname}${search}`, { method: req.method, headers, body: raw || undefined, redirect: 'error', signal });
        if (body?.params?.name === 'hello') {
          const rpc = await response.clone().json().catch(() => ({}));
          const value = JSON.parse(rpc.result?.content?.[0]?.text ?? '{}');
          this.lastHello = { args: body.params.arguments, error: rpc.error?.code ?? value.error?.code ?? (response.ok ? undefined : response.status) };
        }
        return response;
      };
      return this.filter && body ? this.filter(body, forward) : forward();
    }});
  }
  get base() { return this.server.url.origin; }
  hello() { return this.lastHello?.error === undefined ? this.lastHello?.args : undefined; }
  close() { this.dropEvents = true; this.server.stop(true); }
}

export function piCLI() {
  if (process.env.MEGAMIND_E2E_PI) return process.env.MEGAMIND_E2E_PI;
  const root = join(homedir(), '.local/share/agent/releases');
  const suffix = 'lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js';
  const preferred = join(root, '1.5.2-b4afdddf44-713568e759-b41b1eec1a', suffix);
  if (existsSync(preferred)) return preferred;
  return readdirSync(root).sort().reverse().map(dir => join(root, dir, suffix)).find(p => existsSync(p));
}
