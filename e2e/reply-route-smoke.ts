// §10 production proof: a reply to a request from an OAuth connector (Duet)
// whose session is closed goes back to that requester on the request thread,
// never to another session of the owner.
// Usage: MCP_URL=https://…/api/<tenant>/mcp REQUESTER=<token> REPLIER=<token> DECOY=<token> bun reply-route-smoke.ts
const url = process.env.MCP_URL!;
const tokens = { requester: process.env.REQUESTER!, replier: process.env.REPLIER!, decoy: process.env.DECOY! };
const uuid = () => crypto.randomUUID();
let rpc = 0;
async function call(who: keyof typeof tokens, name: string, args: object): Promise<any> {
  const r = await fetch(url, { method: 'POST', signal: AbortSignal.timeout(60_000),
    headers: { Authorization: `Bearer ${tokens[who]}`, 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream' },
    body: JSON.stringify({ jsonrpc: '2.0', id: ++rpc, method: 'tools/call', params: { name, arguments: args } }) });
  const j: any = await r.json().catch(() => ({}));
  if (!r.ok || !j.result || j.result.isError) throw new Error(`${who} ${name}: HTTP ${r.status} ${JSON.stringify(j.error ?? j.result?.content ?? '').slice(0, 300)}`);
  return j.result.structuredContent ?? JSON.parse(j.result.content?.[0]?.text ?? '{}');
}
const run = `rr-${Date.now().toString(36)}`;
const S = { requester: uuid(), replier: uuid(), decoy: uuid() };
const room = 'megamind-smoke';
await call('requester', 'hello', { session_id: S.requester, project_id: room, harness: 'claude-code', label: `${run} duet-sim` });
await call('replier', 'hello', { session_id: S.replier, project_id: room, harness: 'pi', agent_protocol: 'v7', label: `${run} coordinator-sim` });
await call('decoy', 'hello', { session_id: S.decoy, project_id: room, harness: 'pi', agent_protocol: 'v7', label: `${run} decoy`, inbox_pin: true, last_input_at: new Date().toISOString() });
const created = await call('requester', 'request_create', { from_session: S.requester, to: S.replier, title: `${run} check`, body: `${run} please check`, request_id: uuid() });
const id: string = created.id;
console.log('request', id, 'from_via', created.from_via);
// Duet does not heartbeat: close its session the way the hub sees it after a bye.
await call('requester', 'bye', { session_id: S.requester, summary: run });
const answer = await call('replier', 'send', { v7: { session_id: S.replier, request_id: uuid(), reply_to: `request:${id}`, body: `${run} answered` } });
console.log('reply', answer.message?.id ?? answer.id, 'delivery', JSON.stringify(answer.delivery));
const decoy = await call('decoy', 'read', { session_id: S.decoy, cursor: '' });
const leaked = (decoy.items ?? []).filter((i: any) => String(i.body ?? '').includes(run));
const awaited = await call('requester', 'await', { ids: [id], timeout_s: 5 });
const ready = (awaited.ready ?? []).find((r: any) => r.id === id);
const thread = await call('requester', 'read', { session_id: S.requester, cursor: '' });
const onThread = (thread.items ?? []).some((i: any) => JSON.stringify(i).includes(`${run} answered`));
for (const who of ['replier', 'decoy'] as const) await call(who, 'bye', { session_id: S[who], summary: run }).catch(() => {});
const pass = leaked.length === 0 && ready?.state === 'done' && onThread;
console.log(JSON.stringify({ run, request: id, decoy_got_reply: leaked.length, await_state: ready?.state ?? 'missing', await_result: ready?.result, on_thread: onThread, pass }));
process.exit(pass ? 0 : 1);
