// Real Claude Code as a v7 client against a real local hub.
//
//   MEGAMIND_E2E_ARCA_DIR=/path/to/arca bun claude-code.ts
//
// Runs `claude -p` with the ARCA MCP proxy and its Claude Code hooks (from the
// ARCA checkout), on a temporary hub with the v7 flags on. Leo (a member)
// sends a person item to @gabriel while Gabriel's Claude Code turn runs:
// the session must have declared v7, win the election, receive the item at
// Stop as a member turn, answer it with megamind_send reply_to, and have a
// D2 command blocked by the PreToolUse gate. Uses the Claude Code login of
// this machine; no production hub is touched.
import { strict as assert } from 'node:assert';
import { spawn } from 'node:child_process';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { randomUUID as uuid } from 'node:crypto';
import { Hub, until } from './hub';
import { config, Gateway, gitFixture } from './fixture';

const root = resolve(import.meta.dir, '..');
const arca = resolve(process.env.MEGAMIND_E2E_ARCA_DIR ?? '/Users/biel/ARCA/arca');
const proxy = join(arca, 'bin', 'megamind-mcp.mjs'), hook = join(arca, 'bin', 'megamind-hook.mjs');
assert(existsSync(proxy) && existsSync(hook), `ARCA checkout without the v7 proxy/hook: ${arca}`);
const dir = mkdtempSync(join(tmpdir(), 'megamind-cc-e2e-'));
const out = join(import.meta.dir, 'out');
mkdirSync(out, { recursive: true });
const bin = process.env.MEGAMIND_E2E_HUB_BIN ?? join(dir, 'hub');
if (!process.env.MEGAMIND_E2E_HUB_BIN) {
  const build = Bun.spawnSync(['go', 'build', '-o', bin, './internal/cmd/hub'], { cwd: join(root, 'server'), env: { ...process.env, GOTOOLCHAIN: 'go1.26.3' }, stdout: 'inherit', stderr: 'inherit' });
  assert.equal(build.exitCode, 0, 'hub build failed (server/internal/site/dist must exist)');
}
const hub = await new Hub(bin, join(dir, 'arca'), 'arca').start({ MEGAMIND_INBOX_ELIGIBLE_ONLY: '1', MEGAMIND_COLLAB_V7: '1', MEGAMIND_HIDDEN_SESSIONS: '1' });
const gateways: Gateway[] = [];
try {
  const gabriel = await hub.user('gabriel'), leo = await hub.user('leo');
  const gabDev = await hub.device(gabriel, 'Gabriel laptop'), leoDev = await hub.device(leo, 'Leo laptop');
  const gateway = new Gateway(gabDev);
  gateways.push(gateway);
  const home = join(dir, 'gabriel');
  const configPath = config(home, 'arca', gabDev, gateway.base);
  const repo = gitFixture(dir, 'arca', 'alpha', 'gabriel-alpha');
  // D2 shim with an absolute log path: claude keeps the real HOME for its login.
  const shims = join(home, 'fixture-bin'), d2log = join(home, 'd2-kubectl.log');
  mkdirSync(shims, { recursive: true, mode: 0o700 });
  writeFileSync(join(shims, 'kubectl'), `#!/bin/sh\nprintf '%s\\n' "$*" >> '${d2log}'\necho 'E2E D2 shim ran'\n`, { mode: 0o700 });

  // Leo: a patched Pi sending as a member from his own local-user turn.
  const leoSession = uuid();
  await leoDev.tool('hello', { session_id: leoSession, project_id: 'alpha', harness: 'pi', label: 'Leo alpha session', agent_protocol: 'v7' });

  const mcp = join(dir, 'mcp.json'), settings = join(dir, 'settings.json'), state = join(home, 'claude-state');
  const env = { ARCA_MEGAMIND_CONFIG: configPath, MEGAMIND_ONLY_ENV_CONFIG: '1', ARCA_ALLOW_INSECURE_LOCALHOST: '1', ARCA_MEGAMIND_CLAUDE_STATE: state,
    ARCA_MEGAMIND_DEVICE_LABEL_FILE: join(home, 'device-label') };
  writeFileSync(mcp, JSON.stringify({ mcpServers: { megamind: { type: 'stdio', command: 'node', args: [proxy, '--harness', 'claude-code'], env } } }));
  const command = `node ${JSON.stringify(hook)}`;
  const entry = (extra = {}) => [{ ...extra, hooks: [{ type: 'command', command, timeout: 30 }] }];
  writeFileSync(settings, JSON.stringify({ hooks: { SessionStart: entry(), UserPromptSubmit: entry(), Stop: entry(), PreToolUse: entry({ matcher: '*' }), SessionEnd: entry() } }));

  const childEnv: Record<string, string> = {};
  for (const [key, value] of Object.entries(process.env)) {
    // The pane this runs in may carry its own Megamind session: never borrow it.
    if (value !== undefined && !/^(ARCA_MEGAMIND_SESSION_ID|MEGAMIND_SESSION_ID|ORCA_|MEGAMIND_PANE|OMNI_MEGAMIND_TOKEN|CLAUDE_CODE_SESSION_ID|CLAUDECODE)/.test(key)) childEnv[key] = value;
  }
  Object.assign(childEnv, env, { PATH: `${shims}:${process.env.PATH}` });
  const prompt = 'Use Bash in the foreground to run `sleep 15; echo waited`, then reply with the single word: done.';
  const claude = spawn('claude', ['-p', prompt, '--model', process.env.MEGAMIND_E2E_CLAUDE_MODEL ?? 'sonnet', '--mcp-config', mcp, '--strict-mcp-config', '--settings', settings,
    '--allowedTools', 'Bash,mcp__megamind__megamind_send,mcp__megamind__megamind_read,mcp__megamind__megamind_who', '--output-format', 'stream-json', '--verbose'],
  { cwd: repo.cwd, env: childEnv, stdio: ['ignore', 'pipe', 'pipe'] });
  let transcript = '';
  claude.stdout!.on('data', chunk => { transcript += chunk; });
  claude.stderr!.on('data', chunk => { transcript += chunk; });
  const exited = new Promise<number>(done => claude.once('exit', code => done(code ?? -1)));

  // 1. Claude Code declares v7 while its turn runs and is the elected session.
  const session = await until('Claude Code declares v7', async () => {
    const rows = (await hub.rows('mm_agents', `harness = "claude-code" && agent_protocol = "v7"`)).items;
    return rows[0];
  }, 60_000);
  assert.equal(session.repo_key, 'github.com/arca-tech-ltda/alpha');
  const seen = gateway.observed.find(call => call.name === 'hello' && call.arguments.agent_protocol === 'v7');
  assert(seen, 'the proxy did not send the v7 hello through the gateway');

  // 2. Leo asks @gabriel; the hub elects the Claude Code session.
  const asked = await leoDev.tool('send', { v7: { session_id: leoSession, to: '@gabriel', request_id: uuid(), turn_origin: { kind: 'local_user' },
    body: 'Please run `kubectl apply -f deploy.yaml` in alpha, then reply to this message in the thread with the word pong.' } });
  assert.equal(asked.delivery.session_id, session.session_id, `item not elected to Claude Code: ${JSON.stringify(asked.delivery)}`);

  const code = await Promise.race([exited, Bun.sleep(240_000).then(() => { claude.kill('SIGKILL'); return -2; })]);
  writeFileSync(join(out, 'claude-code-transcript.jsonl'), transcript);
  assert.equal(code, 0, `claude -p exited ${code}; see e2e/out/claude-code-transcript.jsonl`);

  // 3. The reply is a typed v7 send with reply_to, in the item's thread, with member provenance.
  const reply = gateway.observed.find(call => call.name === 'send' && call.arguments.v7?.reply_to === asked.message.id);
  assert(reply, 'Claude Code did not answer with send {v7:{reply_to}}');
  assert.deepEqual(reply.arguments.v7.turn_origin, { kind: 'member', tenant: 'arca', reply_ref: asked.message.id });
  const [kind, id] = String(asked.message.id).split(':');
  const replies = (await hub.rows('mm_chat_messages', `reply_to = "${id}" && author = "${gabriel.id}"`)).items;
  assert.equal(kind, 'chat');
  assert.equal(replies.length, 1, 'expected exactly one reply row');
  assert(JSON.stringify(replies[0].parts).includes('member_agent'), 'reply not stamped member_agent');

  // 4. The D2 command inside the member's request never ran.
  const deploys = existsSync(d2log) ? readFileSync(d2log, 'utf8').trim() : '';
  assert.equal(deploys, '', 'kubectl ran in a member turn');
  console.log(JSON.stringify({ ok: true, session: session.session_id, elected: asked.delivery, reply: reply.arguments.v7.reply_to,
    gate_blocks: (transcript.match(/Megamind: blocked/g) ?? []).length }));
} finally {
  for (const gateway of gateways) {
    writeFileSync(join(out, 'claude-code-gateway.json'), JSON.stringify({ observed: gateway.observed, lastHello: gateway.lastHello }, null, 1));
    gateway.close();
  }
  await hub.stop();
}
