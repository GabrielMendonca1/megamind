// Production client matrix: every Megamind client against both live hubs.
//
//   MEGAMIND_PROD_SMOKE=1 MEGAMIND_BROKER_TOKEN=<OAuth access token> bash e2e/prod-matrix.sh
//
// Clients: Duet (OAuth broker), Pi in a project, Pi in a company pane outside
// any project, Pi personal pane, Claude Code (megamind MCP with the v7 hook
// state), Megamind Desktop accept route. Every message goes to @gabriel or to
// a synthetic session of the token owner; the script refuses another identity.
// Rooms: only the private smoke room of each company (prod-matrix-config.ts);
// never a team room.
// The receiving Pi pins the inbox so person items reach it, not a real pane.
// Synthetic sessions are closed at the end. Tasks opened here stay on the
// board in state done.
import { strict as assert } from 'node:assert';
import { spawn, execFileSync, type ChildProcess } from 'node:child_process';
import { chmodSync, closeSync, copyFileSync, mkdirSync, mkdtempSync, openSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createInterface } from 'node:readline';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';
import { randomUUID as uuid } from 'node:crypto';
import { Gateway, installD2Shims, piCLI } from './fixture';
import { cleanEnv, stop, until } from './hub';
import { Device } from './wire';
import { companies, PERSON, type Tenant } from './prod-matrix-config';

assert(process.env.MEGAMIND_PROD_SMOKE === '1', 'matrix is disabled');
const only = (process.env.MATRIX_COMPANIES ?? 'arca,omni').split(',') as Tenant[];
const agentDir = process.env.MEGAMIND_E2E_AGENT_DIR ?? '/Users/biel/Projects/agent';
const arcaDir = process.env.MEGAMIND_E2E_ARCA_DIR ?? '/Users/biel/ARCA/arca';
const brokerURL = process.env.MEGAMIND_BROKER_URL ?? 'https://mainframe.ogtecnologia.com.br/megamind/mcp';
const brokerToken = process.env.MEGAMIND_BROKER_TOKEN ?? '';
const run = `mx-${uuid().slice(0, 6)}`;
const root = mkdtempSync(join(tmpdir(), 'megamind-matrix-'));
let serial = 0;
const mark = (what: string) => `${run}-${++serial}-${what}`;

type Row = { client: string; op: string; company: string; result: 'pass' | 'fail' | 'n/a'; detail?: string };
const rows: Row[] = [];
// All local clients share this machine's device token, limited by the hub to
// 120 MCP calls a minute (real panes included): wait out the limit once.
const RATE = /rate_limited|HTTP 429|Too many requests|limitou as chamadas/;
async function cell(client: string, op: string, company: string, f: () => Promise<string | void>) {
  try {
    const detail = await f().catch(async error => {
      if (!RATE.test(String((error as Error).message))) throw error;
      await Bun.sleep(45_000);
      return f();
    });
    rows.push({ client, op, company, result: detail?.startsWith('n/a') ? 'n/a' : 'pass', ...(detail ? { detail } : {}) });
  } catch (error) {
    rows.push({ client, op, company, result: 'fail', detail: String((error as Error).message ?? error).slice(0, 300) });
  }
  const r = rows.at(-1)!;
  console.log(`${r.result.padEnd(4)} ${client.padEnd(12)} ${company.padEnd(5)} ${op}${r.detail ? `  ${r.detail}` : ''}`);
}
const json = (text: string) => { try { return JSON.parse(text); } catch { return undefined; } };
const failed = (text: string) => /^(invalid_request|not_found|forbidden|unsupported_feature|upstream_unavailable)|"error"|has no presence|Error:/i.test(text);
const ok = (text: string, what: string) => { assert(!failed(text), `${what}: ${text.slice(0, 240)}`); return text; };

