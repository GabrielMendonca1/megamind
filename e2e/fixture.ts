import { strict as assert } from 'node:assert';
import { spawn, execFileSync, type ChildProcess } from 'node:child_process';
import { closeSync, existsSync, mkdirSync, openSync, readdirSync, writeFileSync } from 'node:fs';
import { createInterface } from 'node:readline';
import { dirname, join } from 'node:path';
import { homedir } from 'node:os';
import { cleanEnv, org, stop, type Tenant } from './hub';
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

export type Step = { tool: string; args: Record<string, unknown> };
export class Model {
  readonly calls: { text: string; tools: string[]; role?: string }[] = [];
  readonly used = new Set<string>();
  private plans = new Map<string, Step[]>();
  private positions = new Map<string, number>();
  private active?: string;
  private server = Bun.serve({ hostname: '127.0.0.1', port: 0, fetch: async req => {
    const payload = await req.json();
    const last = payload.messages.at(-1);
    const text = typeof last?.content === 'string' ? last.content : JSON.stringify(last?.content ?? '');
    const tools = (payload.tools ?? []).map((t: any) => t.function.name);
    this.calls.push({ text, tools, role: last?.role });
    if (last?.role === 'user') this.active = [...this.plans.keys()].find(key => text.includes(key));
    let step: Step | undefined;
    if (this.active) {
      this.used.add(this.active);
      const index = this.positions.get(this.active) ?? 0;
      step = this.plans.get(this.active)?.[index];
      if (step) this.positions.set(this.active, index + 1);
    }
    const choice = step ? { tool_calls: [{ index: 0, id: `call_${crypto.randomUUID().replaceAll('-', '')}`, type: 'function', function: { name: step.tool, arguments: JSON.stringify(step.args) } }] } : { content: 'Synthetic fixture turn complete.' };
    const chunk = (delta: object, finish_reason: string | null) => `data: ${JSON.stringify({ id: 'chatcmpl-e2e', object: 'chat.completion.chunk', created: 1, model: 'fixture', choices: [{ index: 0, delta, finish_reason }] })}\n\n`;
    return new Response(chunk({ role: 'assistant', ...choice }, null) + chunk({}, step ? 'tool_calls' : 'stop') + 'data: [DONE]\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
  }});
  get url() { return this.server.url.origin; }
  plan(marker: string, ...steps: Step[]) { this.plans.set(marker, steps); }
  close() { this.server.stop(true); }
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

export class Pi {
  readonly model = new Model();
  readonly events: any[] = [];
  private proc?: ChildProcess;
  private serial = 0;
  async start(home: string, cwd: string, selection: string, extension: string) {
    assert(!this.proc, 'Pi already started');
    const cli = piCLI();
    assert(cli, 'Pi CLI not found; set MEGAMIND_E2E_PI');
    const piDir = join(home, 'pi');
    mkdirSync(piDir, { recursive: true });
    writeFileSync(join(piDir, 'models.json'), JSON.stringify({ providers: { e2e: {
      baseUrl: `${this.model.url}/v1`, api: 'openai-completions', apiKey: 'synthetic', models: [{ id: 'fixture', name: 'Fixture' }],
    } } }));
    const shimPath = installD2Shims(home);
    const log = openSync(join(home, 'pi.log'), 'a', 0o600);
    this.proc = spawn(cli.endsWith('.js') ? 'node' : cli,
      [...(cli.endsWith('.js') ? [cli] : []), '--mode', 'rpc', '--provider', 'e2e', '--model', 'fixture', '--thinking', 'off', '-e', extension], {
        cwd, stdio: ['pipe', 'pipe', log], env: { ...cleanEnv(home), PATH: `${shimPath}:${process.env.PATH}`, PI_CODING_AGENT_DIR: piDir, MEGAMIND_CONFIG: ['arca', 'omni'].includes(selection) ? join(home, '.config', selection === 'arca' ? 'arca-projects' : 'omni-megamind', 'config.json') : selection,
          ARCA_ALLOW_INSECURE_LOCALHOST: '1', PI_OFFLINE: '1', ARCA_MEGAMIND_CACHE: join(home, 'cache') },
      });
    closeSync(log);
    createInterface({ input: this.proc.stdout! }).on('line', line => {
      try { this.events.push(JSON.parse(line)); } catch { /* Startup output is not an RPC event. */ }
    });
    await this.rpc('get_state');
  }
  async rpc(type: string, params = {}) {
    const id = `e2e-${++this.serial}`;
    assert(this.proc?.stdin?.writable, 'Pi stdin closed');
    this.proc.stdin.write(JSON.stringify({ id, type, ...params }) + '\n');
    const { until } = await import('./hub');
    const event = await until(`Pi RPC ${type}`, () => {
      assert.equal(this.proc?.exitCode, null, 'Pi exited; inspect pi.log');
      return this.events.find(event => event.type === 'response' && event.id === id);
    });
    assert(event.success, `Pi RPC ${type}: ${event.error ?? 'failed'}`);
    return event.data;
  }
  async close() { await stop(this.proc); this.proc = undefined; }
  async dispose() { await this.close(); this.model.close(); }
}
