import { strict as assert } from 'node:assert';
import { spawn, spawnSync, type ChildProcess } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { mkdirSync, writeFileSync, openSync, closeSync } from 'node:fs';
import { join } from 'node:path';
import { Device } from './wire';

export type Tenant = 'arca' | 'omni';
export const org = { arca: 'arca-tech-ltda', omni: 'omni-ogtech' };
export const repos = (tenant: Tenant) => ['alpha', 'beta', 'multi-a', 'multi-b'].map(x => `github.com/${org[tenant]}/${x}`);
export const cleanEnv = (home: string) => ({ PATH: process.env.PATH!, HOME: home, TMPDIR: home, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null', GIT_ALLOW_PROTOCOL: 'file' });
const nonce = () => `fixture-${randomBytes(24).toString('base64url')}`;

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

export class Hub {
  readonly base: string;
  readonly data: string;
  private proc?: ChildProcess;
  private superToken = '';
  private forwarded = 10;
  private rootPassword = nonce();
  constructor(readonly bin: string, readonly dir: string, readonly tenant: Tenant) {
    mkdirSync(dir, { recursive: true });
    this.data = join(dir, 'data');
    const address = Bun.serve({ hostname: '127.0.0.1', port: 0, fetch: () => new Response() });
    this.base = address.url.origin;
    address.stop(true);
    const [alpha, beta, a, b] = repos(tenant);
    writeFileSync(join(dir, 'projects.json'), JSON.stringify({ version: 1, projects: [
      { id: 'alpha', title: 'Alpha', status: 'active', repos: [{ url: `https://${alpha}` }] },
      { id: 'beta', title: 'Beta', status: 'active', repos: [{ url: `https://${beta}` }] },
      { id: 'multi', title: 'Multi', status: 'active', repos: [{ url: `https://${a}` }, { url: `https://${b}` }] },
    ] }));
  }
  async start(flags: Record<string, string> = {}) {
    const env = { ...cleanEnv(this.dir), MEGAMIND_TENANT: this.tenant, MEGAMIND_DOMAIN: `${this.tenant}.e2e.test`,
      APP_URL: `https://${this.tenant}.e2e.test`, MEGAMIND_SSH_HOST: '127.0.0.1', MEGAMIND_GITHUB_ORG: org[this.tenant],
      [`${this.tenant.toUpperCase()}_TRUSTED_PROXY_CIDRS`]: '127.0.0.1/32',
      [`${this.tenant.toUpperCase()}_PROJECTS_FILE`]: join(this.dir, 'projects.json'), ...flags };
    const root = 'root@e2e.test';
    const cmd = spawnSync(this.bin, ['superuser', 'upsert', root, this.rootPassword, '--dir', this.data], { env });
    assert.equal(cmd.status, 0, `superuser CLI failed (${this.tenant})`);
    const log = openSync(join(this.dir, 'hub.log'), 'a', 0o600);
    this.proc = spawn(this.bin, ['serve', '--http', new URL(this.base).host, '--dir', this.data], { env, stdio: ['ignore', log, log] });
    closeSync(log);
    await until(`${this.tenant} hub health`, async () => {
      assert.equal(this.proc?.exitCode, null, `hub exited; see ${this.dir}/hub.log`);
      try { return (await fetch(`${this.base}/api/health`, { signal: AbortSignal.timeout(500) })).ok; } catch { return false; }
    }, 25_000);
    this.superToken = (await this.json('/api/collections/_superusers/auth-with-password', { identity: root, password: this.rootPassword })).token;
    return this;
  }
  async stop() { await stop(this.proc); }
  async json(path: string, body?: unknown, bearer?: string, headers: Record<string, string> = {}, method?: string) {
    const res = await fetch(this.base + path, {
      method: method ?? (body === undefined ? 'GET' : 'POST'), redirect: 'error', signal: AbortSignal.timeout(8_000),
      headers: { 'X-Forwarded-Proto': 'https', ...(bearer ? { Authorization: `Bearer ${bearer}` } : {}), ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}), ...headers },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    assert(res.ok, `${this.tenant} ${path.split('?')[0]}: HTTP ${res.status}`);
    return res.json();
  }
  api(path: string, body?: unknown, bearer?: string, headers?: Record<string, string>, method?: string) {
    return this.json(`/api/${this.tenant}${path}`, body, bearer, headers, method);
  }
  rows(collection: string, filter = '') {
    return this.json(`/api/collections/${collection}/records?perPage=200&filter=${encodeURIComponent(filter)}`, undefined, this.superToken);
  }
  async user(handle: string) {
    const email = `${handle}@e2e.test`, password = nonce();
    const { id } = await this.json('/api/collections/users/records', {
      email, password, passwordConfirm: password, username: handle, handle, github_login: handle, role: 'user', verified: true,
    }, this.superToken);
    // Seed the synthetic org roster instead of calling the real GitHub API.
    await this.json('/api/collections/mm_org_access/records', { user: id, github_login: handle, org_role: 'member', repos: {} }, this.superToken);
    const { token } = await this.json('/api/collections/users/auth-with-password', { identity: email, password });
    return { id, email, password, token };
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
