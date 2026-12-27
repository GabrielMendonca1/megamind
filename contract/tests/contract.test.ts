// Contract tests against the real hub binary (see hub.ts): the MCP tool
// catalog (contract/mcp-tools.json) as a hub serves it, plus the HTTP parts
// clients rely on. Tests share one server and run in order.

import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { Device, Hub, type User } from "./hub";
import { SchemaRegistry } from "./validator";

const root = join(import.meta.dir, "..");
const schemas = new SchemaRegistry(join(root, "schema"));
const manifest = JSON.parse(readFileSync(join(root, "manifest.json"), "utf8"));
const catalog = JSON.parse(readFileSync(join(root, "mcp-tools.json"), "utf8"));
// The hub subset: what serves company, without the props only mm lists.
const company = catalog.tools
  .filter((t: any) => t.serves.includes("company"))
  .map((t: any) => {
    const schema = structuredClone(t.inputSchema);
    for (const p of t.mm_props ?? []) delete schema.properties[p];
    return { ...t, inputSchema: schema };
  });
const byName = (name: string) => company.find((t: any) => t.name === name);

let hub: Hub;
let alice: User, bob: User, carol: User, dave: User;
let aliceDev: Device, bobDev: Device, carolDev: Device, daveDev: Device;
let A: string, B: string; // alice and bob sessions in project "contract"

const uuid = () => crypto.randomUUID();

function valid(schema: string, value: unknown) {
  const errors = schemas.validate(schema, value);
  if (errors.length) throw new Error(`${schema}: ${errors.slice(0, 5).join("; ")}\n${JSON.stringify(value).slice(0, 1500)}`);
}

function validDef(def: string, value: unknown) {
  const errors = schemas.validateRef("http.schema.json", def, value);
  if (errors.length) throw new Error(`http#${def}: ${errors.slice(0, 5).join("; ")}\n${JSON.stringify(value).slice(0, 1500)}`);
}

// ok calls one catalog tool as session (in _meta) and returns its payload.
async function ok(device: Device, name: string, args: Record<string, unknown>, session?: string) {
  const result = await device.call(name, args, session);
  expect(result.status).toBe(200);
  if (result.isError) throw new Error(`${name} failed: ${JSON.stringify(result.payload)}`);
  return result.payload;
}

async function fails(device: Device, name: string, args: Record<string, unknown>, session?: string) {
  const result = await device.call(name, args, session);
  expect(result.status).toBe(200);
  expect(result.isError).toBe(true);
  valid("error.schema.json", result.payload);
  return result.payload.error;
}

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
    const dir = join(hub.data, "skills", "sample");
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

  test("initialize answers the requested revision with instructions for the listed tools", async () => {
    const reply = await aliceDev.rpc("initialize", { protocolVersion: manifest.protocolVersion, capabilities: {}, clientInfo: { name: "contract", version: "1" } });
    expect(reply.status).toBe(200);
    expect(reply.json.result.protocolVersion).toBe(manifest.protocolVersion);
    expect(reply.json.result.capabilities.omni.session_device).toBe(true);
    const instructions: string = reply.json.result.instructions;
    expect(instructions.length).toBeLessThan(600);
    expect(instructions).toContain("never pass session ids");
  });
});