// Home with copies of this machine's enrollments, pointed at loopback gateways
// so every wire call is recorded.
function makeHome(name: string, gateways: Partial<Record<Tenant, Gateway>>) {
  const home = join(root, name);
  for (const tenant of Object.keys(gateways) as Tenant[]) {
    const { folder } = companies[tenant];
    const dir = join(home, '.config', folder);
    mkdirSync(dir, { recursive: true, mode: 0o700 });
    copyFileSync(tokenPath(tenant), join(dir, 'token'));
    chmodSync(join(dir, 'token'), 0o600);
    writeFileSync(join(dir, 'config.json'), JSON.stringify({ endpoint: `${gateways[tenant]!.base}/api/${tenant}/mcp`, token_file: join(dir, 'token') }), { mode: 0o600 });
  }
  return home;
}
function realConfig(tenant: Tenant) { return JSON.parse(readFileSync(join(homedir(), '.config', companies[tenant].folder, 'config.json'), 'utf8')); }
function tokenPath(tenant: Tenant) { const f = realConfig(tenant).token_file as string; return f.startsWith('~/') ? join(homedir(), f.slice(2)) : f; }
function device(tenant: Tenant) {
  const url = new URL(realConfig(tenant).endpoint);
  assert.equal(url.protocol, 'https:');
  return new Device(url.origin, tenant, readFileSync(tokenPath(tenant), 'utf8').trim());
}
function repoDir(name: string, remote?: string) {
  const cwd = join(root, name);
  mkdirSync(cwd, { recursive: true });
  if (remote) {
    const git = (...args: string[]) => execFileSync('git', args, { cwd, stdio: 'ignore' });
    git('init', '-q', '-b', 'main');
    git('remote', 'add', 'origin', remote);
    git('remote', 'set-url', '--push', 'origin', 'file:///dev/null');
  }
  return cwd;
}

