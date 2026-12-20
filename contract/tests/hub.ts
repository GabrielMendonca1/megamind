// Starts the real hub binary in a temporary directory and provisions it the
// way an operator does (docs/INSTALAR.md): superuser by CLI, users by the
// PocketBase REST API, devices by the enrollment code flow. No mocks.

import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, writeFileSync, openSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

export const TENANT = "omni";

export type Reply = { status: number; json: any; text: string; headers: Headers };

export type User = { id: string; email: string; handle: string; role: string; password: string; token: string };

let forwardedCounter = 10;

export class Hub {
  private constructor(
    readonly base: string,
    readonly dir: string,
    readonly tenant: string,
    private proc: ChildProcess,
    private superToken: string,
  ) {}

  static async start(tenant = TENANT, eligible = false, collaboration = false): Promise<Hub> {
    const bin = process.env.MEGAMIND_CONTRACT_BIN;
    if (!bin) throw new Error("MEGAMIND_CONTRACT_BIN is not set; run contract/run.sh");
    const dir = mkdtempSync(join(tmpdir(), "megamind-contract-"));
    const data = join(dir, "data");
    const projects = join(dir, "projects.json");
    writeFileSync(projects, JSON.stringify({
      version: 1,
      projects: [{ id: "contract", title: "Contract project", status: "active", repos: [{ url: "https://github.com/example/contract" }] }],
    }));
    // A clean environment: nothing from the developer shell (GitHub tokens,
    // tenant overrides) may reach the hub. No variable points outside loopback.
    const env: Record<string, string> = {
      PATH: process.env.PATH ?? "/usr/bin:/bin",
      HOME: dir,
      TMPDIR: dir,
      MEGAMIND_TENANT: tenant,
      MEGAMIND_DOMAIN: "mainframe.contract.test",
      APP_URL: "https://mainframe.contract.test",
      MEGAMIND_SSH_HOST: "ssh.contract.test",
      MEGAMIND_GITHUB_ORG: "contract-org",
      [`${tenant.toUpperCase()}_TRUSTED_PROXY_CIDRS`]: "127.0.0.1/32",
      OMNI_PROJECTS_FILE: projects,
      OMNI_PUBLIC_URL: "https://mainframe.contract.test",
    };
    if (eligible) env.MEGAMIND_INBOX_ELIGIBLE_ONLY = "1";
    if (collaboration) {
      env.MEGAMIND_COLLAB_V7 = "1";
      env.MEGAMIND_HUMAN_COMPOSER = "1";
      env.MEGAMIND_DESKTOP_HUMAN_INGRESS = "1";
    }
    const superEmail = "root@contract.test";
    // This password is a CLI argument. A leading '-' in base64url can be
    // parsed as a flag, leaving the hub without its test superuser.
    const superPassword = randomBytes(18).toString("hex");
    const upsert = spawnSync(bin, ["superuser", "upsert", superEmail, superPassword, "--dir", data], { env, encoding: "utf8" });
    if (upsert.status !== 0) throw new Error(`superuser upsert failed: ${upsert.stderr || upsert.stdout}`);

    // freePort releases the port before the hub binds it, so a concurrent
    // test file can win the race and answer /api/health itself. The
    // superuser login proves we reached our own hub; otherwise retry on a
    // fresh port (CI run 47661793664).
    for (let attempt = 1; ; attempt++) {
      const port = await freePort();
      const log = openSync(join(dir, "hub.log"), "a");
      const proc = spawn(bin, ["serve", "--http", `127.0.0.1:${port}`, "--dir", data], { env, stdio: ["ignore", log, log] });
      const base = `http://127.0.0.1:${port}`;
      const deadline = Date.now() + 30_000;
      for (;;) {
        if (proc.exitCode !== null) {
          if (attempt < 3) break;
          throw new Error(`hub exited with ${proc.exitCode}:\n${readFileSync(join(dir, "hub.log"), "utf8")}`);
        }
        try {
          if ((await fetch(`${base}/api/health`)).ok) break;
        } catch {}
        if (Date.now() > deadline) throw new Error("hub did not become healthy in 30s");
        await Bun.sleep(100);
      }
      if (proc.exitCode === null) {
        const auth = await raw("POST", `${base}/api/collections/_superusers/auth-with-password`, { body: { identity: superEmail, password: superPassword } });
        if (auth.status === 200) return new Hub(base, dir, tenant, proc, auth.json.token);
        if (attempt >= 3) throw new Error(`superuser login failed: ${auth.text}`);
      }
      if (proc.exitCode === null) {
        const exited = new Promise((r) => proc.once("exit", r));
        proc.kill();
        await exited;
      }
    }
  }

