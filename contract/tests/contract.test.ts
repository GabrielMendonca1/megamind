// Contract tests against the real hub binary (see hub.ts). Tests in this file
// share one server and run in order; each scenario creates its own sessions.

import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { Device, Hub, TENANT, type User } from "./hub";
import { SchemaRegistry } from "./validator";

const root = join(import.meta.dir, "..");
const schemas = new SchemaRegistry(join(root, "schema"));
const manifest = JSON.parse(readFileSync(join(root, "manifest.json"), "utf8"));
const LISTED: string[] = [...manifest.listed.core, ...manifest.listed.legacy].sort();
const HIDDEN: string[] = Object.keys(manifest.hidden).sort();

let hub: Hub;
let alice: User, bob: User, carol: User, dave: User;
let aliceDev: Device, bobDev: Device, carolDev: Device, daveDev: Device;
let A: string, B: string; // alice and bob sessions in project "contract"
let daveInboxSession: string, daveOtherSession: string;

const uuid = () => crypto.randomUUID();

function valid(schema: string, value: unknown) {
  const errors = schemas.validate(schema, value);
  if (errors.length) throw new Error(`${schema}: ${errors.slice(0, 5).join("; ")}\n${JSON.stringify(value).slice(0, 1500)}`);
}

// Calls one tool: the arguments must satisfy the contract input schema and a
// success must satisfy the output schema; an error must satisfy error.schema.json.
async function tool(device: Device, name: string, args: Record<string, unknown>, invalidInput = false) {
  if (LISTED.includes(name)) {
    if (invalidInput) expect(schemas.validate(`tools/${name}.input.schema.json`, args)).not.toEqual([]);
    else valid(`tools/${name}.input.schema.json`, args);
  }
  const result = await device.call(name, args);
  expect(result.status).toBe(200);
  validDef("toolCallResult", result.rpc.result);
  if (result.isError) valid("error.schema.json", result.payload);
  else if (LISTED.includes(name) || name === "chat_members") valid(`tools/${name}.output.schema.json`, result.payload);
  return result;
}

async function ok(device: Device, name: string, args: Record<string, unknown>) {
  const result = await tool(device, name, args);
  if (result.isError) throw new Error(`${name} failed: ${JSON.stringify(result.payload)}`);
  return result.payload;
}

// invalidInput: the contract input schema must reject these arguments too.
async function fails(device: Device, name: string, args: Record<string, unknown>, invalidInput = false): Promise<string> {
  const result = await tool(device, name, args, invalidInput);
  expect(result.isError).toBe(true);
  return result.payload.error.code;
}

function validDef(def: string, value: unknown) {
  const errors = schemas.validateRef("http.schema.json", def, value);
  if (errors.length) throw new Error(`http#${def}: ${errors.slice(0, 5).join("; ")}\n${JSON.stringify(value).slice(0, 1500)}`);
}

// paths: [] sidesteps XFAIL-1 (paths: null when a session never sent paths),
// which has its own test below.
async function hello(device: Device, session: string, project: string, label: string) {
  return ok(device, "hello", { session_id: session, project_id: project, harness: "pi", label, paths: [] });
}

beforeAll(async () => {
  hub = await Hub.start();
  alice = await hub.createUser("alice", "user");
  bob = await hub.createUser("bob", "user");
  carol = await hub.createUser("carol", "readonly");
  dave = await hub.createUser("dave", "user");
  const enrolled = await hub.enroll(alice, "Alice laptop");
  validDef("enrollmentStart", enrolled.start);
  validDef("enrollmentApprove", enrolled.approve);
  validDef("enrollmentPoll", enrolled.poll);
  aliceDev = enrolled.device;
  bobDev = (await hub.enroll(bob, "Bob workstation")).device;
  carolDev = (await hub.enroll(carol, "Carol readonly box")).device;
  daveDev = (await hub.enroll(dave, "Dave inbox laptop")).device;
  A = uuid();
  B = uuid();
  await hello(aliceDev, A, "contract", "alice contract session");
  await hello(bobDev, B, "contract", "bob contract session");
}, 120_000);

afterAll(async () => {
  if (hub) await hub.stop();
});

describe("SSH access grants", () => {
  test("public CA, closed input, and deny-by-default signing policy", async () => {
    const ca = await hub.api("GET", "/devices/ssh-ca");
    expect(ca.status).toBe(200);
    validDef("sshIssuerPublic", ca.json);
    const path = "/devices/ssh-cert";
    const body = { target: "contract", session_id: A };
    validDef("sshGrantRequest", body);
    expect((await hub.api("POST", path, { body })).status).toBe(401);
    expect((await hub.api("POST", path, { bearer: aliceDev.bearer, body })).status).toBe(403);
    expect((await hub.api("POST", path, { bearer: aliceDev.bearer, body: { ...body, principal: "root" } })).status).toBe(400);
  });
});

describe("transport", () => {
  test("tenant routes refuse a request that did not arrive over TLS", async () => {
    const reply = await hub.api("POST", "/mcp", { bearer: aliceDev.bearer, body: {}, secure: false });
    expect(reply.status).toBe(403);
    valid("error.schema.json", reply.json);
    expect(reply.json.error.code).toBe("forbidden");
  });

  test("MCP without a device bearer is 401 unauthenticated", async () => {
    const reply = await hub.api("POST", "/mcp", { bearer: alice.token, body: { jsonrpc: "2.0", id: 1, method: "tools/list" } });
    expect(reply.status).toBe(401);
    valid("error.schema.json", reply.json);
    expect(reply.json.error.code).toBe("unauthenticated");
  });

  test("skills served from this hub volume: direct lookup, manifest and verified read", async () => {
    const dir = join(hub.dir, "data", "skills", "sample");
    mkdirSync(dir, { recursive: true });
    const text = "---\nname: sample\ndescription: Test\n---\nHello!\n";
    writeFileSync(join(dir, "SKILL.md"), text);
    const uri = "skill://sample/SKILL.md";
    const rpc = async (method: string, params = {}) => (await aliceDev.rpc(method, params)).json.result;
    const get = await rpc("skills/get", { uri });
    const list = await rpc("skills/list");
    const read = await rpc("resources/read", { uri });
    for (const [def, result] of Object.entries({ get, list, read })) {
      expect(schemas.validateRef("skills.schema.json", def, result)).toEqual([]);
    }
    expect(list.skills).toEqual([get.skill]);
    expect(read.contents[0]).toEqual({ uri, mimeType: "text/markdown", text });
    expect(get.skill.resources).toEqual([{ uri, size: Buffer.byteLength(text), digest: "sha256:" + new Bun.CryptoHasher("sha256").update(text).digest("hex") }]);
  });

  test("initialize announces protocol 2025-03-26, server v6 and the tenant flags", async () => {
    const reply = await aliceDev.rpc("initialize", { protocolVersion: "2025-03-26", capabilities: {}, clientInfo: { name: "contract", version: "1" } });
    expect(reply.status).toBe(200);
    validDef("initializeResult", reply.json.result);
    expect(reply.json.result.protocolVersion).toBe(manifest.protocolVersion);
    expect(reply.json.result.serverInfo.version).toBe(manifest.serverVersion);
    expect(reply.json.result.capabilities.omni.core).toBe(6);
    expect(reply.json.result.capabilities.omni.session_device).toBe(true);
  });
});

