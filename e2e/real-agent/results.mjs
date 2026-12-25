#!/usr/bin/env node
// Two real Agents and a real mm on one computer: a session starts another with
// a task and gets its answer. Only the model is scripted (a loopback server that
// speaks the provider's protocol), so no account and no network are needed.
//
//   AGENT_REPO=~/Projects/agent node e2e/real-agent/results.mjs
//
// AGENT_REPO is a checkout of the Agent; Pi comes from its installed store.
// Everything lives in a temporary home that is removed at the end.
//
// company.sh runs two of these Agents on two computers of a company; it starts
// this file as `results.mjs serve <home>...` for their profiles and the model.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { homedir, tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const agentRepo = resolve(process.env.AGENT_REPO || join(homedir(), "Projects/agent"));
const store = process.env.AGENT_STORE || join(homedir(), ".local/share/agent");
const pi = join(store, "current/bin/pi");
const piRoot = join(store, "current/lib/node_modules/@earendil-works/pi-coding-agent");
for (const p of [pi, join(agentRepo, "scripts/lib/agent-setup.mjs")]) assert.ok(existsSync(p), "missing " + p);
assert.match(readFileSync(join(agentRepo, "agent/extensions/agent/mm.ts"), "utf8"), /session_results_v1/, `the Agent in ${agentRepo} sends no results (session_results_v1); set AGENT_REPO to one that does`);
const lib = (f) => import(pathToFileURL(join(agentRepo, "scripts/lib", f)).href);
const { syncAgentSetup } = await lib("agent-setup.mjs");
const { syncAgentSkills } = await lib("skills.mjs");
const { headlessSettings } = await lib("agent-headless.mjs");

const serve = process.argv[2] === "serve" ? process.argv.slice(3) : undefined;
const root = realpathSync(mkdtempSync(join(tmpdir(), "mm-real-agent-")));
const home = join(root, "home"), agentDir = join(home, ".agent"), megamind = join(home, ".config/megamind");
for (const d of [agentDir, megamind, join(root, "opener"), join(root, "child")]) mkdirSync(d, { recursive: true, mode: 0o700 });
const running = new Set();
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(what, check, ms = 60_000) {
	for (const end = Date.now() + ms; ;) {
		const v = await check();
		if (v) return v;
		if (Date.now() > end) throw new Error("timeout: " + what);
		await sleep(150);
	}
}

