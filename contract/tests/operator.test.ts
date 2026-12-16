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
const ok = async (device: Device, name: string, args: Record<string,unknown>) => {
  const reply = await device.call(name, args);
  expect(reply.isError).toBe(false);
  return reply.payload;
};
const failure = async (device: Device, name: string, args: Record<string,unknown>, code: string) => {
  const reply = await device.call(name, args);
  expect(reply.isError).toBe(true);
  expect(reply.payload.error.code).toBe(code);
};
const hello = (device: Device, session_id: string, harness = "pi", extra = {}) => ok(device,"hello",{ session_id, harness, project_id: "contract", label: `${harness} session`, ...extra });
const open = { harness: "pi", cwd: "/contract/repo" };
const status = (command_id: string) => ok(duet,"operator_command_status",{command_id});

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
  expect(ordinary.status).toBe(200);
  const code = new URL(ordinary.json.redirect_uri).searchParams.get("code")!;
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
  expect((await hub.api("GET",authorize)).text.match(/type="checkbox"/g)).toHaveLength(5);
  expect((await approve(pi.bearer,"open")).status).toBe(401);
  expect((await approve(duet.bearer,"open")).status).toBe(401);
  expect([404,405]).toContain((await hub.api("POST",grantPath,{bearer:pi.bearer,body:{oauth_client_id:clientId,scopes:["open"]}})).status);
  await failure(duet,"session_open",open,"forbidden");
  const tools = async () => (await duet.rpc("tools/list")).json.result.tools.map((t:any) => t.name);
  expect(await tools()).not.toContain("session_open");
  expect((await approve(owner.token,"open")).status).toBe(200);
  expect(await tools()).toContain("session_open");
  const [grant] = (await hub.api("GET",grantPath,{bearer:pi.bearer})).json.items;
  expect(grant).toMatchObject({ oauth_client_id:clientId, created_via:"consent", scopes:["open"] });
  expect((await hub.api("DELETE",`${grantPath}/${grant.id}`,{bearer:other.bearer})).status).toBe(404);
  expect((await hub.api("DELETE",`${grantPath}/${grant.id}`,{bearer:pi.bearer})).status).toBe(204);
  await failure(duet,"session_open",open,"forbidden");
  expect((await approve(owner.token,"open")).status).toBe(200);
  await hub.expireOperatorGrant(grant.id);
  await failure(duet,"session_open",open,"forbidden");
  expect((await approve(owner.token,"open close speak read attach")).status).toBe(200);
});

test("commands are owner and device bound; open result links hello and transcript/close use control items", async () => {
  await failure(duet,"session_close",{session_id:foreign},"forbidden");
  await failure(duet,"session_transcript",{session_id:foreign},"forbidden");
  const {command_id:id} = await ok(duet,"session_open",open);
  expect(await status(id)).toEqual({status:"queued"});
  expect((await hub.api("GET","/device/commands",{bearer:other.bearer})).json.items).toEqual([]);
  const queue = (await hub.api("GET","/device/commands",{bearer:pi.bearer})).json.items;
  expect(queue).toHaveLength(1);
  expect(queue[0]).toMatchObject({id,kind:"open",args:open,status:"running"});
  const result = `/device/commands/${id}/result`;
  const post = (bearer:string) => hub.api("POST",result,{bearer,body:{ok:true,terminal_handle:"terminal-1"}});
  expect((await post(other.bearer)).status).toBe(404);
  const wrongTenant = await fetch(`${hub.base}/api/arca${result}`,{method:"POST",headers:{Authorization:`Bearer ${pi.bearer}`,"X-Forwarded-Proto":"https","Content-Type":"application/json"},body:'{"ok":true}'});
  expect(wrongTenant.status).toBe(404);
  expect((await post(pi.bearer)).status).toBe(204);
  const launched = uuid();
  await hello(pi,launched,"pi",{open_command_id:id});
  expect(await status(id)).toMatchObject({status:"done",result:{session_id:launched,terminal_handle:"terminal-1"}});
  const {command_id:readId} = await ok(duet,"session_transcript",{session_id:launched,limit:2});
  const batch = await ok(pi,"read",{session_id:launched,cursor:""});
  expect(batch.items).toEqual([{kind:"control",action:"transcript",id:readId,command_id:readId,limit:2,from_via:"oauth",from_owner_id:owner.id,from_self:true}]);
  await ok(pi,"acknowledge",{session_id:launched,cursor:batch.cursor});
  const transcript = [{role:"assistant",at:new Date().toISOString(),text:"not in audit"}];
  await ok(pi,"command_result",{session_id:launched,command_id:readId,ok:true,transcript});
  expect(await status(readId)).toMatchObject({status:"done",result:{transcript}});
  const {command_id:closeId} = await ok(duet,"session_close",{session_id:launched});
  expect((await ok(pi,"inbox",{session_id:launched})).items).toContainEqual({kind:"control",action:"close",id:closeId,command_id:closeId,from_via:"oauth",from_owner_id:owner.id,from_self:true});
  // A repeated close is the close in flight, never a conflict with the heartbeat.
  expect((await ok(duet,"session_close",{session_id:launched})).command_id).toBe(closeId);
  await ok(pi,"command_result",{command_id:closeId,ok:true});
  const audit = (await hub.api("GET","/me/operator-audit?limit=100",{bearer:pi.bearer})).json.items;
  expect(audit).toContainEqual(expect.objectContaining({action:"session_close",ok:false,error_code:"forbidden",target_session:foreign}));
  expect(JSON.stringify(audit)).not.toContain("not in audit");
});