describe("catalog", () => {
  test("tools/list is the company subset of mcp-tools.json: same names, schemas and annotations", async () => {
    const listed = (await aliceDev.rpc("tools/list", {})).json.result.tools;
    // A device is never offered the tools of the personal agents (features attach and customers).
    const visible = company.filter((t: any) => !["spaces", "attach", "customers"].includes(t.feature));
    expect(listed.map((t: any) => t.name)).toEqual(visible.map((t: any) => t.name));
    for (const tool of listed) {
      const want = byName(tool.name);
      const properties = Object.fromEntries(Object.entries(want.inputSchema.properties).filter(([k]) => !(want.attach_props ?? []).includes(k)));
      expect(tool).toEqual({ name: want.name, description: want.description, inputSchema: { ...want.inputSchema, properties }, annotations: want.annotations });
      expect(tool.description.length).toBeLessThan(250);
      expect(tool.inputSchema.additionalProperties).toBe(false);
      expect(Object.keys(tool.inputSchema.properties)).not.toContain("session_id");
    }
    expect(JSON.stringify(listed).length / 4).toBeLessThan(6000);
  });

  test("a readonly member lists the read tools only, and a write is refused before anything is stored", async () => {
    const listed = (await carolDev.rpc("tools/list", {})).json.result.tools;
    expect(listed.every((t: any) => t.annotations.readOnlyHint)).toBe(true);
    expect(listed.map((t: any) => t.name)).toContain("get_status");
    const refused = await fails(carolDev, "send_message", { to: "@alice", body: "hi" });
    expect(refused.code).toBe("forbidden");
    const hello = await carolDev.call("hello", { session_id: uuid(), project_id: "contract", harness: "pi", label: "carol readonly session" });
    expect(hello.isError).toBe(true);
    expect(hello.payload.error.code).toBe("forbidden");
  });

  test("unknown arguments and wrong types fail naming the key", async () => {
    for (const tool of company.filter((t: any) => !["spaces", "attach", "customers"].includes(t.feature))) {
      const e = await fails(aliceDev, tool.name, { bogus_key: 1 }, A);
      expect(e).toMatchObject({ code: "invalid_request", field: "bogus_key" });
      const s = await fails(aliceDev, tool.name, { session_id: A }, A);
      expect(s.field).toBe("session_id");
    }
    expect(await fails(aliceDev, "read_inbox", { wait_s: 51 }, A)).toMatchObject({ field: "wait_s" });
    expect(await fails(aliceDev, "reply_request", { id: "abcdefghijklmno", status: "finished" }, A)).toMatchObject({ field: "status" });
  });

  test("old names are served by the alias table, never listed, and counted in /api/health", async () => {
    const before = (await hub.api("GET", "/health")).json.mcp_aliases.names.who.hits;
    const who = await aliceDev.call("who", { session_id: A });
    expect(who.isError).toBe(false);
    expect(Array.isArray(who.payload.people)).toBe(true);
    const health = (await hub.api("GET", "/health")).json.mcp_aliases;
    expect(health.names.who.hits).toBe(before + 1);
    for (const name of manifest.aliases) expect(health.names[name]).toBeDefined();
    const listed = (await aliceDev.rpc("tools/list", {})).json.result.tools.map((t: any) => t.name);
    for (const name of manifest.aliases) expect(listed).not.toContain(name);
    const unknown = await aliceDev.rpc("tools/call", { name: "local_send", arguments: {} });
    expect(unknown.json.error.data.code).toBe("unknown_tool");
  });
});

describe("messaging", () => {
  test("send_message reaches a session; read_inbox's cursor marks that page delivered", async () => {
    const sent = await ok(aliceDev, "send_message", { to: B, body: "contract ping" }, A);
    expect(typeof sent.id).toBe("string");
    const page = await ok(bobDev, "read_inbox", {}, B);
    expect(page.items.map((i: any) => i.body)).toContain("contract ping");
    const next = await ok(bobDev, "read_inbox", { cursor: page.cursor }, B);
    expect(next.items.map((i: any) => i.id)).not.toContain(sent.id);
    expect(next.acknowledged).toBeDefined();
  });

  test("an ask is answered in one call (sent -> done) and wait_for sees the answer", async () => {
    const ask = await ok(aliceDev, "delegate_task", { to: B, title: "Sum", body: "2+2?" }, A);
    const id = ask.id;
    expect((await fails(bobDev, "reply_request", { id, status: "done" }, B)).code).toBe("conflict");
    const done = await ok(bobDev, "reply_request", { id, status: "done", result: "4" }, B);
    expect(done.status).toBe("done");
    const waited = await ok(aliceDev, "wait_for", { ids: [id], timeout_s: 0 }, A);
    expect(waited.ready.map((r: any) => r.id)).toContain(id);
  });

  test("delegate_task to @handle reaches the person's /me/requests inbox", async () => {
    const created = await ok(aliceDev, "delegate_task", { to: "@dave", title: "Review", body: "Please review" }, A);
    const inbox = await hub.api("GET", "/me/requests?box=inbox", { bearer: dave.token });
    expect(inbox.status).toBe(200);
    expect(inbox.json.items.map((i: any) => i.id)).toContain(created.id);
  });
});

describe("board", () => {
  test("claim_area, post_note, read_board and release_area", async () => {
    const claim = await ok(aliceDev, "claim_area", { task: "login", areas: ["server/auth/"], project: "contract" }, A);
    expect(claim.claims.length).toBeGreaterThan(0);
    await ok(aliceDev, "post_note", { kind: "decision", text: "Use postgres", task: "login", project: "contract" }, A);
    const board = await ok(bobDev, "read_board", { project: "contract" }, B);
    expect(JSON.stringify(board)).toContain("Use postgres");
    const released = await ok(aliceDev, "release_area", { task: "login", done: true, note: "shipped", project: "contract" }, A);
    expect(released.released).toBeGreaterThan(0);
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