// --- the scripted model ---
const textOf = (m) => typeof m.content === "string" ? m.content : (m.content ?? []).map((c) => c.type === "text" ? c.text : c.type === "tool_result" ? JSON.stringify(c.content) : "").join("\n");
const longAnswer = "COMECO " + "palavra ".repeat(900) + "FIM";
const seen = { opener: [], child: [] };
let scenario = "";
let hold;
function answer(payload) {
	const messages = payload.messages ?? [];
	const all = messages.map(textOf).join("\n");
	const system = JSON.stringify(payload.system ?? "");
	const session = /Pass session_id ([0-9a-f-]{36})/.exec(system)?.[1];
	const call = (name, args) => ({ tool: { name: "codemode", input: { code: `return await tools.mcp__megamind__${name}(${JSON.stringify({ session_id: session, ...args })});` } } });
	// Everything since the model last spoke: the Agent may add messages of its own.
	const from = messages.findLastIndex((m) => m.role === "assistant") + 1;
	const last = messages.slice(from).map(textOf).join("\n");
	const afterTool = messages.slice(from).some((m) => Array.isArray(m.content) && m.content.some((c) => c.type === "tool_result"));
	const task = /\[megamind\] [^\n]*finish with reply_request[^\n]* id (\w+)/.exec(all)?.[1];
	const offer = messages.findLastIndex((m) => m.role === "user" && textOf(m).includes("so Megamind offers it to you"));
	if (offer >= 0) {
		const id = /reply_request \(id (\w+), status accepted\)/.exec(textOf(messages[offer]))[1];
		const done = messages.slice(offer).filter((m) => Array.isArray(m.content) && m.content.some((c) => c.type === "tool_result")).length;
		if (done === 0) return call("reply_request", { id, status: "accepted" });
		if (done === 1) return call("reply_request", { id, status: "done", result: "7 old logs" });
		return { text: "Done." };
	}
	if (serve) scenario = [...all.matchAll(/SCENARIO (\w+)/g)].at(-1)?.[1] ?? "";
	if (task) {
		seen.child.push(all);
		if (scenario === "reports") return afterTool ? { text: "I reported it." } : call("reply_request", { id: task, status: "done", result: "42 files" });
		if (scenario === "error") return { error: true };
		if (scenario === "killed") return { hold: true };
		return { text: longAnswer };
	}
	seen.opener.push(last);
	const start = /START (\S+)/.exec(last)?.[1];
	if (start && !afterTool) return call("start_session", serve ? { project: start, prompt: "Count the files, SCENARIO " + scenario } : { cwd: start, prompt: "Count the files" });
	const post = /POST (\S+)/.exec(last)?.[1];
	if (post && !afterTool) return call("delegate_task", { to: "board", project: post, title: "Sweep the logs", body: "Older than a year" });
	if (serve) console.log(JSON.stringify({ heard: last }));
	return { text: "noted" };
}
const model = createServer((req, res) => {
	let body = "";
	req.on("data", (c) => { body += c; });
	req.on("end", () => {
		if (!req.url.startsWith("/v1/messages")) return res.writeHead(404).end();
		const payload = JSON.parse(body);
		if (process.env.VERBOSE) console.log("model <-", scenario, JSON.stringify(payload.messages.slice(-2)).slice(-900), "tools", payload.tools?.length, JSON.stringify(payload.system).match(/Pass session_id.{40}/)?.[0]);
		const step = answer(payload);
		if (step.hold) { hold = res; return; }
		if (step.error) return res.writeHead(400, { "content-type": "application/json" }).end(JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "scripted model error" } }));
		res.writeHead(200, { "content-type": "text/event-stream" });
		const send = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify({ type: event, ...data })}\n\n`);
		const id = Math.random().toString(36).slice(2);
		send("message_start", { message: { id: "msg_" + id, type: "message", role: "assistant", model: payload.model, content: [], stop_reason: null, stop_sequence: null, usage: { input_tokens: 10, output_tokens: 1 } } });
		send("content_block_start", { index: 0, content_block: step.tool ? { type: "tool_use", id: "toolu_" + id, name: step.tool.name, input: {} } : { type: "text", text: "" } });
		send("content_block_delta", { index: 0, delta: step.tool ? { type: "input_json_delta", partial_json: JSON.stringify(step.tool.input) } : { type: "text_delta", text: step.text } });
		send("content_block_stop", { index: 0 });
		send("message_delta", { delta: { stop_reason: step.tool ? "tool_use" : "end_turn", stop_sequence: null }, usage: { output_tokens: 5 } });
		send("message_stop", {});
		res.end();
	});
});
await new Promise((r) => model.listen(0, "127.0.0.1", r));

// --- the Agent's profile, mm and the opener ---
const quiet = { log() {}, warn() {} };
function profile(home, agentDir) {
	syncAgentSkills({ sourceRoot: agentRepo, store: join(root, "store"), agentDir, homeDir: home, ...quiet });
	syncAgentSetup({ sourceRoot: agentRepo, store: join(root, "store"), agentDir, homeDir: home, ...quiet });
	const settings = join(agentDir, "settings.json");
	writeFileSync(settings, JSON.stringify(headlessSettings(JSON.parse(readFileSync(settings, "utf8")))));
	writeFileSync(join(agentDir, "models.json"), JSON.stringify({ providers: { anthropic: { baseUrl: `http://127.0.0.1:${model.address().port}`, apiKey: "not-a-key" } } }));
	return {
		PI_CODING_AGENT_DIR: agentDir, PI_ACCOUNTS_MIRROR: "0", PI_SKIP_VERSION_CHECK: "1", AGENT_RUNTIME_ENABLED: "1", AGENT_PI_ROOT: piRoot, AGENT_CHILD: "0",
		NODE_OPTIONS: "--import=" + pathToFileURL(join(agentRepo, "agent/core/runtime.mjs")).href,
	};
}
const command = `exec "${pi}" --mode rpc --model anthropic/claude-sonnet-4-5\n`;
// The profile goes in the file: the Desktop's core starts it with an environment of its own.
function writeLauncher(file, env) {
	writeFileSync(file, "#!/bin/sh\n" + Object.entries(env).map(([k, v]) => `export ${k}='${v}'\n`).join("") + command);
	chmodSync(file, 0o755);
}
if (serve) {
	const agents = serve.map((home) => {
		const dir = join(home, ".agent"), file = join(home, "agent.sh");
		mkdirSync(dir, { recursive: true, mode: 0o700 });
		writeLauncher(file, profile(home, dir));
		return file;
	});
	console.log(JSON.stringify({ agents }));
	await new Promise((r) => process.stdin.on("end", r).resume());
	rmSync(root, { recursive: true, force: true });
	process.exit(0);
}
const env = {
	PATH: process.env.PATH, HOME: home, USERPROFILE: home, TMPDIR: root, MEGAMIND_HOME: megamind, MEGAMIND_VAULT: "file", MEGAMIND_AUTO_UPDATE: "0",
};
const launcher = join(root, "agent.sh");
writeLauncher(launcher, profile(home, agentDir));
env.MEGAMIND_AGENT_COMMAND = launcher;
const mm = process.env.MM_BINARY || join(root, "mm");
if (!process.env.MM_BINARY) execFileSync("go", ["build", "-ldflags", "-X megamind/node/internal/engine.Version=0.7.0", "-o", mm, "./cmd/mm"], { cwd: join(here, "node"), stdio: "inherit" });