describe("tools/list", () => {
  let tools: any[];
  beforeAll(async () => {
    const reply = await aliceDev.rpc("tools/list");
    expect(reply.status).toBe(200);
    validDef("toolsListResult", reply.json.result);
    tools = reply.json.result.tools;
  });

  test("lists exactly the six core tools and the six legacy tools without a v6 substitute", () => {
    expect(tools.map((t) => t.name)).toEqual(LISTED);
    for (const name of HIDDEN) expect(tools.map((t) => t.name)).not.toContain(name);
  });

  test("advertised inputSchema matches the contract input schema (names, required, types)", () => {
    for (const advertised of tools) {
      const contract = schemas.get(`tools/${advertised.name}.input.schema.json`) as any;
      const props = advertised.inputSchema.properties;
      expect({ tool: advertised.name, names: Object.keys(props).sort() }).toEqual({ tool: advertised.name, names: Object.keys(contract.properties).sort() });
      expect({ tool: advertised.name, required: [...advertised.inputSchema.required].sort() }).toEqual({ tool: advertised.name, required: [...(contract.required ?? [])].sort() });
      for (const [arg, schema] of Object.entries<any>(props)) {
        expect({ tool: advertised.name, arg, type: schema.type }).toEqual({ tool: advertised.name, arg, type: schemas.typeOf(`tools/${advertised.name}.input.schema.json`, `#/properties/${arg}`) });
      }
    }
  });

  test("listed tools are not marked deprecated", () => {
    for (const t of tools) expect(t.description.startsWith("[deprecated]")).toBe(false);
  });

  test("hidden legacy tools stay callable during the deprecation window", async () => {
    const can = await ok(aliceDev, "can", { session_id: A, action: "deploy" });
    expect(can).toMatchObject({ autonomous: true, authority: "self", approvers: [], stale: false });
    const list = await ok(aliceDev, "list_agents", {});
    expect(Array.isArray(list.items)).toBe(true);
    const approval = await ok(aliceDev, "approval_request", { session_id: A, action: "push", summary: "legacy no-op", request_id: uuid() });
    expect(approval).toMatchObject({ status: "approved", authority: "self", decision_kind: "self", note: "approvals disabled" });
    // Drain the decision this created so later inbox assertions start clean.
    const drained = await ok(aliceDev, "read", { session_id: A });
    expect(drained.items.some((i: any) => i.kind === "decision" && i.auto_approved === true && i.from.kind === "system")).toBe(true);
  });

  test("an unknown tool is a JSON-RPC error, not a tool result", async () => {
    const reply = await aliceDev.rpc("tools/call", { name: "nope", arguments: {} });
    expect(reply.json.error.code).toBe(-32602);
  });

  test("arguments outside the input schema are invalid_request", async () => {
    expect(await fails(aliceDev, "who", { project_id: "contract", extra: true }, true)).toBe("invalid_request");
    expect(await fails(aliceDev, "read", { session_id: A.toUpperCase() }, true)).toBe("invalid_request");
    expect(await fails(aliceDev, "request_create", { from_session: A, to: "bob", title: "x", body: "y", request_id: uuid() }, true)).toBe("invalid_request");
    expect(await fails(aliceDev, "send", { session_id: A, to: "#omni", body: "", request_id: uuid() }, true)).toBe("invalid_request");
  });
});