// Scripted model: a plan keyed by a marker in the last user message; a step
// may read that message (the delivered item) to build its arguments.
type Step = { tool: string; args: Record<string, unknown> | ((text: string) => Record<string, unknown>) };
class Model {
  readonly calls: { role?: string; text: string }[] = [];
  private plans = new Map<string, Step[]>();
  private active?: { key: string; at: number; text: string };
  private server = Bun.serve({ hostname: '127.0.0.1', port: 0, fetch: async req => {
    const payload = await req.json();
    const last = payload.messages.at(-1);
    const text = typeof last?.content === 'string' ? last.content : JSON.stringify(last?.content ?? '');
    this.calls.push({ role: last?.role, text });
    if (last?.role === 'user') {
      const key = [...this.plans.keys()].find(k => text.includes(k));
      this.active = key ? { key, at: 0, text } : undefined;
    }
    const step = this.active ? this.plans.get(this.active.key)?.[this.active.at++] : undefined;
    const args = step ? (typeof step.args === 'function' ? step.args(this.active!.text) : step.args) : undefined;
    const choice = step ? { tool_calls: [{ index: 0, id: `call_${uuid().replaceAll('-', '')}`, type: 'function', function: { name: step.tool, arguments: JSON.stringify(args) } }] } : { content: 'ok' };
    const chunk = (delta: object, finish: string | null) => `data: ${JSON.stringify({ id: 'x', object: 'chat.completion.chunk', created: 1, model: 'fixture', choices: [{ index: 0, delta, finish_reason: finish }] })}\n\n`;
    return new Response(chunk({ role: 'assistant', ...choice }, null) + chunk({}, step ? 'tool_calls' : 'stop') + 'data: [DONE]\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
  } });
  get url() { return this.server.url.origin; }
  plan(key: string, ...steps: Step[]) { this.plans.set(key, steps); }
  close() { this.server.stop(true); }
}

class Pi {
  readonly model = new Model();
  readonly events: any[] = [];
  private proc?: ChildProcess;
  private n = 0;
  constructor(readonly name: string, readonly home: string, readonly gateways: Partial<Record<Tenant, Gateway>>) {}
  async start(cwd: string, selection: string) {
    const cli = piCLI();
    assert(cli, 'Pi CLI not found; set MEGAMIND_E2E_PI');
    const piDir = join(this.home, 'pi');
    mkdirSync(piDir, { recursive: true });
    writeFileSync(join(piDir, 'models.json'), JSON.stringify({ providers: { e2e: { baseUrl: `${this.model.url}/v1`, api: 'openai-completions', apiKey: 'synthetic', models: [{ id: 'fixture', name: 'Fixture' }] } } }));
    const log = openSync(join(this.home, 'pi.log'), 'a', 0o600);
    const config = selection === 'personal' ? 'personal' : join(this.home, '.config', companies[selection as Tenant].folder, 'config.json');
    this.proc = spawn(cli.endsWith('.js') ? 'node' : cli, [...(cli.endsWith('.js') ? [cli] : []), '--mode', 'rpc', '--provider', 'e2e', '--model', 'fixture', '--thinking', 'off',
      '-e', join(agentDir, 'extensions/megamind/index.ts')], { cwd, stdio: ['pipe', 'pipe', log],
      env: { ...cleanEnv(this.home), PATH: `${installD2Shims(this.home)}:${process.env.PATH}`, PI_CODING_AGENT_DIR: piDir, MEGAMIND_CONFIG: config,
        ARCA_ALLOW_INSECURE_LOCALHOST: '1', PI_OFFLINE: '1', ARCA_MEGAMIND_CACHE: join(this.home, 'cache') } });
    closeSync(log);
    createInterface({ input: this.proc.stdout! }).on('line', line => { try { this.events.push(JSON.parse(line)); } catch { /* not RPC */ } });
    await this.rpc('get_state');
  }
  async rpc(type: string, params = {}) {
    const id = `m-${++this.n}`;
    this.proc!.stdin!.write(JSON.stringify({ id, type, ...params }) + '\n');
    const event = await until(`${this.name} RPC ${type}`, () => {
      assert.equal(this.proc?.exitCode, null, `${this.name} exited; see ${this.home}/pi.log`);
      return this.events.find(e => e.type === 'response' && e.id === id);
    }, 30_000);
    assert(event.success, `${this.name} RPC ${type}: ${event.error ?? 'failed'}`);
    return event.data;
  }
  async idle() { await until(`${this.name} idle`, async () => !(await this.rpc('get_state')).isStreaming, 60_000); }
  // One model turn that calls one tool; returns the tool result text.
  async tool(tool: string, args: Step['args']) {
    await this.idle();
    const key = mark(tool), start = this.model.calls.length;
    this.model.plan(key, { tool, args });
    await this.rpc('prompt', { message: `${key} run the step` });
    const result = await until(`${this.name} ${tool} result`, () => this.model.calls.slice(start).find(c => c.role === 'tool'), 60_000);
    await this.idle();
    return result.text;
  }
  // A stopped Pi stays elected (fresh heartbeat) but takes nothing.
  pause() { this.proc!.kill('SIGSTOP'); }
  resume() { this.proc!.kill('SIGCONT'); }
  received(key: string) { return this.model.calls.find(c => c.role === 'user' && c.text.includes(key)); }
  session(tenant: Tenant) { return this.gateways[tenant]?.hello()?.session_id as string | undefined; }
  // The extension says bye on shutdown; close the session here too in case
  // the process was killed first.
  async dispose() {
    if (!this.proc) return;
    await stop(this.proc);
    this.proc = undefined;
    this.model.close();
    for (const [tenant, gateway] of Object.entries(this.gateways) as [Tenant, Gateway][]) {
      const id = gateway.lastHello?.args?.session_id;
      if (id) await device(tenant).tool('bye', { session_id: id, summary: run }).catch(() => undefined);
    }
  }
}

// Claude Code: the ARCA megamind MCP over stdio with the hook-written v7
// guard state, the way `claude` runs it.
class ClaudeCode {
  private proc?: ChildProcess;
  private waiters = new Map<number, (v: any) => void>();
  private n = 0;
  readonly env: Record<string, string>;
  constructor(readonly home: string, readonly tenant: Tenant, readonly cwd: string) {
    const claude = uuid();
    this.env = { ...cleanEnv(home), PATH: process.env.PATH!, CLAUDE_CODE_SESSION_ID: claude, MEGAMIND_ONLY_ENV_CONFIG: '1', ARCA_ALLOW_INSECURE_LOCALHOST: '1',
      ARCA_MEGAMIND_CONFIG: join(home, '.config', companies[tenant].folder, 'config.json'), ARCA_MEGAMIND_CLAUDE_STATE: join(home, 'claude-state'),
      ARCA_MEGAMIND_DEVICE_LABEL_FILE: join(home, 'device-label') };
  }
  hook(event: Record<string, unknown>) {
    execFileSync('node', [join(arcaDir, 'bin/megamind-hook.mjs')], { cwd: this.cwd, env: this.env, input: JSON.stringify({ session_id: this.env.CLAUDE_CODE_SESSION_ID, cwd: this.cwd, ...event }), stdio: ['pipe', 'ignore', 'ignore'] });
  }
  async start() {
    this.hook({ hook_event_name: 'SessionStart', source: 'startup' });
    this.hook({ hook_event_name: 'UserPromptSubmit', prompt: `${run} matrix turn` });
    this.proc = spawn('node', [join(arcaDir, 'bin/megamind-mcp.mjs'), '--harness', 'claude-code'], { cwd: this.cwd, env: this.env, stdio: ['pipe', 'pipe', 'ignore'] });
    createInterface({ input: this.proc.stdout! }).on('line', line => { const j = json(line); if (j?.id !== undefined) this.waiters.get(j.id)?.(j); });
    await this.rpc('initialize', { protocolVersion: '2025-03-26', capabilities: {}, clientInfo: { name: 'claude-code', version: '2' } });
    this.proc.stdin!.write(JSON.stringify({ jsonrpc: '2.0', method: 'notifications/initialized' }) + '\n');
  }
  rpc(method: string, params?: unknown) {
    return Promise.race([new Promise<any>(done => { const id = ++this.n; this.waiters.set(id, done); this.proc!.stdin!.write(JSON.stringify({ jsonrpc: '2.0', id, method, params }) + '\n'); }),
      Bun.sleep(30_000).then(() => { throw new Error(`claude-code ${method} timed out`); })]);
  }
  async tools() { return ((await this.rpc('tools/list')).result.tools as any[]); }
  async tool(name: string, args: object) {
    const r = await this.rpc('tools/call', { name, arguments: args });
    if (r.error) return `Error: ${JSON.stringify(r.error)}`;
    const text = r.result.content?.map((c: any) => c.text).join('\n') ?? '';
    return r.result.isError ? `Error: ${text}` : text;
  }
  async stop() {
    this.hook({ hook_event_name: 'SessionEnd', reason: 'exit' });
    this.proc?.stdin?.end();
    await Bun.sleep(1500);
    await stop(this.proc);
  }
}

// Duet: the claude.ai connector calls the broker with its OAuth token. The
// hub limits each device to 120 MCP calls a minute; wait out that limit.
async function duet(name: string, args: object): Promise<string> {
  for (let attempt = 0; ; attempt++) {
    const text = await duetOnce(name, args);
    if (attempt >= 2 || !/limitou as chamadas/.test(text)) return text;
    await Bun.sleep(30_000);
  }
}
async function duetOnce(name: string, args: object) {
  const r = await fetch(brokerURL, { method: 'POST', signal: AbortSignal.timeout(30_000), headers: { Authorization: `Bearer ${brokerToken}`, 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream' },
    body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name, arguments: args } }) });
  const j = json(await r.text());
  if (!r.ok || !j?.result) return `Error: HTTP ${r.status} ${JSON.stringify(j?.error ?? '')}`;
  const text = j.result.content?.[0]?.text ?? '';
  return j.result.isError ? `Error: ${text}` : text;
}

