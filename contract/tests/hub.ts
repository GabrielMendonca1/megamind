// Starts the real server in a temporary directory and provisions it the way a
// team does: the operator creates the company, its owner invites people, and
// each person signs in with a one-time link and approves their computers in the
// browser. No mocks.

import { Database } from "bun:sqlite";
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, writeFileSync, openSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

export const TENANT = "omni";

export type Reply = { status: number; json: any; text: string; headers: Headers };

// token is the browser session of the person ("name=value" of its cookie).
export type User = { id: string; email: string; handle: string; role: string; token: string };

const site = "https://mainframe.contract.test";
const sessionCookie = "__Host-mm_session=";

let forwardedCounter = 10;

export class Hub {
  private constructor(
    readonly base: string,
    readonly dir: string,
    readonly tenant: string,
    private proc: ChildProcess,
    private env: Record<string, string>,
    private owner: string,
  ) {}

  static async start(tenant = TENANT): Promise<Hub> {
    const bin = process.env.MEGAMIND_CONTRACT_BIN;
    if (!bin) throw new Error("MEGAMIND_CONTRACT_BIN is not set; run contract/run.sh");
    const dir = mkdtempSync(join(tmpdir(), "megamind-contract-"));
    const projects = join(dir, "projects.json");
    writeFileSync(projects, JSON.stringify({
      version: 1,
      projects: [{ id: "contract", title: "Contract project", status: "active", repos: [{ url: "https://github.com/example/contract" }] }],
    }));
    // A clean environment: nothing from the developer shell (GitHub tokens)
    // may reach the server. No variable points outside loopback.
    const env: Record<string, string> = {
      PATH: process.env.PATH ?? "/usr/bin:/bin",
      HOME: dir,
      TMPDIR: dir,
      MEGAMIND_URL: site,
      MEGAMIND_DATA: join(dir, "server"),
      MEGAMIND_SSH_HOST: "ssh.contract.test",
      MEGAMIND_GITHUB_ORG: "contract-org",
      MEGAMIND_TRUSTED_PROXY_CIDRS: "127.0.0.1/32",
      MEGAMIND_PROJECTS_FILE: projects,
    };
    // freePort releases the port before the server binds it, so a concurrent
    // test file can win the race. The sign-in link below only works on our own
    // server; otherwise retry on a fresh port (CI run 47661793664).
    for (let attempt = 1; ; attempt++) {
      const port = await freePort();
      const log = openSync(join(dir, "hub.log"), "a");
      const proc = spawn(bin, ["serve"], { env: { ...env, MEGAMIND_LISTEN: `127.0.0.1:${port}` }, stdio: ["ignore", log, log] });
      // afterAll does not run when the test is stopped or never got its hub. This one waits
      // for the end of the test's process, whatever ends it, and then ends the server.
      spawn("/bin/sh", ["-c", 'cat >/dev/null; case "$(ps -o command= -p "$1")" in "$2 serve") kill -9 "$1";; esac', "sh", String(proc.pid), bin],
        { stdio: ["pipe", "ignore", "ignore"], detached: true }).unref();
      const base = `http://127.0.0.1:${port}`;
      const deadline = Date.now() + 30_000;
      while (proc.exitCode === null) {
        try {
          if ((await fetch(`${base}/api/health`)).ok) break;
        } catch {}
        if (Date.now() > deadline) throw new Error("server did not become healthy in 30s");
        await Bun.sleep(100);
      }
      if (proc.exitCode === null) {
        const hub = new Hub(base, dir, tenant, proc, env, "");
        const out = attempt === 1 ? hub.megamind("company", "add", tenant, "--name", "Contract", "--owner", "root@contract.test") : hub.megamind("login-link", "root@contract.test");
        try {
          hub.owner = await hub.signIn(out);
          return hub;
        } catch (error) {
          if (attempt >= 3) throw error;
        }
        const exited = new Promise((r) => proc.once("exit", r));
        proc.kill();
        await exited;
      } else if (attempt >= 3) {
        throw new Error(`server exited with ${proc.exitCode}:\n${readFileSync(join(dir, "hub.log"), "utf8")}`);
      }
    }
  }