describe("core tools", () => {
  test("hello returns the session, who you are and validates the output", async () => {
    const out = await hello(aliceDev, A, "contract", "alice contract session");
    expect(out.session.session_id).toBe(A);
    expect(out.you.handle).toBe("alice");
  });

  // Regression (was XFAIL-1): a session that never sent paths must answer "paths": [], not null.
  test("hello without paths returns paths as an array", async () => {
    await ok(aliceDev, "hello", { session_id: uuid(), project_id: "contract", harness: "pi", label: "alice session without paths" });
  });

  test("who lists people with their sessions", async () => {
    const out = await ok(aliceDev, "who", { project_id: "contract" });
    const people = Object.fromEntries(out.people.map((p: any) => [p.handle, p]));
    expect(people.alice.sessions.map((s: any) => s.session_id)).toContain(A);
    expect(people.bob.sessions.map((s: any) => s.session_id)).toContain(B);
    expect(people.alice.sessions.find((s: any) => s.session_id === A)).toMatchObject({
      same_device: true, device_id: aliceDev.id, device_label: "Alice laptop",
    });
    expect(people.bob.sessions.find((s: any) => s.session_id === B)).toMatchObject({
      same_device: false, device_id: bobDev.id, device_label: "Bob workstation",
    });
    expect(out.org).toBe("contract-org");
  });

  test("chat_members lists the device for each session", async () => {
    const { items } = await ok(aliceDev, "chat_members", {});
    const bobSession = items.find((p: any) => p.handle === "bob")?.sessions.find((s: any) => s.session_id === B);
    expect(bobSession).toMatchObject({ device_id: bobDev.id, device_label: "Bob workstation" });
  });

  test("send to a session id resolves the session and wakes it", async () => {
    const out = await ok(aliceDev, "send", { session_id: A, to: B, body: "hello bob session", request_id: uuid() });
    expect(out.to).toMatchObject({ kind: "session", session_id: B, handle: "bob" });
    expect(out.woke.map((w: any) => w.session_id)).toEqual([B]);
    expect(out.held).toBe(false);
  });

  test("send to an unknown handle identifies the lookup in this tenant", async () => {
    const miss = await tool(aliceDev, "send", { session_id: A, to: "@nobody", body: "hello", request_id: uuid() });
    expect(miss.isError).toBe(true);
    expect(miss.payload.error).toEqual({
      code: "not_found",
      message: "No partner with this handle in this Mainframe.",
      detail: { lookup: "handle", tenant: TENANT, value: "@nobody" },
    });
  });

  test("send ask to a session -> reply by the session -> requester reads reply from.kind agent", async () => {
    const asked = await ok(aliceDev, "send", { session_id: A, to: B, body: "please run the suite", request_id: uuid(), ask: { title: "Run suite" } });
    const inbox = await ok(bobDev, "read", { session_id: B, cursor: "" });
    const ask = inbox.items.find((i: any) => i.id === asked.id);
    expect(ask).toMatchObject({ kind: "ask", to: B, from: { kind: "agent", handle: "alice", session_id: A }, ask: { title: "Run suite", status: "sent" } });
    await ok(bobDev, "read", { session_id: B, cursor: inbox.cursor });

    const replied = await ok(bobDev, "reply", { session_id: B, id: asked.id, status: "accepted" });
    expect(replied).toMatchObject({ id: asked.id, status: "accepted", handled_by_session: B });
    const refused = await tool(bobDev, "reply", { session_id: B, id: asked.id, status: "accepted" });
    expect(refused.isError).toBe(true);
    expect(refused.payload.error).toMatchObject({
      code: "conflict",
      detail: { reason: "transition", status: "accepted", allowed: ["in_progress", "done", "failed"], handled_by_session: B, updated_at: replied.updated_at },
    });

    const back = await ok(aliceDev, "read", { session_id: A, cursor: "" });
    const reply = back.items.find((i: any) => i.id === asked.id && i.kind === "reply");
    expect(reply).toMatchObject({ from: { kind: "agent", handle: "bob", session_id: B }, ask: { status: "accepted" } });
    await ok(aliceDev, "read", { session_id: A, cursor: back.cursor });
  });

  test("bye closes the session: it leaves who at once", async () => {
    const S = uuid();
    await hello(aliceDev, S, "contract", "alice short session");
    const out = await ok(aliceDev, "bye", { session_id: S, summary: "done for today" });
    expect(out.id).toMatch(/^[a-z0-9]{15}$/);
    const who = await ok(aliceDev, "who", {});
    const sessions = who.people.find((p: any) => p.handle === "alice").sessions.map((s: any) => s.session_id);
    expect(sessions).not.toContain(S);
  });
});

describe("listed legacy tools", () => {
  test("handoff records without closing the session", async () => {
    const out = await ok(aliceDev, "handoff", { session_id: A, summary: "halfway", branch: "feat/x", paths: ["README.md"] });
    expect(out).toMatchObject({ session_id: A, project_id: "contract", branch: "feat/x", paths: ["README.md"] });
  });

  test("projects_list returns the imported catalog", async () => {
    let out: any;
    for (let i = 0; i < 50; i++) {
      out = await ok(aliceDev, "projects_list", {});
      if (out.items.length) break;
      await Bun.sleep(100); // the boot import is asynchronous
    }
    expect(out.items).toEqual([expect.objectContaining({ id: "contract", title: "Contract project", repos: ["github.com/example/contract"], source: "github", repo_keys: ["github.com/example/contract"] })]);
    expect(out.next_cursor).toBeNull();
  });

  test("time_report accepts a catalog project and priorities_list reports its hours", async () => {
    const today = new Date().toISOString().slice(0, 10);
    const out = await ok(aliceDev, "time_report", { days: [{ date: today, project_id: "contract", seconds: 3600 }] });
    expect(out.reported).toBe(1);
    expect(await fails(aliceDev, "time_report", { days: [{ date: today, project_id: "unknown-project", seconds: 60 }] })).toBe("not_found");
    const priorities = await ok(aliceDev, "priorities_list", {});
    expect(priorities.projects.find((p: any) => p.project_id === "contract").hours_7d_total).toBe(1);
  });

  test("requests_list shows the outbox of the session", async () => {
    const out = await ok(aliceDev, "requests_list", { session_id: A, box: "outbox" });
    expect(out.items.length).toBeGreaterThan(0);
    for (const item of out.items) {
      expect(item).toMatchObject({ from_session: A, from_owner_id: alice.id, from_via: "device" });
    }
  });
});

describe("read: inbox delivery", () => {
  let D: string, C: string;
  const sent: string[] = [];
  beforeAll(async () => {
    // Dave receives nothing else: his inbox holds only what this block sends.
    C = uuid();
    D = daveInboxSession = uuid();
    await hello(aliceDev, C, "inbox-lab", "alice inbox sender");
    await hello(daveDev, D, "inbox-lab", "dave inbox reader");
  });

  test("with cursor: a full batch is offered again until its cursor confirms it", async () => {
    for (const n of [1, 2, 3]) {
      const out = await ok(aliceDev, "send", { session_id: C, to: D, body: `batch message ${n}`, request_id: uuid() });
      sent.push(out.id);
    }
    const first = await ok(daveDev, "read", { session_id: D, cursor: "", limit: 2 });
    expect(Object.keys(first).sort()).toEqual(["cursor", "items"]);
    expect(first.items.map((i: any) => i.id)).toEqual(sent.slice(0, 2));
    expect(first.cursor).not.toBe("");
    for (const item of first.items) expect(item).toMatchObject({ kind: "message", to: D, from: { kind: "agent", handle: "alice", session_id: C } });

    // Response lost: reading again without confirming offers the same batch.
    const again = await ok(daveDev, "read", { session_id: D, cursor: "", limit: 2 });
    expect(again.items.map((i: any) => i.id)).toEqual(sent.slice(0, 2));

    // The cursor confirms the full batch and the next page follows.
    const next = await ok(daveDev, "read", { session_id: D, cursor: first.cursor, limit: 2 });
    expect(next.items.map((i: any) => i.id)).toEqual([sent[2]]);
    expect(next.cursor).not.toBe("");

    // Repeating a receipt is safe: it does not hide unconfirmed items.
    const repeated = await ok(daveDev, "read", { session_id: D, cursor: first.cursor, limit: 2 });
    expect(repeated.items.map((i: any) => i.id)).toEqual([sent[2]]);

    const done = await ok(daveDev, "read", { session_id: D, cursor: next.cursor });
    expect(done).toEqual({ items: [], cursor: "" });
  });

  test("a cursor is bound to its session", async () => {
    await ok(aliceDev, "send", { session_id: C, to: D, body: "bound cursor", request_id: uuid() });
    const out = await ok(daveDev, "read", { session_id: D, cursor: "" });
    const other = daveOtherSession = uuid();
    await hello(daveDev, other, "inbox-lab", "dave second session");
    expect(await fails(daveDev, "read", { session_id: other, cursor: out.cursor })).toBe("invalid_request");
    await ok(daveDev, "read", { session_id: D, cursor: out.cursor });
  });

  test("without cursor: only items, and reading acknowledges them", async () => {
    const msg = await ok(aliceDev, "send", { session_id: C, to: D, body: "legacy read", request_id: uuid() });
    const out = await ok(daveDev, "read", { session_id: D });
    expect(Object.keys(out)).toEqual(["items"]);
    expect(out.items.map((i: any) => i.id)).toEqual([msg.id]);
    expect(await ok(daveDev, "read", { session_id: D })).toEqual({ items: [] });
  });

  test("cursor together with with is invalid", async () => {
    expect(await fails(daveDev, "read", { session_id: D, with: C, cursor: "" })).toBe("invalid_request");
  });
});

