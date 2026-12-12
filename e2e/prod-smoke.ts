import { strict as assert } from 'node:assert';
import { readFileSync } from 'node:fs';
import { homedir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { Device } from './wire';

const args = process.argv.slice(2);
const dry = args[0] === '--dry-run';
const configs = [['arca', 'arca-projects'], ['omni', 'omni-megamind']] as const;
assert(process.env.MEGAMIND_PROD_SMOKE === '1', 'smoke is disabled');
assert(dry ? args.length === 2 : args.length === 0, 'usage: prod-smoke.sh [--dry-run SYNTHETIC_HOME]');
const home = dry ? resolve(args[1]!) : homedir();

for (const [tenant, folder] of configs) {
  const path = join(home, '.config', folder, 'config.json');
  const cfg = JSON.parse(readFileSync(path, 'utf8'));
  const origin = new URL(cfg.endpoint);
  assert(!origin.username && !origin.password && !origin.search && !origin.hash);
  assert.equal(origin.pathname.replace(/\/$/, ''), `/api/${tenant}/mcp`);
  const loopback = ['localhost', '127.0.0.1', '[::1]'].includes(origin.hostname);
  assert(dry ? loopback && home !== homedir() : origin.protocol === 'https:', 'Refusing untrusted smoke endpoint');
  const health = await fetch(new URL('/api/health', origin), { redirect: 'error', signal: AbortSignal.timeout(8_000) });
  assert(health.ok, `health: HTTP ${health.status}`);
  const build = await health.json();
  console.log(JSON.stringify({ tenant, health: build.version ?? build.build ?? build }));
  const tokenPath = cfg.token_file.startsWith('~/') ? join(home, cfg.token_file.slice(2)) : resolve(dirname(path), cfg.token_file);
  const device = new Device(origin.origin, tenant, readFileSync(tokenPath, 'utf8').trim());
  const features = await device.features();
  const run = `e2e-smoke ${crypto.randomUUID().slice(0, 8)}`;
  const sessions = new Map<string, Device>();
  const hello = async (harness: string, project_id: string, pin = false, session_id = crypto.randomUUID(), caller = device) => {
    sessions.set(session_id, caller);
    const result = await caller.tool('hello', { session_id, project_id, harness, label: run,
      ...(harness === 'pi' && features.includes('inbox_eligible_only') ? { agent_protocol: 'v7' } : {}),
      ...(features.includes('inbox_presence') ? { inbox_pin: pin, last_input_at: new Date().toISOString() } : {}),
    });
    assert.equal(result.you.handle.replace(/^@/, ''), caller.bearer === device.bearer ? 'gabriel' : 'e2e-smoke-sender', 'unexpected smoke identity');
    return session_id;
  };
  const bye = async (session_id: string) => {
    await sessions.get(session_id)!.tool('bye', { session_id, summary: run });
    sessions.delete(session_id);
  };
  const send = async (session_id: string, to: string, kind: string, extra = {}) => {
    // No command, repo name, embedded instruction or attachment is sent.
    const result = await sessions.get(session_id)!.tool('send', { session_id, to, body: `${run}: ${kind} fixture`, request_id: crypto.randomUUID(),
      ...(features.includes('held_delivery') ? { hold_when_offline: true } : {}), ...extra });
    assert(result.id, 'missing receipt id');
    console.log(JSON.stringify({ tenant, kind, receipt: result.id, state: result.delivery?.state }));
    return result;
  };
  try {
    const id = (row: any) => row.message_id ?? row.id;
    const inbox = (session_id: string, desktop = false) => device.tool('inbox', { session_id, limit: 50,
      ...(desktop && features.includes('desktop_ack_notifies') ? { desktop_ack_notifies: true } : {}),
    });
    const read = (session_id: string) => device.tool('read', { session_id, cursor: '' });
    const ack = (session_id: string, cursor: string) => device.tool('acknowledge', { session_id, cursor });
    if (dry) {
      const from = await hello('desktop', 'e2e-smoke-project');
      // Actor-wide selection and notifications are safe only on the isolated fixture.
      const sender = new Device(origin.origin, tenant, readFileSync(join(home, `${tenant}-fixture-sender`), 'utf8').trim());
      const source = await hello('desktop', 'e2e-smoke-project', false, crypto.randomUUID(), sender);
      const held = await send(source, '@gabriel', 'held');
      assert.equal(held.delivery.state, 'held');
      const pending = await inbox(from, true);
      assert(pending.items.some((row: any) => id(row) === held.id));
      await ack(from, pending.cursor);
      const alpha = await hello('pi', 'e2e-smoke-project');
      const beta = await hello('pi', 'e2e-smoke-other');
      if (!features.includes('inbox_eligible_only')) await hello('pi', 'e2e-smoke-project', false, alpha);
      const dm = await send(source, '@gabriel', 'project');
      assert.equal(dm.delivery.session_id, alpha);
      const batch = await read(alpha);
      assert(batch.items.some((row: any) => id(row) === held.id || row.id === pending.items.find((entry: any) => id(entry) === held.id)?.id));
      await ack(alpha, batch.cursor);
      const cleared = await inbox(from, true);
      assert(cleared.items.some((row: any) => id(row) === held.id && row.handled_by_session === alpha));
      await ack(from, cleared.cursor);
      await hello('pi', 'e2e-smoke-other', true, beta);
      const req = await send(source, '@gabriel', 'request', { ask: { title: `${run}: request fixture` } });
      assert.equal(req.delivery.session_id, beta);
      const mention = await sender.tool('chat_post', { session_id: source, to: tenant, body: `${run}: mention fixture @gabriel`, request_id: crypto.randomUUID() });
      const mentionId = mention.id ?? mention.message_id;
      assert(mentionId, 'missing mention receipt');
      console.log(JSON.stringify({ tenant, kind: 'mention', receipt: mentionId }));
      const offers = await inbox(from, true);
      assert(offers.items.some((row: any) => id(row) === mentionId), 'missing legacy mention notification');
      await ack(from, offers.cursor);
      const mentions = await read(beta);
      assert(mentions.items.some((row: any) => id(row) === mentionId || row.id === offers.items.find((entry: any) => id(entry) === mentionId)?.id), 'legacy mention was consumed by desktop');
      await ack(beta, mentions.cursor);
      if (features.includes('inbox_eligible_only')) {
        const handled = await inbox(from, true);
        assert(handled.items.some((row: any) => id(row) === mentionId && row.handled_by_session === beta));
        await ack(from, handled.cursor);
        assert(!(await inbox(from, true)).items.some((row: any) => id(row) === mentionId));
      }
    }
    const v7 = features.includes('inbox_eligible_only') || features.includes('collab_v7');
    if (features.includes('inbox_eligible_only')) {
      // Claude Code through the guarded ARCA proxy may declare v7; without the guard it may not.
      const guarded = new Device(origin.origin, tenant, device.bearer, { 'Megamind-Runtime-Guard': 'v7' });
      const cc = await hello('claude-code', 'e2e-smoke-project', false, crypto.randomUUID(), guarded);
      await guarded.tool('hello', { session_id: cc, project_id: 'e2e-smoke-project', harness: 'claude-code', label: run, agent_protocol: 'v7' });
      await assert.rejects(device.tool('hello', { session_id: crypto.randomUUID(), project_id: 'e2e-smoke-project', harness: 'claude-code', label: run, agent_protocol: 'v7' }));
      console.log(JSON.stringify({ tenant, kind: 'claude-code v7 hello', session: cc }));
      await bye(cc);
    }
    {
      // Keep all writes scoped to explicit synthetic sessions. A typed reply
      // must reject rather than fall back to actor routing if the target differs.
      const from = await hello('pi', 'e2e-smoke-project');
      const pi = await hello('pi', 'e2e-smoke-project');
      const dm = await send(from, pi, 'explicit DM');
      const req = await send(from, pi, 'explicit request', { ask: { title: `${run}: request fixture` } });
      const batch = await read(pi);
      const received = batch.items.find((row: any) => id(row) === dm.id);
      assert(received, 'DM did not reach the receiving session');
      assert(batch.items.some((row: any) => id(row) === req.id), 'request did not reach the receiving session');
      await ack(pi, batch.cursor);
      let replyId: string;
      if (v7) {
        assert.equal(received.reply_ref, `direct:${dm.id}`, 'wrong direct reply reference');
        const reply = await device.tool('send', { v7: {
          session_id: pi, to: `session:${from}`, reply_to: received.reply_ref,
          body: `${run}: explicit reply fixture`, request_id: crypto.randomUUID(),
        } }).catch(cause => { throw new Error('v7 reply to the explicit synthetic sender session failed', { cause }); });
        assert(reply.message?.id?.startsWith('direct:'), 'missing typed reply receipt id');
        replyId = reply.message.id.slice('direct:'.length);
        console.log(JSON.stringify({ tenant, kind: 'explicit reply', receipt: reply.message.id, state: reply.delivery?.state }));
      } else {
        // Agent <=0.5.8 sends a new direct message to the originating session.
        // Legacy direct send reserves reply_to for a related request ID.
        replyId = (await send(pi, from, 'explicit reply')).id;
      }
      const answer = await read(from);
      assert(answer.items.some((row: any) => id(row) === replyId && row.body === `${run}: explicit reply fixture`),
        'reply receipt did not reach the synthetic sender session');
      await ack(from, answer.cursor);
    }
  } finally {
    const results = await Promise.allSettled([...sessions.keys()].reverse().map(bye));
    if (results.some(result => result.status === 'rejected')) throw new Error(`${tenant}: failed to close at least one synthetic session`);
  }
}
if (!dry) {
  console.error('Partial smoke only: actor/channel election, held recovery and public notification checks require an isolated @gabriel tenant. No actor-wide traffic was sent.');
  process.exitCode = 1;
}