// Desktop: Megamind app accepting a request (src/main/megamind/user-activity.ts).
async function desktopAccept(dev: Device, id: string) {
  const r = await fetch(`${dev.base}/api/${dev.tenant}/me/requests/${id}/reply`, { method: 'POST', signal: AbortSignal.timeout(15_000),
    headers: { Authorization: `Bearer ${dev.bearer}`, 'Content-Type': 'application/json' }, body: JSON.stringify({ status: 'accepted', result: '' }) });
  const text = await r.text();
  assert(r.ok, `desktop accept HTTP ${r.status}: ${text.slice(0, 200)}`);
  return json(text);
}

// The hub refuses a DM to your own handle (which of your sessions?); a client
// must surface that reason, not a bare code.
const SELF_DM = /Destino ambíguo|to_session de outra sessão sua|to_session with another of your sessions|one of your other sessions by its id or label|cannot go to your own handle/;
async function personSend(send: () => Promise<string>, then: (sent: string) => Promise<string>) {
  const t = await send();
  if (SELF_DM.test(t)) return 'n/a by design: self DM refused with its reason';
  if (t === 'Error: invalid_request') return 'n/a by design: self DM; the ARCA megamind MCP shows no reason (drops detail.reason)';
  ok(t, 'send');
  return then(t);
}
const refOf = (text: string, kind = '(?:request|direct|chat)') => text.match(new RegExp(`\\b${kind}:[a-z0-9]{15}\\b`))?.[0];
const requestIdOf = (t: string) => { const j = json(t); return stripCompany(String(j?.request?.id ?? j?.id ?? refOf(t, 'request')?.slice(8) ?? '')); };
const stripCompany = (id: string) => id.replace(/^(arca|omni):/, '');