  // The company's own folder.
  get data(): string {
    return join(this.dir, "server", "companies", this.tenant);
  }

  // The operator's command line, next to the running server.
  private megamind(...args: string[]): string {
    const out = spawnSync(process.env.MEGAMIND_CONTRACT_BIN!, args, { env: this.env, encoding: "utf8" });
    if (out.status !== 0) throw new Error(`megamind ${args[0]} failed: ${out.stderr || out.stdout}`);
    return out.stdout;
  }

  // Follows a printed sign-in link, as the person's browser does.
  private async signIn(printed: string): Promise<string> {
    const path = printed.match(/https:\/\/\S+?(\/login\/link\/\S+)/)![1];
    const reply = await this.page("POST", path, "");
    const cookie = reply.headers.get("set-cookie")?.match(/__Host-mm_session=[^;]+/)?.[0];
    if (reply.status !== 303 || !cookie) throw new Error(`sign-in link: ${reply.status} ${reply.text}`);
    return cookie;
  }

  private page(method: string, path: string, cookie: string, form: Record<string, string> = {}): Promise<Reply> {
    return raw(method, this.base + path, { bearer: cookie, body: method === "GET" ? undefined : new URLSearchParams(form), headers: { "X-Forwarded-Proto": "https", "Sec-Fetch-Site": "same-origin" } });
  }

  async stop() {
    if (this.proc.exitCode === null) {
      this.proc.kill("SIGTERM");
      await new Promise((resolve) => this.proc.once("exit", resolve));
    }
    if (process.env.CONTRACT_KEEP_DIR) console.log(`hub data kept in ${this.dir}`);
    else rmSync(this.dir, { recursive: true, force: true });
  }

  get pid(): number {
    return this.proc.pid!;
  }

  log(): string {
    return readFileSync(join(this.dir, "hub.log"), "utf8");
  }

  // Tenant routes: the peer is 127.0.0.1 (trusted) and claims TLS like the proxy does.
  async api(method: string, path: string, opts: { bearer?: string; body?: unknown; forwardedFor?: string; secure?: boolean; headers?: Record<string,string> } = {}): Promise<Reply> {
    const headers: Record<string, string> = { ...opts.headers };
    if (opts.secure !== false) headers["X-Forwarded-Proto"] = "https";
    if (opts.forwardedFor) headers["X-Forwarded-For"] = opts.forwardedFor;
    if (opts.bearer?.startsWith(sessionCookie)) headers["Sec-Fetch-Site"] = "same-origin";
    return raw(method, `${this.base}/api/${this.tenant}${path}`, { bearer: opts.bearer, body: opts.body, headers });
  }

  // What an operator does on the admin page (megamind admin), written directly.
  private admin(sql: string, ...values: string[]) {
    const db = new Database(join(this.data, "data.db"));
    try {
      db.run("PRAGMA busy_timeout = 5000");
      if (db.query(sql).run(...values).changes !== 1) throw new Error(`no row changed: ${sql}`);
    } finally {
      db.close();
    }
  }

  async expireOperatorGrant(id: string) {
    this.admin("UPDATE mm_operator_grants SET expires_at = '2000-01-01 00:00:00.000Z' WHERE id = ?", id);
  }

