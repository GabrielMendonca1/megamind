import { spawn } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { createBashTool } from "@earendil-works/pi-coding-agent";

// The only shell of a team's session. mm wrote what it may reach before the
// session began; `mm box` applies it to the process that becomes the command.
export default function (pi: any) {
	const { mm, policy, dir, groups, budget } = JSON.parse(readFileSync(process.env.MEGAMIND_TEAM_SHELL!, "utf8"));
	// mm closes a session at its limit. While mm is stopped nobody else looks, so
	// the session holds the same limit itself, after each answer is on disk.
	const hold = (_event: any, ctx: any) => {
		let spent = 0; // as mm counts (teamCost), summaries too
		for (const entry of ctx.sessionManager.getEntries()) spent += (entry.message?.usage?.cost?.total ?? 0) + (entry.usage?.cost?.total ?? 0);
		if (budget > 0 && spent >= budget) { ctx.abort(); ctx.shutdown(); }
	};
	pi.on("turn_end", hold);
	pi.on("session_compact", hold);
	// For mm, which ends with the run what a command left in the background. A
	// group that is empty is forgotten: its number may become somebody else's.
	const left = new Map<number, number>();
	const save = () => writeFileSync(groups, [...left].map(([pid, began]) => `${pid} ${began}\n`).join(""));
	pi.registerTool(createBashTool(dir, {
		operations: {
			exec: (command: string, _cwd: string, { onData, signal, timeout }: any) => new Promise((done, fail) => {
				if (signal?.aborted) return fail(new Error("aborted"));
				const child = spawn(mm, ["box", policy, dir, "--", "/bin/bash", "-c", command], { cwd: dir, detached: true, stdio: ["ignore", "pipe", "pipe"] });
				if (child.pid) { left.set(child.pid, Date.now()); save(); }
				const limit = timeout ?? 600;
				let late = false;
				const kill = () => { try { process.kill(-child.pid!, "SIGKILL"); } catch { /* it ended */ } };
				const timer = setTimeout(() => { late = true; kill(); }, limit * 1000);
				signal?.addEventListener("abort", kill, { once: true });
				child.stdout.on("data", onData);
				child.stderr.on("data", onData);
				const end = () => {
					clearTimeout(timer);
					signal?.removeEventListener("abort", kill);
					for (const pid of left.keys()) try { process.kill(-pid, 0); } catch { left.delete(pid); }
					save();
				};
				child.on("error", (error) => { end(); fail(error); });
				child.on("close", (exitCode) => {
					end();
					if (signal?.aborted) fail(new Error("aborted"));
					else if (late) fail(new Error(`timeout:${limit}`));
					else done({ exitCode: exitCode ?? 1 });
				});
			}),
		},
	} as any));
}