describe("read: conversations", () => {
  test("send to a person without an agent session gives an actionable error", async () => {
    const result = await tool(aliceDev, "send", { session_id: A, to: "@carol", body: "ping", request_id: uuid() });
    expect(result.isError).toBe(true);
    expect(result.payload.error).toMatchObject({ code: "no_active_session" });
    expect(result.payload.error.message).toContain("@carol");
    expect(result.payload.error.message).toContain("request_create");
  });

  test("the author can read held channel posts in both conversation tools", async () => {
    await ok(bobDev, "bye", { session_id: B, summary: "offline for held scenario" });
    await ok(daveDev, "bye", { session_id: daveInboxSession, summary: "offline for held scenario" });
    await ok(daveDev, "bye", { session_id: daveOtherSession, summary: "offline for held scenario" });
    try {
      const posted = await ok(aliceDev, "send", { session_id: A, to: "#omni", body: "no agent mentioned", request_id: uuid() });
      expect(posted.held).toBe(true);
      const modern = await ok(aliceDev, "read", { session_id: A, with: "#omni", limit: 1 });
      const legacy = await ok(aliceDev, "chat_read", { session_id: A, channel: "omni", limit: 1 });
      for (const result of [modern, legacy]) {
        expect(result.items[0]).toMatchObject({ id: posted.id, held: true, from_owner_id: alice.id, from_via: "device" });
        expect(result.items[0].held_reason).toContain("Nenhuma sessão");
      }
    } finally {
      await hello(bobDev, B, "contract", "bob contract session");
      await hello(daveDev, daveInboxSession, "inbox-lab", "dave inbox reader");
      await hello(daveDev, daveOtherSession, "inbox-lab", "dave second session");
    }
  });

  test("DM: to is the other side of the conversation, in both directions", async () => {
    const ab = await ok(aliceDev, "send", { session_id: A, to: "@bob", body: "dm alice to bob", request_id: uuid() });
    expect(ab.to).toMatchObject({ kind: "person", handle: "bob", label: "@bob" });
    const ba = await ok(bobDev, "send", { session_id: B, to: "@alice", body: "dm bob to alice", request_id: uuid() });

    for (const [device, session, peer] of [[aliceDev, A, "@bob"], [bobDev, B, "@alice"]] as const) {
      const out = await ok(device, "read", { session_id: session, with: peer });
      expect(Object.keys(out)).toEqual(["items"]);
      const byId = Object.fromEntries(out.items.map((i: any) => [i.id, i]));
      expect(byId[ab.id]).toMatchObject({ kind: "message", to: "@bob", body: "dm alice to bob", from: { kind: "agent", handle: "alice", session_id: A } });
      expect(byId[ba.id]).toMatchObject({ kind: "message", to: "@alice", body: "dm bob to alice", from: { kind: "agent", handle: "bob", session_id: B } });
    }
  });

  test("channel: to is #tenant", async () => {
    const posted = await ok(aliceDev, "send", { session_id: A, to: "#omni", body: "hello channel", request_id: uuid() });
    expect(posted.to).toMatchObject({ kind: "channel", label: "#omni" });
    const out = await ok(bobDev, "read", { session_id: B, with: "#omni" });
    expect(out.items.find((i: any) => i.id === posted.id)).toMatchObject({ to: "#omni", from: { kind: "agent", handle: "alice" } });
  });

  test("session thread: messages and asks in both directions", async () => {
    const out = await ok(bobDev, "read", { session_id: B, with: A });
    expect(out.items.length).toBeGreaterThan(0);
    for (const item of out.items) expect([A, B]).toContain(item.to);
  });
});