  async createUser(handle: string, role: "user" | "readonly"): Promise<User> {
    const email = `${handle}@contract.test`;
    const invited = await this.page("POST", `/companies/${this.tenant}/invites`, this.owner, { email: "", role: "creator" });
    const path = invited.text.match(/\/invites\/[\w-]{22}(?=")/)?.[0];
    if (invited.status !== 200 || !path) throw new Error(`invite ${handle}: ${invited.status} ${invited.text}`);
    const token = await this.signIn(this.megamind("login-link", email));
    const accepted = await this.page("POST", path, token);
    if (accepted.status !== 303) throw new Error(`accept ${handle}: ${accepted.status} ${accepted.text}`);
    const db = new Database(join(this.data, "data.db"), { readonly: true });
    const { id } = db.query("SELECT id FROM users WHERE email = ?").get(email) as { id: string };
    db.close();
    if (role !== "user") this.admin("UPDATE users SET role = ? WHERE id = ?", role, id);
    return { id, email, handle, role, token };
  }

  // The device chooses its bearer and sends only the hash; the person approves
  // the user code in their browser; the device polls.
  async enroll(user: User, label: string): Promise<{ device: Device; start: any; approve: any; poll: any }> {
    const bearer = randomBytes(32).toString("base64url");
    const forwardedFor = `198.51.100.${forwardedCounter++}`;
    const start = await this.api("POST", "/devices/enrollments", {
      body: { label, credential_hash: createHash("sha256").update(bearer).digest("hex") },
      forwardedFor,
    });
    if (start.status !== 200) throw new Error(`enrollment start: ${start.status} ${start.text}`);
    const approve = await this.api("POST", "/devices/enrollments/approve", {
      bearer: user.token,
      body: { user_code: start.json.user_code, confirm: true },
      forwardedFor,
    });
    if (approve.status !== 200) throw new Error(`enrollment approve: ${approve.status} ${approve.text}`);
    const poll = await this.api("POST", `/devices/enrollments/${start.json.enrollment_id}/poll`, { bearer, forwardedFor });
    if (poll.status !== 200 || poll.json.status !== "approved") throw new Error(`enrollment poll: ${poll.status} ${poll.text}`);
    return { device: new Device(this, user, approve.json.device_id, bearer), start: start.json, approve: approve.json, poll: poll.json };
  }
}

export type ToolResult = { isError: boolean; payload: any; rpc: any; status: number };

export class Device {
  private nextId = 1;
  constructor(readonly hub: Hub, readonly user: User, readonly id: string, public bearer: string) {}

  async rpc(method: string, params?: unknown, bearer = this.bearer): Promise<Reply> {
    const body: Record<string, unknown> = { jsonrpc: "2.0", id: this.nextId++, method };
    if (params !== undefined) body.params = params;
    return this.hub.api("POST", "/mcp", { bearer, body });
  }

  async call(name: string, args: Record<string, unknown>, session?: string): Promise<ToolResult> {
    // The caller's session travels in _meta, as mm sends it; tools take none.
    const params: Record<string, unknown> = { name, arguments: args };
    if (session) params._meta = { "megamind/session_id": session };
    const reply = await this.rpc("tools/call", params);
    if (reply.status !== 200 || !reply.json?.result) {
      return { isError: true, payload: reply.json, rpc: reply.json, status: reply.status };
    }
    const result = reply.json.result;
    let payload: any = result.content[0].text;
    try {
      payload = JSON.parse(payload);
    } catch {}
    return { isError: result.isError === true, payload, rpc: reply.json, status: reply.status };
  }
}

async function raw(method: string, url: string, opts: { bearer?: string; body?: unknown; headers?: Record<string, string> } = {}): Promise<Reply> {
  const headers: Record<string, string> = { ...(opts.headers ?? {}) };
  if (opts.body !== undefined && !(opts.body instanceof FormData) && !(opts.body instanceof URLSearchParams)) headers["Content-Type"] = "application/json";
  if (opts.bearer?.startsWith(sessionCookie)) headers.Cookie = opts.bearer;
  else if (opts.bearer) headers.Authorization = `Bearer ${opts.bearer}`;
  const res = await fetch(url, { method, headers, redirect: "manual", body: opts.body === undefined || opts.body instanceof FormData || opts.body instanceof URLSearchParams ? opts.body : JSON.stringify(opts.body) });
  const text = await res.text();
  let json: any = undefined;
  try {
    json = JSON.parse(text);
  } catch {}
  return { status: res.status, json, text, headers: res.headers };
}

async function freePort(): Promise<number> {
  const server = Bun.serve({ port: 0, hostname: "127.0.0.1", fetch: () => new Response() });
  const port = server.port;
  server.stop(true);
  return port;
}