let log = "";
function run(cmd, args, cwd) {
	const p = spawn(cmd, args, { cwd, env, stdio: ["pipe", "pipe", "pipe"], detached: true });
	p.output = "";
	for (const s of [p.stdout, p.stderr]) s.on("data", (c) => { p.output += c; log += c; });
	running.add(p);
	p.on("exit", () => running.delete(p));
	return p;
}
// Processes whose folder is dir: an Agent runs in its session's folder.
const agentsIn = (dir) => execFileSync("sh", ["-c", "lsof -a -d cwd -c node -c pi -c bun -c mm -Fpn 2>/dev/null || true"]).toString().split(/^p/m).flatMap((block) => {
	const [pid, ...rest] = block.split("\n");
	return rest.includes("n" + dir) ? [Number(pid)] : [];
});
// The other children stay idle in the same folder: only the one whose model
// connection is held may die, so ask the kernel who holds it.
async function ownerOfHeldCall(pids) {
	const port = hold.socket.remotePort;
	const owner = execFileSync("sh", ["-c", `lsof -nP -iTCP:${port} -sTCP:ESTABLISHED -Fp 2>/dev/null || true`]).toString().split("\n").map((l) => Number(l.replace(/^p/, ""))).filter((p) => pids.includes(p));
	assert.equal(owner.length, 1, "cannot tell the child's process");
	return owner;
}
const stop = (p) => { try { process.kill(-p.pid, "SIGKILL"); } catch {} };
let api;
async function call(method, path, body) {
	const r = await fetch(api.url + path, { method, headers: { authorization: "Bearer " + api.token, "content-type": "application/json" }, body: body && JSON.stringify(body) });
	const text = await r.text();
	if (!r.ok) throw new Error(`${method} ${path}: ${r.status} ${text}`);
	return text ? JSON.parse(text) : undefined;
}
async function daemon() {
	rmSync(join(megamind, "mm/api.json"), { force: true });
	const p = run(mm, ["daemon"], root);
	await until("mm", async () => { try { api = JSON.parse(readFileSync(join(megamind, "mm/api.json"), "utf8")); return await call("GET", "/v1/status"); } catch { return false; } }, 20_000);
	return p;
}