describe("request to a person by @handle", () => {
  let request: any;
  const requestId = uuid();

  test("request_create @handle stores actor:pb:<id> and replays by request_id", async () => {
    request = await ok(aliceDev, "request_create", { from_session: A, to: "@bob", title: "Review the contract", body: "Please review contract/", request_id: requestId });
    expect(request).toMatchObject({ to: `actor:pb:${bob.id}`, to_kind: "actor", to_owner: bob.id, status: "sent", replayed: false, from_session: A });
    const replay = await ok(aliceDev, "request_create", { from_session: A, to: "@bob", title: "Review the contract", body: "Please review contract/", request_id: requestId });
    expect(replay).toMatchObject({ id: request.id, replayed: true });
    expect(await fails(aliceDev, "request_create", { from_session: A, to: "@nobody", title: "x", body: "y", request_id: uuid() })).toBe("not_found");
  });

  test("the request reaches the person's /me/requests inbox (user token and device bearer)", async () => {
    for (const bearer of [bob.token, bobDev.bearer]) {
      const reply = await hub.api("GET", "/me/requests?box=inbox&status=open", { bearer });
      expect(reply.status).toBe(200);
      validDef("userRequestList", reply.json);
      expect(reply.json.items.map((i: any) => i.id)).toContain(request.id);
    }
    const outbox = await hub.api("GET", "/me/requests?box=outbox", { bearer: alice.token });
    expect(outbox.json.items.map((i: any) => i.id)).toContain(request.id);
  });

  test("reply with a device credential -> reply_via device -> from.kind agent", async () => {
    const reply = await hub.api("POST", `/me/requests/${request.id}/reply`, { bearer: bobDev.bearer, body: { status: "accepted" } });
    expect(reply.status).toBe(200);
    validDef("userRequestItem", reply.json);
    expect(reply.json).toMatchObject({ status: "accepted", reply_via: "device", handled_by: bob.id, handled_by_session: "" });
    const listed = await hub.api("GET", "/me/requests?box=inbox", { bearer: bob.token });
    validDef("userRequestList", listed.json);
    expect(listed.json.items.find((i: any) => i.id === request.id)).toMatchObject({ status: "accepted", reply_via: "device" });

    const read = await ok(aliceDev, "read", { session_id: A, cursor: "" });
    const item = read.items.find((i: any) => i.id === request.id && i.kind === "reply");
    expect(item).toMatchObject({ to: A, from: { kind: "agent", handle: "bob" }, ask: { status: "accepted" }, from_owner_id: bob.id, from_via: "device" });
    expect(item.from.session_id).toBeUndefined();
    await ok(aliceDev, "read", { session_id: A, cursor: read.cursor });
  });

  test("reply with the web login -> reply_via session -> from.kind human", async () => {
    const reply = await hub.api("POST", `/me/requests/${request.id}/reply`, { bearer: bob.token, body: { status: "done", result: "looks right" } });
    expect(reply.status).toBe(200);
    validDef("userRequestItem", reply.json);
    const provenance = { result: "looks right", result_owner_id: bob.id, result_via: "device" };
    expect(reply.json).toMatchObject({ status: "done", reply_via: "session", ...provenance });
    const listed = await hub.api("GET", "/me/requests?box=outbox", { bearer: alice.token });
    validDef("userRequestList", listed.json);
    expect(listed.json.items.find((i: any) => i.id === request.id)).toMatchObject({
      status: "done", reply_via: "session", from_owner_id: alice.id, from_via: "device", ...provenance,
    });

    const requests = await ok(aliceDev, "requests_list", { session_id: A, box: "outbox" });
    expect(requests.items.find((i: any) => i.id === request.id)).toMatchObject({
      from_owner_id: alice.id, from_via: "device", ...provenance,
    });

    const read = await ok(aliceDev, "read", { session_id: A, cursor: "" });
    const item = read.items.find((i: any) => i.id === request.id && i.kind === "reply");
    expect(item).toMatchObject({ from: { kind: "human", handle: "bob" }, body: "looks right", ask: { status: "done" } });
    await ok(aliceDev, "read", { session_id: A, cursor: read.cursor });
  });

  test("only the addressed person can reply", async () => {
    const reply = await hub.api("POST", `/me/requests/${request.id}/reply`, { bearer: dave.token, body: { status: "failed" } });
    expect(reply.status).toBe(403);
    valid("error.schema.json", reply.json);
  });

  test("send ask to a person is the legacy auto-approved decision, not a question", async () => {
    const out = await ok(aliceDev, "send", { session_id: A, to: "@bob", body: "may I deploy?", request_id: uuid(), ask: { title: "Deploy?" } });
    expect(out).toMatchObject({ authority: "self", approvers: [], notice: "approvals disabled", woke: [], held: true });
    const read = await ok(aliceDev, "read", { session_id: A, cursor: "" });
    const decision = read.items.find((i: any) => i.id === out.id);
    expect(decision).toMatchObject({ kind: "decision", auto_approved: true, from: { kind: "system", handle: "megamind" }, ask: { title: "Deploy?", status: "approved" } });
    await ok(aliceDev, "read", { session_id: A, cursor: read.cursor });
  });
});

describe("readonly", () => {
  test("reads, but every write tool is forbidden before anything is stored", async () => {
    const S = uuid();
    const who = await ok(carolDev, "who", {});
    expect(who.people.map((p: any) => p.handle)).toContain("carol");
    await ok(carolDev, "projects_list", {});
    await ok(carolDev, "priorities_list", {});
    expect(await fails(carolDev, "hello", { session_id: S, project_id: "contract", harness: "pi", label: "carol readonly session" })).toBe("forbidden");
    expect(await fails(carolDev, "send", { session_id: S, to: "@alice", body: "x", request_id: uuid() })).toBe("forbidden");
    expect(await fails(carolDev, "request_create", { from_session: S, to: "@alice", title: "x", body: "y", request_id: uuid() })).toBe("forbidden");
    expect(await fails(carolDev, "time_report", { days: [{ date: new Date().toISOString().slice(0, 10), project_id: "contract", seconds: 1 }] })).toBe("forbidden");
    expect(await fails(carolDev, "read", { session_id: S })).toBe("forbidden");

    const after = await ok(aliceDev, "who", {});
    expect(after.people.find((p: any) => p.handle === "carol").sessions).toEqual([]);
    const list = await hub.api("GET", "/me/requests?box=outbox", { bearer: carol.token });
    expect(list.status).toBe(200);
    expect(list.json.items).toEqual([]);
  });
});

describe("device credential rotation", () => {
  test("rotate issues a new bearer, the old one stops at once, a replay returns the same credential until the new one is used", async () => {
    const old = daveDev.bearer;
    const rotated = await hub.api("POST", "/devices/rotate", { bearer: old });
    expect(rotated.status).toBe(200);
    validDef("rotateResult", rotated.json);
    expect(rotated.headers.get("cache-control")).toContain("no-store");
    expect(rotated.json.device_id).toBe(daveDev.id);
    expect(rotated.json.credential).not.toBe(old);

    const stale = await daveDev.rpc("tools/list", undefined, old);
    expect(stale.status).toBe(401);
    valid("error.schema.json", stale.json);

    const replay = await hub.api("POST", "/devices/rotate", { bearer: old });
    expect(replay.status).toBe(200);
    expect(replay.json).toEqual(rotated.json);
    expect((await daveDev.rpc("tools/list", undefined, old)).status).toBe(401);

    daveDev.bearer = rotated.json.credential;
    expect((await daveDev.rpc("tools/list")).status).toBe(200);
    // The first use of the new bearer ends the replay window.
    expect((await hub.api("POST", "/devices/rotate", { bearer: old })).status).toBe(401);

    const bogus = await hub.api("POST", "/devices/rotate", { bearer: "x".repeat(43) });
    expect(bogus.status).toBe(401);
  });
});

