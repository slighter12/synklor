// Synklor tool bridge for Pi. It registers the tools of the current session and
// forwards each call to `synklor tool <name>`, which enforces the sandbox, the
// role permissions and the audit log. The model gets no other tool.
import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";

const { bin, session, tools } = JSON.parse(readFileSync(process.env.SYNKLOR_BRIDGE_CONFIG, "utf8"));

function callTool(name, args, signal) {
  return new Promise((resolve, reject) => {
    const child = spawn(bin, ["tool", name], {
      // Explicit environment: the bridge must not pass Pi's credentials on.
      env: { PATH: process.env.PATH, HOME: process.env.HOME, SYNKLOR_TOOL_SESSION: session },
      stdio: ["pipe", "pipe", "pipe"],
      signal,
    });
    let out = "";
    let err = "";
    child.stdout.setEncoding("utf8").on("data", (d) => (out += d));
    child.stderr.setEncoding("utf8").on("data", (d) => (err += d));
    child.on("error", reject);
    child.stdin.on("error", reject);
    child.on("close", (code) => {
      if (code !== 0) return reject(new Error(`synklor tool ${name} failed: ${err.trim()}`));
      try {
        resolve(JSON.parse(out));
      } catch (e) {
        reject(e);
      }
    });
    child.stdin.end(JSON.stringify(args));
  });
}

export default function (pi) {
  // Pi may run the tool calls of one message in parallel; a turn ends with the
  // first terminal call, so the bridge keeps them in order.
  let queue = Promise.resolve();
  for (const tool of tools) {
    pi.registerTool({
      name: tool.name,
      label: tool.name,
      description: tool.description,
      parameters: tool.schema,
      execute(_id, params, signal) {
        const run = queue.then(() => callTool(tool.name, params, signal));
        queue = run.catch(() => {});
        return run.then((r) => ({
          content: [{ type: "text", text: r.text }],
          details: {},
          isError: r.is_error,
          terminate: r.done,
        }));
      },
    });
  }
}