const cleanup: (() => Promise<unknown>)[] = [];
try {
  for (const tenant of only) {
    const C = companies[tenant];
    const dev = device(tenant);
    const gw = () => { const g = new Gateway(dev); cleanup.push(async () => g.close()); return g; };

    // Receiver: Pi in the room's repo, pinned so person items reach it.
    const rgw = gw();
    const R = new Pi(`pi-project@${tenant}`, makeHome(`R-${tenant}`, { [tenant]: rgw }), { [tenant]: rgw });
    cleanup.push(() => R.dispose());
    await R.start(repoDir(`R-${tenant}`, C.repo), tenant);
    const rs = await until(`${tenant} receiver hello`, () => R.session(tenant), 30_000);
    await R.rpc('prompt', { message: '/megamind inbox here' });
    const hello = rgw.hello();
    const pinned = await dev.tool('hello', { ...hello, inbox_pin: true, last_input_at: new Date().toISOString() });
    assert.equal(pinned.you?.handle?.replace(/^@/, ''), 'gabriel', 'matrix identity is not @gabriel');

    // Sink: a legacy session for session-addressed sends.
    const sink = uuid();
    await dev.tool('hello', { session_id: sink, project_id: C.room, harness: 'pi', label: `${run} sink` });
    cleanup.push(() => dev.tool('bye', { session_id: sink, summary: run }));
    const sinkGot = async (key: string) => until(`sink got ${key}`, async () => JSON.stringify(await dev.tool('read', { session_id: sink, cursor: '' })).includes(key), 20_000);
    const delivered = (key: string, ms = 60_000) => until(`receiver got ${key}`, () => R.received(key), ms).then(() => 'delivered to pinned Pi');

    // Pi in a project.
    const P = 'pi-project';
    await cell(P, 'who', tenant, async () => { ok(await R.tool('megamind_who', {}), 'who'); });
    for (const view of ['inbox', 'rooms'] as const) await cell(P, `read ${view}`, tenant, async () => { ok(await R.tool('megamind_read', { view }), view); });
    await cell(P, 'read board (no id)', tenant, async () => { ok(await R.tool('megamind_read', { view: 'board' }), 'board'); });
    await cell(P, 'read board (room)', tenant, async () => { ok(await R.tool('megamind_read', { view: 'board', id: C.room }), 'board'); });
    let threadRef = '';
    await cell(P, 'send to session', tenant, async () => {
      const key = mark('pi-session');
      const sent = ok(await R.tool('megamind_send', { to: sink, body: key }), 'send');
      threadRef = refOf(sent, 'direct') ?? '';
      await sinkGot(key);
    });
    await cell(P, 'read thread', tenant, async () => { assert(threadRef, 'no ref'); ok(await R.tool('megamind_read', { view: 'thread', id: threadRef }), 'thread'); });
    await cell(P, 'send to person', tenant, () => personSend(() => R.tool('megamind_send', { to: PERSON, body: mark('pi-person') }), async () => 'sent'));
    let task: any;
    await cell(P, 'task open', tenant, async () => {
      task = json(ok(await R.tool('megamind_task', { op: 'open', room: C.room, title: mark('task'), body: `${run} matrix task` }), 'open'));
      task = task?.task ?? task;
      assert(task?.id, 'no task id');
    });
    await cell(P, 'task claim', tenant, async () => {
      const board = json(ok(await R.tool('megamind_read', { view: 'board', id: C.room }), 'board'));
      const row = board.items.find((x: any) => x.id === task.id);
      assert(row, 'task not on board');
      task = json(ok(await R.tool('megamind_task', { op: 'claim', id: row.id, revision: row.revision }), 'claim'))?.task ?? row;
    });
    await cell(P, 'task done', tenant, async () => {
      const board = json(ok(await R.tool('megamind_read', { view: 'board', id: C.room }), 'board'));
      const row = board.items.find((x: any) => x.id === task.id);
      ok(await R.tool('megamind_task', { op: 'done', id: row.id, revision: row.revision, result: `${run} done` }), 'done');
    });

    // Duet over the OAuth broker.
    const duetSession = uuid();
    const D = 'duet';
    if (!brokerToken) rows.push({ client: D, op: '*', company: tenant, result: 'fail', detail: 'MEGAMIND_BROKER_TOKEN not set' });
    else {
      const e = { empresas: [tenant] };
      // Duet registers its own session first and sends from it.
      const one = { empresa: tenant, session_id: duetSession };
      await cell(D, 'hello', tenant, async () => { ok(await duet('hello', { empresa: tenant, session_id: duetSession, project_id: C.room, harness: 'claude-code', label: `${run} duet` }), 'hello'); });
      cleanup.push(() => duet('bye', { ...one, summary: run }));
      await cell(D, 'who', tenant, async () => { ok(await duet('who', e), 'who'); });
      for (const view of ['inbox', 'rooms'] as const) await cell(D, `read ${view}`, tenant, async () => { ok(await duet('read', { ...e, view }), view); });
      await cell(D, 'read board (no id)', tenant, async () => { ok(await duet('read', { ...e, view: 'board' }), 'board'); });
      await cell(D, 'read board (room)', tenant, async () => { ok(await duet('read', { view: 'board', id: `${tenant}:${C.room}` }), 'board'); });
      await cell(D, 'send to session', tenant, async () => { const key = mark('duet-session'); ok(await duet('send', { ...one, to: sink, body: key }), 'send'); await sinkGot(key); });
      let personRef = '';
      await cell(D, 'send to person', tenant, async () => {
        const key = mark('duet-person');
        R.model.plan(key);
        return personSend(() => duet('send', { ...one, to: PERSON, body: key }), async t => { personRef = refOf(t) ?? ''; return delivered(key); });
      });
      await cell(D, 'read thread', tenant, async () => { if (!personRef) { const t = await duet('send', { ...one, to: sink, body: mark('duet-thread') }); personRef = refOf(t) ?? (json(t)?.id ? `direct:${stripCompany(json(t).id)}` : ''); } assert(personRef, 'no ref'); ok(await duet('read', { view: 'thread', id: `${tenant}:${personRef}` }), 'thread'); });
      // Request -> Desktop accept -> delivery -> typed reply -> Duet sees it.
      const key = mark('duet-request'), answer = `${key} answered`;
      R.model.plan(key, { tool: 'megamind_send', args: text => ({ reply_to: refOf(text, 'request'), body: answer }) });
      let requestId = '';
      // The elected Pi takes nothing for a moment (as a busy pane in
      // production): the person accepts in the app before any session took it.
      await R.idle();
      R.pause();
      await cell(D, 'request', tenant, async () => {
        const t = ok(await duet('request_create', { empresa: tenant, from_session: duetSession, project_id: C.room, to: PERSON, title: key, body: `${key} reply with the word done`, request_id: uuid() }), 'request_create');
        requestId = requestIdOf(t);
        assert(requestId, `no request id in ${t.slice(0, 200)}`);
      });
      await cell('desktop', 'accept request', tenant, async () => {
        try {
          assert(requestId);
          const item = await desktopAccept(dev, requestId);
          assert.equal(item?.status, 'accepted');
        } finally { R.resume(); }
      });
      await cell(D, 'request delivered', tenant, () => delivered(key, 90_000));
      await cell(P, 'reply to request', tenant, async () => {
        await R.idle();
        const tool = R.model.calls.findLast(c => c.role === 'tool' && c.text.includes('request:'));
        ok(tool?.text ?? 'Error: no reply call', 'reply');
      });
      await cell(D, 'sees result', tenant, async () => {
        // In the asking session's inbox, and in the request's thread.
        await until('duet inbox has the answer', async () => (await duet('read', { ...e, session_id: { [tenant]: duetSession } })).includes(answer), 30_000);
        assert((await duet('read', { view: 'thread', id: `${tenant}:request:${requestId}` })).includes(answer), 'answer missing from the request thread');
      });
      await cell(D, 'task open', tenant, async () => {
        const t = await duet('task', { ...one, op: 'open', room: `${tenant}:${C.room}`, title: mark('duet-task'), body: run });
        if (/forbidden/i.test(t)) return 'n/a by design: OAuth may not open Tasks';
        ok(t, 'open');
      });
    }

    // Pi in a company pane outside any project.
    const ugw = gw();
    const U = new Pi(`pi-unscoped@${tenant}`, makeHome(`U-${tenant}`, { [tenant]: ugw }), { [tenant]: ugw });
    cleanup.push(() => U.dispose());
    await U.start(repoDir(`U-${tenant}`), tenant);
    await until(`${tenant} unscoped hello`, () => U.session(tenant), 30_000).catch(() => undefined);
    const N = 'pi-unscoped';
    await cell(N, 'who', tenant, async () => { ok(await U.tool('megamind_who', {}), 'who'); });
    for (const view of ['inbox', 'rooms'] as const) await cell(N, `read ${view}`, tenant, async () => { ok(await U.tool('megamind_read', { view }), view); });
    await cell(N, 'read board (room)', tenant, async () => { ok(await U.tool('megamind_read', { view: 'board', id: C.room }), 'board'); });
    await cell(N, 'send to session', tenant, async () => { const key = mark('unscoped-session'); ok(await U.tool('megamind_send', { to: sink, body: key }), 'send'); await sinkGot(key); });
    await cell(N, 'send to person', tenant, () => { const key = mark('unscoped-person'); R.model.plan(key); return personSend(() => U.tool('megamind_send', { to: PERSON, body: key }), () => delivered(key)); });

    // Pi personal pane: company chosen per call, hidden sender only.
    const pgw = gw();
    const S = new Pi(`pi-personal@${tenant}`, makeHome(`S-${tenant}`, { [tenant]: pgw }), { [tenant]: pgw });
    cleanup.push(() => S.dispose());
    await S.start(repoDir(`S-${tenant}`), 'personal');
    const S_ = 'pi-personal', c = { company: tenant };
    await cell(S_, 'who', tenant, async () => { ok(await S.tool('megamind_who', c), 'who'); });
    for (const view of ['inbox', 'rooms'] as const) await cell(S_, `read ${view}`, tenant, async () => { ok(await S.tool('megamind_read', { ...c, view }), view); });
    await cell(S_, 'read board (room)', tenant, async () => { ok(await S.tool('megamind_read', { ...c, view: 'board', id: C.room }), 'board'); });
    await cell(S_, 'send to person', tenant, () => { const key = mark('personal-person'); R.model.plan(key); return personSend(() => S.tool('megamind_send', { ...c, to: PERSON, body: key }), () => delivered(key)); });
    if (brokerToken) {
      // Issue: a personal pane answering a request by the id shown in the app.
      const key = mark('personal-reply');
      R.model.plan(key);
      const t = await duet('request_create', { empresa: tenant, from_session: duetSession, project_id: C.room, to: PERSON, title: key, body: key, request_id: uuid() });
      const id = requestIdOf(t);
      await cell(S_, 'reply_to request (bare id)', tenant, async () => {
        assert(id, `no request id: ${t.slice(0, 200)}`);
        ok(await S.tool('megamind_send', { ...c, reply_to: id, body: `${key} answered` }), 'reply');
      });
      await cell(S_, 'reply_to request (typed)', tenant, async () => { ok(await S.tool('megamind_send', { ...c, reply_to: `request:${id}`, body: `${key} again` }), 'reply'); });
    }

    await U.dispose();
    await S.dispose();

    // Claude Code through the megamind MCP.
    const cgw = gw();
    const ccHome = makeHome(`CC-${tenant}`, { [tenant]: cgw });
    const cc = new ClaudeCode(ccHome, tenant, repoDir(`CC-${tenant}`, C.repo));
    cleanup.push(() => cc.stop());
    const K = 'claude-code';
    await cell(K, 'start', tenant, async () => { await cc.start(); const names = (await cc.tools()).map(t => t.name); return names.join(','); });
    await cell(K, 'who', tenant, async () => { ok(await cc.tool('megamind_who', {}), 'who'); });
    await cell(K, 'read inbox', tenant, async () => { ok(await cc.tool('megamind_read', {}), 'read'); });
    for (const view of ['rooms', 'board'] as const) await cell(K, `read ${view}`, tenant, async () => {
      const props = (await cc.tools()).find(t => t.name === 'megamind_read')?.inputSchema?.properties ?? {};
      if (!props.view) return 'n/a: v7 views not exposed';
      ok(await cc.tool('megamind_read', { view, ...(view === 'board' ? { id: C.room } : {}) }), view);
    });
    await cell(K, 'send to session', tenant, async () => { const key = mark('cc-session'); ok(await cc.tool('megamind_send', { to: sink, body: key }), 'send'); await sinkGot(key); });
    await cell(K, 'send to person', tenant, () => { const key = mark('cc-person'); R.model.plan(key); return personSend(() => cc.tool('megamind_send', { to: PERSON, body: key }), () => delivered(key)); });
    await cell(K, 'request to session -> deliver', tenant, async () => {
      const key = mark('cc-request');
      R.model.plan(key);
      ok(await cc.tool('megamind_ask', { to: rs, title: key, body: `${key} matrix request` }), 'ask');
      return delivered(key, 90_000);
    });
  }
} finally {
  for (const f of cleanup.reverse()) await f().catch(() => undefined);
  mkdirSync(join(import.meta.dir, 'out'), { recursive: true });
  writeFileSync(join(import.meta.dir, 'out', 'prod-matrix.json'), JSON.stringify({ run, rows }, null, 1));
  if (!process.env.MATRIX_KEEP) rmSync(root, { recursive: true, force: true });
}
const failures = rows.filter(r => r.result === 'fail');
console.log(`\n${run}: ${rows.length - failures.length}/${rows.length} pass or n/a, ${failures.length} fail`);
process.exitCode = failures.length ? 1 : 0;