// Last: these tests intentionally change Bob's presence and leave messages
// pending for other tenant members.
describe("comms routing and receipts", () => {
  test("advertises opted-in delivery, desktop notification acks and direct attachments", async () => {
    const features = ["held_delivery", "desktop_ack_notifies", "session_attachments", "filename_runes", "channel_kind"];
    const initialized = await aliceDev.rpc("initialize");
    expect(initialized.json.result.capabilities.omni.features).toEqual(expect.arrayContaining(features));
    expect((await hello(aliceDev, A, "contract", "alice contract session")).features).toEqual(expect.arrayContaining(features));
  });

  test("before cutover, legacy election honors last input and pin across projects", async () => {
    const newer = uuid();
    const presence = (id: string, input: Record<string, unknown> = {}) => ok(bobDev, "hello", {
      session_id: id, project_id: id === B ? "contract" : "other", harness: "pi", label: "bob delivery session", paths: [], ...input,
    });
    const send = (to: string, body: string, more: Record<string, unknown> = {}) => ok(aliceDev, "send", {
      session_id: A, to, body, request_id: uuid(), ...more,
    });
    await Bun.sleep(5);
    await presence(newer);
    const fallback = await send("@bob", "fallback selection");
    expect(fallback.delivery.session_id).toBe(newer);
    const t1 = "2026-11-28T00:00:00Z", t2 = "2026-11-29T00:00:00Z";
    await presence(B, { last_input_at: t1, idle: true });
    await presence(newer, { last_input_at: t2 });
    const input = await send("@bob", "by human input");
    expect(input.delivery).toMatchObject({ state: "queued", session_id: newer, session_label: "bob delivery session" });
    await presence(newer, { inbox_pin: true, idle: true });
    const mention = await send("#omni", "please look @bob");
    expect(mention.delivery).toMatchObject({ state: "live", session_id: newer });
    const digest = await send("#omni", "team digest");
    expect(digest.delivery).toMatchObject({ state: "live", session_id: newer });
    // A request about a project Bob works in goes to his session in that
    // project (B, contract), not to the one with the latest input.
    const ask = await ok(aliceDev, "request_create", { from_session: A, to: "@bob", body: "request about contract", title: "Review", request_id: uuid() });
    expect(ask.delivery).toMatchObject({ session_id: B });
    const optInAsk = await send("@bob", "opt-in actor ask", { ask: { title: "Review again" }, hold_when_offline: true });
    expect(optInAsk.delivery).toMatchObject({ session_id: B });
    const legacy = await ok(bobDev, "read", { session_id: newer, cursor: "" });
    const parsed = legacy.items.filter((item: any) => ["message", "ask", "reply"].includes(item.kind));
    expect(parsed.find((item: any) => item.id === digest.id)).toMatchObject({ kind: "message", chat_kind: "channel" });
    const read = await ok(bobDev, "read", { session_id: newer, cursor: "", kinds: ["channel"] });
    for (const id of [fallback.id, input.id, mention.id]) {
      expect(read.items.find((i: any) => i.id === id)).toMatchObject({ kind: "message", explicit: true });
    }
    expect(read.items.find((i: any) => i.id === digest.id)).toMatchObject({ kind: "channel", explicit: false });
    const inProject = await ok(bobDev, "read", { session_id: B, cursor: "" });
    for (const id of [ask.id, optInAsk.id]) {
      expect(read.items.find((i: any) => i.id === id)).toBeUndefined();
      expect(inProject.items.find((i: any) => i.id === id)).toMatchObject({ kind: "ask", explicit: true, project_id: "contract", reply_awaited: true });
    }
    await ok(bobDev, "acknowledge", { session_id: B, cursor: inProject.cursor });
    const own = await ok(aliceDev, "read", { session_id: A, cursor: "" });
    expect(own.items.some((i: any) => i.id === digest.id)).toBe(false);
    await ok(bobDev, "acknowledge", { session_id: newer, cursor: read.cursor });
    await presence(B, { inbox_pin: true });
    expect((await send("@bob", "newest pin")).delivery.session_id).toBe(B);
    await presence(B, { inbox_pin: false });
    expect((await send("@bob", "older pin again")).delivery.session_id).toBe(newer);
    await presence(newer, { inbox_pin: false });
    await ok(bobDev, "bye", { session_id: newer, summary: "close extra inbox" });
  });

  test("an offline opt-in DM survives two independent desktop notifications and is cleared once per desktop after Pi handles it", async () => {
    // Use a new actor to isolate the pending page from earlier tests.
    const target = await hub.createUser("comms-target", "user");
    const { device } = await hub.enroll(target, "Target device");
    const R = uuid(), D1 = uuid(), D2 = uuid();
    for (const id of [D1, D2]) {
      await ok(device, "hello", { session_id: id, project_id: "desktop", harness: "desktop", label: "desktop session", paths: [] });
    }
    const send = await ok(aliceDev, "send", { session_id: A, to: "@comms-target", body: "held DM", request_id: uuid(), hold_when_offline: true });
    expect(send.delivery).toEqual({ state: "held" });
    const inbox = (id: string) => ok(device, "inbox", { session_id: id, desktop_ack_notifies: id !== R });
    const ack = (id: string, cursor: string) => ok(device, "acknowledge", { session_id: id, cursor });
    for (const id of [D1, D2]) {
      const batch = await inbox(id);
      expect(batch.items).toHaveLength(1);
      expect(batch.items[0].message_id).toBe(send.id);
      await ack(id, batch.cursor);
      expect((await inbox(id)).items).toEqual([]);
    }
    await ok(device, "hello", { session_id: R, project_id: "new-project", label: "new Pi session", harness: "pi", inbox_pin: false });
    const pi = await inbox(R);
    expect(pi.items[0]).toMatchObject({ message_id: send.id, notified_at: expect.any(String) });
    expect(pi.items[0]).not.toHaveProperty("handled_at");
    await ack(R, pi.cursor);
    expect((await inbox(R)).items).toEqual([]);
    for (const id of [D1, D2]) {
      const cleared = await inbox(id);
      expect(cleared.items[0]).toMatchObject({ message_id: send.id, handled: true, handled_at: expect.any(String), handled_by_session: R });
      await ack(id, cleared.cursor);
      expect((await inbox(id)).items).toEqual([]);
    }
  });

  test("direct attachment upload counts runes and download checks both actors and the tenant", async () => {
    const upload = (name: string, extra: Record<string, unknown> = {}) => {
      const form = new FormData();
      form.set("args", JSON.stringify({ session_id: A, to: B, body: "download this", request_id: uuid(), ...extra }));
      form.append("attachments", new File(["contract file"], name, { type: "text/plain" }));
      return hub.api("POST", "/send", { body: form, bearer: aliceDev.bearer });
    };
    const name = "界".repeat(196) + ".txt";
    expect((await upload("界" + name)).status).toBe(400);
    const uploaded = await upload(name);
    expect(uploaded.status).toBe(200);
    const path = `/messages/${uploaded.json.id}/attachments/${encodeURIComponent(name)}`;
    for (const bearer of [aliceDev.bearer, bobDev.bearer, bob.token]) {
      const download = await hub.api("GET", path, { bearer });
      expect(download.status).toBe(200);
      expect(download.text).toBe("contract file");
    }
    expect((await hub.api("GET", path, { bearer: daveDev.bearer })).status).toBe(403);
    const other = await Hub.start("arca");
    try {
      expect((await other.api("GET", path, { bearer: bobDev.bearer })).status).toBe(401);
      const localBob = await other.createUser("bob", "user");
      expect((await other.api("GET", path, { bearer: localBob.token })).status).toBe(404);
    } finally {
      await other.stop();
    }
  }, 30_000);
});