  async stop() {
    if (this.proc.exitCode === null) {
      this.proc.kill("SIGTERM");
      await new Promise((resolve) => this.proc.once("exit", resolve));
    }
    if (process.env.CONTRACT_KEEP_DIR) console.log(`hub data kept in ${this.dir}`);
    else rmSync(this.dir, { recursive: true, force: true });
  }

  log(): string {
    return readFileSync(join(this.dir, "hub.log"), "utf8");
  }

  // Tenant routes: the peer is 127.0.0.1 (trusted) and claims TLS like the proxy does.
  async api(method: string, path: string, opts: { bearer?: string; body?: unknown; forwardedFor?: string; secure?: boolean; headers?: Record<string,string> } = {}): Promise<Reply> {
    const headers: Record<string, string> = { ...opts.headers };
    if (opts.secure !== false) headers["X-Forwarded-Proto"] = "https";
    if (opts.forwardedFor) headers["X-Forwarded-For"] = opts.forwardedFor;
    return raw(method, `${this.base}/api/${this.tenant}${path}`, { bearer: opts.bearer, body: opts.body, headers });
  }

  // Simulate the old app having read, but not acknowledged, a sent request.
  async markPreviouslyDeliveredRequest(id: string) {
    const saved = await raw("PATCH", `${this.base}/api/collections/mm_requests/records/${id}`, {
      bearer: this.superToken,
      body: { delivered_at: new Date().toISOString() },
    });
    if (saved.status !== 200 || !saved.json.delivered_at || saved.json.acked_at !== "" || saved.json.status !== "sent") {
      throw new Error(`seed previously delivered request: ${saved.status} ${saved.text}`);
    }
  }

  async expireOperatorGrant(id: string) {
    const saved = await raw("PATCH", `${this.base}/api/collections/mm_operator_grants/records/${id}`, {
      bearer: this.superToken, body: { expires_at: "2000-01-01T00:00:00Z" },
    });
    if (saved.status !== 200) throw new Error(`expire operator grant: ${saved.status} ${saved.text}`);
  }

  async createUser(handle: string, role: "admin" | "user" | "readonly"): Promise<User> {
    const email = `${handle}@contract.test`;
    const password = randomBytes(18).toString("base64url");
    const created = await raw("POST", `${this.base}/api/collections/users/records`, {
      bearer: this.superToken,
      body: { email, password, passwordConfirm: password, username: handle, handle, role, verified: true },
    });
    if (created.status !== 200) throw new Error(`create user ${handle}: ${created.status} ${created.text}`);
    const login = await raw("POST", `${this.base}/api/collections/users/auth-with-password`, { body: { identity: email, password } });
    if (login.status !== 200) throw new Error(`login ${handle}: ${login.status} ${login.text}`);
    return { id: created.json.id, email, handle, role, password, token: login.json.token };
  }

  // The device chooses its bearer and sends only the hash; the owner approves
  // the user code with their own PocketBase token; the device polls.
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
  if (opts.bearer) headers.Authorization = `Bearer ${opts.bearer}`;
  const res = await fetch(url, { method, headers, body: opts.body === undefined || opts.body instanceof FormData || opts.body instanceof URLSearchParams ? opts.body : JSON.stringify(opts.body) });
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