let failed = 0;
try {
	let d = await daemon();
	const opener = run(launcher, [], join(root, "opener"));
	const say = (message) => opener.stdin.write(JSON.stringify({ type: "prompt", message }) + "\n");
	const sessions = async () => (await call("GET", "/v1/local/sessions")).items;
	const me = (await until("the opener's session", async () => (await sessions()).find((s) => s.cwd === join(root, "opener")))).session_id;
	// give starts a child for one scenario and returns its task.
	const known = new Set();
	async function give(name) {
		scenario = name;
		say("START " + join(root, "child"));
		const t = await until("a task for " + name, async () => (await call("GET", `/v1/sessions/${me}/tasks`)).items.find((t) => !known.has(t.task_id) && t.session_id));
		known.add(t.task_id);
		return t;
	}
	const view = async (id) => (await call("GET", `/v1/sessions/${me}/tasks`)).items.find((t) => t.task_id === id);
	const heard = (id, words) => until(`the opener's model reads "${words}"`, () => seen.opener.find((m) => m.includes(id) && m.includes(words)), 90_000);
	async function check(name, body) {
		const before = Date.now();
		try { await body(); console.log(`ok   ${name} (${((Date.now() - before) / 1000).toFixed(1)} s)`); } catch (e) { failed++; console.log(`FAIL ${name}: ${e.message}`); }
	}

	await check("the child reports: the opener's model reads the result, once", async () => {
		const t = await give("reports");
		const m = await heard(t.task_id, "is done");
		assert.match(m, /42 files/);
		await until("the child to stop", async () => (await sessions()).find((s) => s.session_id === t.session_id)?.busy === false);
		await sleep(5000);
		assert.equal(seen.opener.filter((m) => m.includes("your task " + t.task_id)).length, 1);
		assert.equal((await view(t.task_id)).state, "done");
	});
	await check("the child only stops: its whole last message comes back, not as a success", async () => {
		const t = await give("silent");
		const m = await heard(t.task_id, "still open");
		assert.ok(m.includes(longAnswer), "the answer was cut");
		assert.match(m, /not a confirmed result/);
		assert.equal((await view(t.task_id)).state, "in_progress");
	});
	await check("the model fails: the opener hears of the error and the task stays open", async () => {
		const t = await give("error");
		assert.match(await heard(t.task_id, "ended with an error"), /scripted model error/);
		assert.equal((await view(t.task_id)).state, "in_progress");
	});
	await check("the child is killed: the opener hears that it failed", async () => {
		const t = await give("killed");
		await until("the child to work", () => hold);
		const pids = agentsIn(join(root, "child"));
		await until("mm to see the child work", async () => (await sessions()).find((s) => s.session_id === t.session_id)?.busy);
		assert.ok(pids.length, "no child process");
		for (const p of await ownerOfHeldCall(pids)) process.kill(p, "SIGKILL");
		await heard(t.task_id, "ended without a report");
		assert.equal((await view(t.task_id)).ended_by, "crashed");
	});
	await check("mm restarts while the child works: the answer still arrives", async () => {
		hold = undefined;
		const t = await give("killed");
		await until("the child to work", () => hold);
		stop(d);
		await sleep(1000);
		d = await daemon();
		scenario = "silent";
		hold.destroy(); // the model connection drops; Pi tries again by itself
		assert.ok((await heard(t.task_id, "still open")).includes("COMECO"));
	});
} catch (e) {
	failed++;
	console.error(e);
} finally {
	if (failed || process.env.VERBOSE) {
		console.log(log.slice(-6000));
		const logs = join(megamind, "mm/logs");
		if (existsSync(logs)) for (const f of readdirSync(logs)) console.log("--", f, readFileSync(join(logs, f), "utf8").slice(-1500));
	}
	for (const p of [...running]) stop(p);
	// The Agents mm started are not our children: end them by their folder.
	for (const p of agentsIn(join(root, "child"))) try { process.kill(p, "SIGKILL"); } catch {}
	// With a short TMPDIR mm opens them in a core of the Desktop, which outlives
	// mm. Ours is the one whose holder has its socket in our home.
	const ps = execFileSync("ps", ["-axo", "pid=,ppid=,command="]).toString().split("\n").map((l) => /^\s*(\d+)\s+(\d+)\s+(.*)$/.exec(l)).filter(Boolean);
	for (const [, pid, parent, command] of ps) {
		if (!command.includes(`herdr-core hold --socket ${home}/`)) continue;
		const core = ps.find(([, p, , c]) => p === parent && c.includes("herdr-core --hc-launchd"));
		for (const p of [core?.[1], pid]) if (p) try { process.kill(Number(p), "SIGTERM"); } catch {}
	}
	model.close();
	model.closeAllConnections();
	await sleep(500);
	rmSync(root, { recursive: true, force: true });
}
process.exit(failed ? 1 : 0);