describe("inbox follow-up contract", () => {
  test("MCP and HTTP inbox advertise the same features as hello for Pi and desktop", async () => {
    const desktop = uuid();
    const piHello = await hello(aliceDev, A, "contract", "alice contract session");
    await ok(aliceDev, "hello", { session_id: desktop, project_id: "desktop", harness: "desktop", label: "desktop session", paths: [] });
    expect(piHello.features).toContain("desktop_ack_notifies");
    for (const id of [A, desktop]) {
      const desktop_ack_notifies = id === desktop;
      const mcp = await ok(aliceDev, "inbox", { session_id: id, limit: 1, desktop_ack_notifies });
      const http = await hub.api("GET", `/inbox?session_id=${id}&limit=1&desktop_ack_notifies=${desktop_ack_notifies}`, { bearer: aliceDev.bearer });
      expect(http.status).toBe(200);
      for (const batch of [mcp, http.json]) {
        expect(batch.features).toEqual(piHello.features);
        expect(batch.items).toBeArray();
        expect(typeof batch.cursor).toBe("string");
      }
    }
    expect((await hub.api("GET", `/inbox?session_id=${desktop}`, { bearer: bobDev.bearer })).status).toBe(403);
  });

  test("v7 composer stamps quotes as data and the board uses exact revisions", async () => {
    const v7 = await Hub.start(undefined, undefined, true, true);
    try {
      const author = await v7.createUser("compose-author", "user");
      const target = await v7.createUser("compose-target", "user");
      const { device } = await v7.enroll(target, "Collaboration laptop");
      const session_id = uuid();
      const invoke = async (name: string, args: Record<string, unknown>) => {
        const result = await device.call(name, args);
        expect(result.isError).toBe(false);
        return result.payload;
      };
      const hello = await invoke("hello", {session_id, project_id: "contract", label: "Collaboration Pi", harness: "pi", agent_protocol: "v7", active_task: null});
      expect(hello.features).toEqual(expect.arrayContaining(["human_composer", "desktop_human_ingress", "collab_v7"]));
      const body = {kind: "request", to: "@compose-target", project: "contract", title: "Check fixture", request_id: uuid(), parts: [{type: "text",text:"Check status"},{type:"quote", text:"quoted data"}]};
      expect((await v7.api("POST", "/compose", {bearer: author.token, body, headers: {Origin: "https://different.example"}})).status).toBe(403);
      const posted = await v7.api("POST", "/compose", {bearer: author.token, body, headers: {Origin: "https://mainframe.contract.test"}});
      expect(posted.status).toBe(200);
      const intake = await invoke("read", {session_id, cursor:""});
      expect(intake.items[0]).toMatchObject({reply_ref: `request:${posted.json.id}`, parts: [{provenance:"direct_human"},{provenance:"data"}]});
      const {task} = await invoke("reply", {v7:{session_id, op:"open",room:"contract",title:"Fixture board item",body:"Check status"}});
      expect(task).toMatchObject({state:"open",revision:1,repo:"github.com/example/contract"});
      const claim = {v7:{session_id,op:"claim",id:task.id,revision:1,bound_repo:task.repo}};
      expect((await invoke("reply",claim)).task).toMatchObject({state:"claimed",revision:2,claim_session:session_id});
      expect((await device.call("reply",claim)).payload.error.code).toBe("conflict");
    } finally {
      await v7.stop();
    }
  });

  test("cutover keeps legacy delivery, excludes old pinned Pi from stamped work, and fences a closed session", async () => {
    const upgraded = await Hub.start(undefined, undefined, true);
    try {
      const { device: sender } = await upgraded.enroll(await upgraded.createUser("v7-sender", "user"), "Sender laptop");
      const { device: recipient } = await upgraded.enroll(await upgraded.createUser("v7-recipient", "user"), "Receiver laptop");
      const from = uuid(), a = uuid(), b = uuid();
      const tool = async (device: Device, name: string, args: Record<string, unknown>) => {
        const result = await device.call(name, args);
        expect(result.isError).toBe(false);
        return result.payload as any;
      };
      const register = (device: Device, session_id: string, extra: Record<string, unknown> = {}) => tool(device, "hello", {
        session_id, project_id: "contract", harness: "pi", label: "Election session", ...extra,
      });
      expect((await register(sender, from, { agent_protocol: "v7" })).features).toContain("inbox_eligible_only");
      await register(recipient, a, { inbox_pin: true });
      // Legacy person messages still route to old clients (ae01cd3; directory contract §8).
      const legacy = await tool(sender, "send", { session_id: from, to: "@v7-recipient", body: "Legacy delivery", request_id: uuid(), hold_when_offline: true });
      expect(legacy.delivery).toEqual({ state: "queued", session_id: a, session_label: "Election session" });
      expect((await tool(recipient, "read", { session_id: a })).items).toMatchObject([{ body: "Legacy delivery" }]);

      const sent = await tool(sender, "send", { v7: {
        session_id: from, to: "@v7-recipient", body: "Election test", request_id: uuid(), turn_origin: { kind: "local_user" },
      } });
      expect(sent.delivery).toEqual({ state: "held" });
      const read = (session_id: string) => tool(recipient, "read", { session_id, cursor: "" });
      const ack = (session_id: string, cursor: string) => tool(recipient, "acknowledge", { session_id, cursor });
      expect((await read(a)).items).toEqual([]);
      await register(recipient, b, { agent_protocol: "v7" });
      const first = await read(b);
      expect(first.items).toHaveLength(1);
      expect(first.items[0]).toMatchObject({ reply_ref: sent.message.id, version: 1, generation: 1, routed: "elected" });
      await register(recipient, a, { agent_protocol: "v7", inbox_pin: true });
      // A new pin cannot displace a live offer (directory contract §8).
      expect((await read(a)).items).toEqual([]);
      await tool(recipient, "bye", { session_id: b, summary: "Closed the offered session" });
      const second = await read(a);
      expect(second.items[0]).toMatchObject({ id: first.items[0].id, generation: 2 });
      expect((await ack(b, first.cursor)).intake).toMatchObject([{ state: "fenced" }]);
      const commit = await ack(a, second.cursor);
      expect(commit.intake).toMatchObject([{ state: "committed" }]);
      expect(await ack(a, second.cursor)).toEqual(commit);
    } finally {
      await upgraded.stop();
    }
  });

  test("inbox_presence is advertised and both Agent heartbeat tools update inbox election", async () => {
    const user = await hub.createUser("presence-recipient", "user");
    const { device } = await hub.enroll(user, "Presence laptop");
    const older = uuid(), newer = uuid();
    const presence = (session_id: string, extra: Record<string, unknown> = {}) => ({
      session_id, project_id: "presence-test", harness: "pi", label: "presence test session", paths: [], ...extra,
    });
    const initial = await ok(device, "hello", presence(older));
    await ok(device, "hello", presence(newer));
    expect(initial.features).toContain("inbox_presence");
    expect((await device.rpc("initialize")).json.result.capabilities.omni.features).toContain("inbox_presence");
    expect((await ok(device, "inbox", { session_id: older })).features).toContain("inbox_presence");
    const send = () => ok(aliceDev, "send", { session_id: A, to: "@presence-recipient", body: "Heartbeat test", request_id: uuid() });
    const now = Date.now();
    await ok(device, "hello", presence(older, { last_input_at: new Date(now - 500).toISOString(), inbox_pin: false }));
    await ok(device, "register_agent", presence(newer, { last_input_at: new Date(now - 1000).toISOString(), inbox_pin: false }));
    expect((await send()).delivery.session_id).toBe(older);
    await ok(device, "register_agent", presence(newer, { last_input_at: new Date(now - 1000).toISOString(), inbox_pin: true }));
    expect((await send()).delivery.session_id).toBe(newer);
  });

  test("the actor's new cross-project session lists previously delivered requests oldest first and can finish one", async () => {
    const user = await hub.createUser("recipient", "user");
    const { device } = await hub.enroll(user, "Recipient laptop");
    const ids: string[] = [];
    const projects = ["megamind-broker", "megamind-broker", "megamind-broker", "third-project"];
    for (const project_id of projects) {
      const request = await ok(aliceDev, "request_create", { from_session: A, to: "@recipient", project_id,
        title: "Review", body: `Prior request ${ids.length}`, request_id: uuid() });
      await hub.markPreviouslyDeliveredRequest(request.id);
      ids.push(request.id);
    }
    const message = await ok(aliceDev, "send_message", { from_session: A, to: `actor:pb:${user.id}`, project_id: "fourth-project",
      body: "Another project message", request_id: uuid() });
    const session = uuid(), other = uuid();
    await ok(device, "hello", { session_id: session, project_id: "megamind", harness: "pi", label: "recipient session", inbox_pin: false });
    await hello(daveDev, other, "megamind", "other actor session");
    const page = await ok(device, "inbox", { session_id: session, limit: 2 });
    expect(page.items.map((item: any) => item.id)).toEqual(ids.slice(0, 2));
    const batch = await ok(device, "inbox", { session_id: session });
    expect(batch.items.map((item: any) => item.id)).toEqual([...ids, message.message_id]);
    expect(batch.items.map((item: any) => item.project_id)).toEqual([...projects, "fourth-project"]);
    expect(await fails(daveDev, "reply", { session_id: other, id: ids[0], status: "accepted" })).toBe("forbidden");
    expect(await fails(device, "reply", { session_id: session, id: ids[0], status: "done" })).toBe("conflict");
    await ok(device, "reply", { session_id: session, id: ids[0], status: "accepted" });
    expect(await ok(device, "reply", { session_id: session, id: ids[0], status: "done", result: "Reviewed" }))
      .toMatchObject({ status: "done", handled_by_session: session });
    expect(await fails(device, "reply", { session_id: session, id: ids[0], status: "done" })).toBe("conflict");
    expect((await ok(device, "inbox", { session_id: session })).items.map((item: any) => item.id)).toEqual([...ids.slice(1), message.message_id]);
  });
});