test("session_start queues a worktree and links the opened session back to the caller", async () => {
  await hello(pi, desktop, "desktop", {features:["operator_open_project", "operator_open_worktree", "operator_open_origin"], mapped_projects:["contract"]});
  const args = {project_id:"contract", prompt:"Review login", session_id:target};
  await failure(pi, "session_start", {...args, worktree:{branch:"fix/../bad"}}, "invalid_request");
  await failure(pi, "session_start", {...args, worktree:true, origin_session_id:foreign}, "forbidden");
  const worktree = {branch:"fix/login", base:"main"};
  // This caller drives the desktop side itself, so enqueue without waiting for hello.
  const started = await ok(pi, "session_start", {...args, worktree, wait_s:0});
  expect(started).toEqual({command_id:started.command_id, await_id:started.command_id, state:"queued"});
  const {json} = await hub.api("GET", "/device/commands", {bearer:pi.bearer});
  expect(json.items).toContainEqual(expect.objectContaining({id:started.command_id, kind:"open", args:{
    harness:"pi", project_id:"contract", prompt:"Review login", worktree, origin_session_id:target,
  }}));
  const launched = uuid(), ref = launched.slice(0,8);
  expect((await hello(pi, launched, "pi", {open_command_id:started.command_id})).session.origin_session_id).toBe(target);
  expect((await ok(pi, "session_read", {session:ref})).session).toMatchObject({ref, origin_session_id:target});
  expect((await ok(pi, "await", {ids:[started.await_id], session_id:target, timeout_s:0})).ready).toMatchObject([
    {id:started.command_id, session:ref, session_id:launched, session_item:{ref, origin_session_id:target}},
  ]);
});

test("sends to self carry operator provenance; inline and chunked files are protected", async () => {
  const send = (extra:Record<string,unknown>) => ok(duet,"send",{session_id:connector,to:"@operator-owner",body:"operator sent",request_id:uuid(),...extra});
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
  const items = (await ok(pi,"inbox",{session_id:target})).items;
  expect(items).toContainEqual(expect.objectContaining({id:sent.id,from_via:"oauth",from_owner_id:owner.id}));
});

for (const mode of ["AUTO_LOGIN", "BESZEL_HUB_TRUSTED_AUTH_HEADER"] as const) {
  test(`${mode} blocks operator consent but allows ordinary OAuth`, async () => {
    const isolated = await Hub.start("omni",mode);
    try {
      const user = await isolated.createUser("operator-mode","user");
      const reg = await isolated.api("POST","/oauth/register",{body:{client_name:"Duet",redirect_uris:[callback]}});
      expect(reg.status).toBe(201);
      const path = "/oauth/authorize?" + new URLSearchParams({ client_id:reg.json.client_id, redirect_uri:callback,
        response_type:"code",state:"mode-contract",code_challenge_method:"S256",code_challenge:createHash("sha256").update(verifier).digest("base64url"),scope:"open" });
      expect((await isolated.api("GET",path)).text).toContain("Permissões de operador indisponíveis neste servidor.");
      const consent = (operator_scopes: string) => isolated.api("POST",path,{bearer:user.token,body:form({action:"approve",operator_scopes})});
      expect((await consent("open")).status).toBe(403);
      expect((await consent("")).status).toBe(200);
      expect((await isolated.api("GET",grantPath,{bearer:user.token})).json.items).toEqual([]);
    } finally { await isolated.stop(); }
  },30_000);
}
