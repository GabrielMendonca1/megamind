import { strict as assert } from 'node:assert';
import { Database } from 'bun:sqlite';
import { spawn, spawnSync, type ChildProcess } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { mkdirSync, writeFileSync, openSync, closeSync } from 'node:fs';
import { join } from 'node:path';
import { Device } from './wire';

export type Tenant = 'arca' | 'omni';
export const org = { arca: 'arca-tech-ltda', omni: 'omni-ogtech' };
export const repos = (tenant: Tenant) => ['alpha', 'beta', 'multi-a', 'multi-b'].map(x => `github.com/${org[tenant]}/${x}`);
export const cleanEnv = (home: string) => ({ PATH: process.env.PATH!, HOME: home, TMPDIR: home, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null', GIT_ALLOW_PROTOCOL: 'file' });

export async function until<T>(label: string, f: () => T | Promise<T>, ms = 12_000): Promise<NonNullable<T>> {
  const end = Date.now() + ms;
  while (Date.now() < end) {
    const result = await f();
    if (result) return result as NonNullable<T>;
    await Bun.sleep(80);
  }
  throw new Error(`timed out: ${label}`);
}

export async function stop(proc?: ChildProcess) {
  if (!proc || proc.exitCode !== null || proc.signalCode !== null) return;
  await new Promise<void>(resolve => {
    const timer = setTimeout(() => proc.kill('SIGKILL'), 2_000);
    proc.once('exit', () => { clearTimeout(timer); resolve(); });
    proc.kill('SIGTERM');
  });
}

const cookie = '__Host-mm_session=';

// One server with one company, provisioned as an operator does: the command
// line makes the company and sign-in links; each person accepts an invitation.
export class Hub {
  readonly base: string;
  readonly data: string;
  private proc?: ChildProcess;
  private env: Record<string, string>;
  private owner = '';
  private forwarded = 10;
  constructor(readonly bin: string, readonly dir: string, readonly tenant: Tenant) {
    mkdirSync(dir, { recursive: true });
    const server = join(dir, 'data');
    this.data = join(server, 'companies', tenant);
    const address = Bun.serve({ hostname: '127.0.0.1', port: 0, fetch: () => new Response() });
    this.base = address.url.origin;
    address.stop(true);
    const [alpha, beta, a, b] = repos(tenant);
    writeFileSync(join(dir, 'projects.json'), JSON.stringify({ version: 1, projects: [
      { id: 'alpha', title: 'Alpha', status: 'active', repos: [{ url: `https://${alpha}` }] },
      { id: 'beta', title: 'Beta', status: 'active', repos: [{ url: `https://${beta}` }] },
      { id: 'multi', title: 'Multi', status: 'active', repos: [{ url: `https://${a}` }, { url: `https://${b}` }] },
    ] }));
    this.env = { ...cleanEnv(dir), MEGAMIND_URL: `https://${tenant}.e2e.test`, MEGAMIND_DATA: server, MEGAMIND_LISTEN: new URL(this.base).host,
      MEGAMIND_TRUSTED_PROXY_CIDRS: '127.0.0.1/32', MEGAMIND_SSH_HOST: '127.0.0.1', MEGAMIND_GITHUB_ORG: org[tenant],
      MEGAMIND_PROJECTS_FILE: join(dir, 'projects.json') };
  }
  async start(flags: Record<string, string> = {}) {
    const log = openSync(join(this.dir, 'hub.log'), 'a', 0o600);
    this.proc = spawn(this.bin, ['serve'], { env: { ...this.env, ...flags }, stdio: ['ignore', log, log] });
    closeSync(log);
    await until(`${this.tenant} health`, async () => {
      assert.equal(this.proc?.exitCode, null, `server exited; see ${this.dir}/hub.log`);
      try { return (await fetch(`${this.base}/api/health`, { signal: AbortSignal.timeout(500) })).ok; } catch { return false; }
    }, 25_000);
    if (!this.owner) this.owner = await this.signIn('company', 'add', this.tenant, '--owner', 'root@e2e.test');
    return this;
  }
  async stop() { await stop(this.proc); }
  // Runs a command that prints a sign-in link, and opens it.
  private async signIn(...args: string[]) {
    const out = spawnSync(this.bin, args, { env: this.env, encoding: 'utf8' });
    assert.equal(out.status, 0, `megamind ${args[0]} failed (${this.tenant})`);
    const reply = await this.form(new URL(out.stdout.match(/https:\S+\/login\/link\/\S+/)![0]).pathname, {});
    return reply.headers.get('set-cookie')!.match(/__Host-mm_session=[^;]+/)![0];
  }
  private form(path: string, form: Record<string, string>, session = '') {
    return fetch(this.base + path, { method: 'POST', redirect: 'manual', body: new URLSearchParams(form),
      headers: { 'X-Forwarded-Proto': 'https', 'Sec-Fetch-Site': 'same-origin', Cookie: session } });
  }
  // bearer is a device credential, or the browser session of a person.
  async json(path: string, body?: unknown, bearer?: string, headers: Record<string, string> = {}, method?: string) {
    const auth = !bearer ? {} : bearer.startsWith(cookie) ? { Cookie: bearer, 'Sec-Fetch-Site': 'same-origin' } : { Authorization: `Bearer ${bearer}` };
    const res = await fetch(this.base + path, {
      method: method ?? (body === undefined ? 'GET' : 'POST'), redirect: 'error', signal: AbortSignal.timeout(8_000),
      headers: { 'X-Forwarded-Proto': 'https', ...auth, ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}), ...headers },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    assert(res.ok, `${this.tenant} ${path.split('?')[0]}: HTTP ${res.status}`);
    return res.json();
  }
  api(path: string, body?: unknown, bearer?: string, headers?: Record<string, string>, method?: string) {
    return this.json(`/api/${this.tenant}${path}`, body, bearer, headers, method);
  }
  private db<T>(fn: (db: Database) => T): T {
    const db = new Database(join(this.data, 'data.db'));
    try { db.run('PRAGMA busy_timeout = 5000'); return fn(db); } finally { db.close(); }
  }
  // The company's own records; where is SQL.
  async rows(table: string, where = '1 = 1') {
    return { items: this.db(db => db.query(`SELECT * FROM ${table} WHERE ${where}`).all()) as any[] };
  }
  async user(handle: string) {
    const email = `${handle}@e2e.test`;
    const page = await (await this.form(`/companies/${this.tenant}/invites`, { email: '', role: 'creator' }, this.owner)).text();
    const token = await this.signIn('login-link', email);
    assert.equal((await this.form(page.match(/\/invites\/[\w-]{22}(?=")/)![0], {}, token)).status, 303, 'invitation refused');
    const id = this.db(db => {
      const { id } = db.query('SELECT id FROM users WHERE email = ?').get(email) as { id: string };
      // Seed the synthetic org roster instead of calling the real GitHub API.
      db.query('UPDATE users SET github_login = ? WHERE id = ?').run(handle, id);
      db.query("INSERT INTO mm_org_access (id, user, github_login, org_role, repos) VALUES (?, ?, ?, 'member', '{}')").run(`org${id}`.slice(0, 15), id, handle);
      return id;
    });
    return { id, email, token };
  }
  async device(user: { token: string }, label: string) {
    const token = randomBytes(32).toString("base64url"), headers = { 'X-Forwarded-For': `198.51.100.${this.forwarded++}` };
    const start = await this.api('/devices/enrollments', { label, credential_hash: createHash('sha256').update(token).digest('hex') }, undefined, headers);
    await this.api('/devices/enrollments/approve', { user_code: start.user_code, confirm: true }, user.token, headers);
    const poll = await this.api(`/devices/enrollments/${start.enrollment_id}/poll`, undefined, token, headers, 'POST');
    assert.equal(poll.status, 'approved');
    return new Device(this.base, this.tenant, token);
  }
}