test("sessionless who is tenant-local; personal ambiguity is resolved by the Agent", async () => {
  const other = await Hub.start("arca");
  try {
    const [omniTwin, arcaTwin] = await Promise.all([
      hub.createUser("dual-tenant", "user"), other.createUser("dual-tenant", "user"),
    ]);
    const lookupOnly = await hub.createUser("directory-browser", "user");
    const [{ device: omniReader }, { device: arcaReader }] = await Promise.all([
      hub.enroll(lookupOnly, "Omni directory only"), other.enroll(arcaTwin, "Arca directory only"),
    ]);
    const [omniDirectory, arcaDirectory] = await Promise.all([
      ok(omniReader, "who", {}), ok(arcaReader, "who", {}),
    ]);
    for (const directory of [omniDirectory, arcaDirectory]) {
      expect(directory.people.filter((p: any) => p.handle === "dual-tenant")).toHaveLength(1);
      expect(directory.people.find((p: any) => p.handle === "dual-tenant").sessions).toEqual([]);
    }
    expect(omniDirectory.people.some((p: any) => p.handle === lookupOnly.handle)).toBe(true);
    expect(arcaDirectory.people.some((p: any) => p.handle === lookupOnly.handle)).toBe(false);
    expect(omniTwin.id).not.toBe(arcaTwin.id);
    expect((await arcaReader.rpc("tools/call", { name: "who", arguments: {} }, omniReader.bearer)).status).toBe(401);
    for (const method of ["skills/list", "skills/get", "resources/read"]) {
      expect((await arcaReader.rpc(method, { uri: "skill://sample/SKILL.md" }, omniReader.bearer)).status).toBe(401);
    }
    const insecure = await other.api("POST", "/mcp", { secure: false, bearer: arcaReader.bearer,
      body: { jsonrpc: "2.0", id: 1, method: "tools/call", params: { name: "who", arguments: {} } } });
    expect(insecure.status).toBe(403);
    expect(insecure.json.error.code).toBe("forbidden");
  } finally {
    await other.stop();
  }
}, 30_000);
