import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { createBashTool } from "@earendil-works/pi-coding-agent";

// The only shell of a team's session. mm wrote what it may reach before the
// session began; `mm box` applies it to the process that becomes the command.
export default function (pi: any) {
	const { mm, policy, dir } = JSON.parse(readFileSync(process.env.MEGAMIND_TEAM_SHELL!, "utf8"));
	pi.registerTool(createBashTool(dir, {
		operations: {
			exec: (command: string, _cwd: string, { onData, signal, timeout }: any) => new Promise((done, fail) => {
				if (signal?.aborted) return fail(new Error("aborted"));
				const child = spawn(mm, ["box", policy, dir, "--", "/bin/bash", "-c", command], { cwd: dir, detached: true, stdio: ["ignore", "pipe", "pipe"] });
				const limit = timeout ?? 600;
				let late = false;
				const kill = () => { try { process.kill(-child.pid!, "SIGKILL"); } catch { /* it ended */ } };
				const timer = setTimeout(() => { late = true; kill(); }, limit * 1000);
				signal?.addEventListener("abort", kill, { once: true });
				child.stdout.on("data", onData);
				child.stderr.on("data", onData);
				const end = () => { clearTimeout(timer); signal?.removeEventListener("abort", kill); };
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
