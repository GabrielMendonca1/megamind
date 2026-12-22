import { afterAll, beforeAll, expect, test } from "bun:test";
import { createHash, randomUUID as uuid } from "node:crypto";
import { Device, Hub, type User } from "./hub";

let hub: Hub, owner: User, pi: Device, duet: Device, other: Device, clientId: string;
const target = uuid(), connector = uuid(), desktop = uuid(), foreign = uuid();
const callback = "https://claude.ai/api/mcp/auth_callback";
const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk";
const grantPath = "/me/operator-grants";
let authorize: string;
const form = (body: Record<string,string>) => new URLSearchParams(body);
const approve = (bearer: string, scopes: string) => hub.api("POST", authorize, { bearer, body: form({ action: "approve", operator_scopes: scopes }) });
const ok = async (device: Device, name: string, args: Record<string,unknown>, session?: string) => {
  const reply = await device.call(name, args, session);
  expect(reply.isError).toBe(false);
  return reply.payload;
};
const failure = async (device: Device, name: string, args: Record<string,unknown>, code: string, session?: string) => {
  const reply = await device.call(name, args, session);
  expect(reply.isError).toBe(true);
  expect(reply.payload.error.code).toBe(code);
};
const hello = (device: Device, session_id: string, harness = "pi", extra = {}) => ok(device,"hello",{ session_id, harness, project_id: "contract", label: `${harness} session`, ...extra });
const open = { harness: "pi", cwd: "/contract/repo" };
const status = async (command_id: string) => {
  const out = await ok(duet,"wait_for",{ids:[command_id],timeout_s:0},connector);
  return out.ready?.find((i:any) => i.id === command_id) ?? {status:"queued"};
};

beforeAll(async () => {
  hub = await Hub.start();
  owner = await hub.createUser("operator-owner","user");
  const partner = await hub.createUser("operator-partner","user");
  pi = (await hub.enroll(owner,"Owner device")).device;
  other = (await hub.enroll(partner,"Other device")).device;
  const reg = await hub.api("POST","/oauth/register",{body:{client_name:"Duet",redirect_uris:[callback]}});
  expect(reg.status).toBe(201);
  clientId = reg.json.client_id;
  authorize = "/oauth/authorize?" + new URLSearchParams({ client_id: clientId, redirect_uri: callback, response_type: "code", state: "operator-contract", code_challenge_method: "S256", code_challenge: createHash("sha256").update(verifier).digest("base64url"), scope:"megamind open close speak read attach" });
  const ordinary = await approve(owner.token, "");
  expect(ordinary.status).toBe(303);
  const code = new URL(ordinary.headers.get("location")!).searchParams.get("code")!;
  const tokens = await hub.api("POST","/oauth/token",{body:form({grant_type:"authorization_code",client_id:clientId,redirect_uri:callback,code,code_verifier:verifier})});
  expect(tokens.status).toBe(200);
  duet = new Device(hub,owner,"oauth",tokens.json.access_token);
  await hello(duet,connector);
  await hello(pi,desktop,"desktop");
  await hello(pi,target,"pi",{inbox_pin:true});
  await hello(other,foreign);
},30_000);
afterAll(async () => { await hub?.stop(); });

test("operator grants are unchecked by default and only human consent creates them; Pi can revoke", async () => {
  expect((await hub.api("GET",grantPath,{bearer:pi.bearer})).json.items).toEqual([]);
  expect((await hub.api("GET",authorize,{bearer:owner.token})).text.match(/type="checkbox"/g)).toHaveLength(5);
  expect((await approve(pi.bearer,"open")).status).toBe(401);
  expect((await approve(duet.bearer,"open")).status).toBe(401);
  expect([404,405]).toContain((await hub.api("POST",grantPath,{bearer:pi.bearer,body:{oauth_client_id:clientId,scopes:["open"]}})).status);
  await failure(duet,"start_session",open,"scope_missing",connector);
  const tools = async () => (await duet.rpc("tools/list")).json.result.tools.map((t:any) => t.name);
  expect(await tools()).not.toContain("start_session");
  expect((await approve(owner.token,"open")).status).toBe(303);
  expect(await tools()).toContain("start_session");
  expect(await tools()).not.toContain("stop_session");
  const [grant] = (await hub.api("GET",grantPath,{bearer:pi.bearer})).json.items;
  expect(grant).toMatchObject({ oauth_client_id:clientId, created_via:"consent", scopes:["open"] });
  expect((await hub.api("DELETE",`${grantPath}/${grant.id}`,{bearer:other.bearer})).status).toBe(404);
  expect((await hub.api("DELETE",`${grantPath}/${grant.id}`,{bearer:pi.bearer})).status).toBe(204);
  await failure(duet,"start_session",open,"scope_missing",connector);
  expect((await approve(owner.token,"open")).status).toBe(303);
  await hub.expireOperatorGrant(grant.id);
  await failure(duet,"start_session",open,"scope_missing",connector);
  expect((await approve(owner.token,"open close speak read attach")).status).toBe(303);
  expect(await tools()).toEqual(expect.arrayContaining(["start_session","steer_session","stop_session"]));
});

