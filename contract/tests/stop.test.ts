import { expect, test } from "bun:test";
import { spawn } from "node:child_process";

// A test that is killed runs no afterAll: its server ends all the same, or each
// stopped run leaves one behind for hours.
test("a test that is killed leaves no server", async () => {
  const script = `import { Hub } from "./hub.ts"; const hub = await Hub.start(); console.log("pid " + hub.pid); await Bun.sleep(600_000);`;
  const child = spawn(process.execPath, ["-e", script], { cwd: import.meta.dir, stdio: ["ignore", "pipe", "inherit"] });
  const server = await new Promise<number>((resolve, reject) => {
    let out = "";
    child.stdout.on("data", (part) => {
      const pid = (out += part).match(/pid (\d+)\n/);
      if (pid) resolve(Number(pid[1]));
    });
    child.once("exit", (code) => reject(new Error(`no server: ${code}`)));
  });
  const alive = () => {
    try { return process.kill(server, 0); } catch { return false; }
  };
  expect(alive()).toBe(true);
  child.kill("SIGKILL");
  try {
    for (const end = Date.now() + 15_000; alive() && Date.now() < end; ) await Bun.sleep(50);
    expect(alive()).toBe(false);
  } finally {
    if (alive()) process.kill(server, "SIGKILL");
  }
}, 60_000);