test("commands are owner and device bound; transcript and close reach the session as control items", async () => {
  await failure(duet,"stop_session",{session:foreign},"not_your_session",connector);
  await failure(duet,"read_session",{session:foreign,view:"transcript"},"not_your_session",connector);
  const launched = uuid();
  await hello(pi,launched,"pi");
  expect((await hub.api("GET","/device/commands",{bearer:other.bearer})).json.items).toEqual([]);
  // read_session waits for the session's answer: the session reads the
  // control item and answers while the call is held.
  const read = ok(duet,"read_session",{session:launched,view:"transcript"},connector);
  let batch:any;
  for (let i = 0; i < 50 && !batch?.items?.length; i++) {
    batch = await ok(pi,"read_inbox",{},launched);
    if (!batch.items.length) await Bun.sleep(100);
  }
  const readId = batch.items[0].id;
  expect(batch.items).toEqual([{kind:"control",action:"transcript",id:readId,command_id:readId,limit:20,from_via:"oauth",from_owner_id:owner.id,from_self:true}]);
  await ok(pi,"read_inbox",{cursor:batch.cursor},launched);
  const transcript = [{role:"assistant",at:new Date().toISOString(),text:"not in audit"}];
  await ok(pi,"command_result",{session_id:launched,command_id:readId,ok:true,transcript});
  expect((await read).items).toEqual([{role:"assistant",at:transcript[0].at,text:"not in audit"}]);
  const {command_id:closeId} = await ok(duet,"stop_session",{session:launched},connector);
  expect((await ok(pi,"read_inbox",{},launched)).items).toContainEqual({kind:"control",action:"close",id:closeId,command_id:closeId,from_via:"oauth",from_owner_id:owner.id,from_self:true});
  // A repeated stop is idempotent: the session is already closing.
  expect(await ok(duet,"stop_session",{session:launched},connector)).toMatchObject({closed:true,already:true});
  await ok(pi,"command_result",{command_id:closeId,ok:true});
  const audit = (await hub.api("GET","/me/operator-audit?limit=100",{bearer:pi.bearer})).json.items;
  expect(audit).toContainEqual(expect.objectContaining({action:"stop_session",ok:false,error_code:"not_your_session"}));
  expect(JSON.stringify(audit)).not.toContain("not in audit");
}, 30_000);

test("start_session queues a worktree and links the opened session back to the caller", async () => {
  await hello(pi, desktop, "desktop", {features:["operator_open_project", "operator_open_worktree", "operator_open_origin"], mapped_projects:["contract"]});
  const args = {project:"contract", prompt:"Review login"};
  await failure(pi, "start_session", {...args, worktree:true, branch:"fix/../bad"}, "invalid_request", target);
  await failure(pi, "start_session", {...args, worktree:{branch:"x"}}, "invalid_request", target);
  const started = await ok(pi, "start_session", {...args, worktree:true, branch:"fix/login"}, target);
  const {json} = await hub.api("GET", "/device/commands", {bearer:pi.bearer});
  expect(json.items).toContainEqual(expect.objectContaining({id:started.command_id, kind:"open", args:{
    harness:"pi", project_id:"contract", prompt:"Review login", worktree:{branch:"fix/login"}, origin_session_id:target,
  }}));
  const launched = uuid(), ref = launched.slice(0,8);
  expect((await hello(pi, launched, "pi", {open_command_id:started.command_id})).session.origin_session_id).toBe(target);
  expect((await ok(pi, "read_session", {session:ref}, target)).session).toMatchObject({ref, origin_session_id:target});
  expect((await ok(pi, "wait_for", {ids:[started.await_id], timeout_s:0}, target)).ready).toMatchObject([
    {id:started.command_id, session:ref, session_id:launched, session_item:{ref, origin_session_id:target}},
  ]);
}, 30_000);

test("old clients: send with files to the owner's own session keeps operator provenance (alias table)", async () => {
  const send = (extra:Record<string,unknown>) => ok(duet,"send",{session_id:connector,to:"@operator-owner",project_id:"contract",body:"operator sent",request_id:uuid(),...extra});
  const inline = await send({attachments:[{name:"inline.txt",mime:"text/plain",data_base64:"eA=="}]});
  expect(inline.delivery.session_id).toBe(target);
  const bytes = Buffer.alloc(310 * 1024, 0x79);
  const fields = {name:"chunked.txt",mime:"text/plain",size:bytes.length,sha256:createHash("sha256").update(bytes).digest("hex")};
  const first = await ok(duet,"attachment_upload",{...fields,offset:0,chunk_base64:bytes.subarray(0,256*1024).toString("base64")});
  expect(first).toMatchObject({complete:false,received:256*1024});
  const last = await ok(duet,"attachment_upload",{...fields,upload_id:first.upload_id,offset:first.received,chunk_base64:bytes.subarray(first.received).toString("base64")});
  expect(last).toMatchObject({complete:true,received:bytes.length});
  const sent = await send({attachment_ids:[last.attachment_id]});
  const path = `/messages/${sent.id}/attachments/chunked.txt`;
  expect((await hub.api("GET",path,{bearer:pi.bearer})).text).toBe(bytes.toString());
  expect((await hub.api("GET",path,{bearer:other.bearer})).status).toBe(403);
  const items = (await ok(pi,"read_inbox",{},target)).items;
  expect(items).toContainEqual(expect.objectContaining({id:sent.id,from_via:"oauth",from_owner_id:owner.id}));
});
