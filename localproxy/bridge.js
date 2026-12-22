// Runs only inside the personal PC's ego-browser embedded Node runtime.
// Output is a closed set of control events. Never print page data or errors.
const readline = await import("node:readline");
const name = "__ACC_NAMESPACE__";
let task, stopping = false, manual = false, busy = false;
const emit = mode => console.log(JSON.stringify({ mode }));
async function stop() {
  if (stopping) return;
  stopping = true;
  try {
    // Never reclaim a human-owned TaskSpace during detach/shutdown.
    if (task && !manual) await task.finish({ keep: [] });
    emit("stopped");
    process.exit(0);
  } catch { emit("failed"); process.exit(1); }
}
try {
  task = await taskSpace(name);
  if (![task.handOff, task.waitForControl, task.finish].every(method => typeof method === "function")) throw Error();
  emit("agent");
  const lines = readline.createInterface({ input: process.stdin });
  lines.on("close", () => { void stop(); });
  process.on("SIGTERM", () => { void stop(); });
  process.on("SIGINT", () => { void stop(); });
  lines.on("line", async line => {
    try {
      const request = JSON.parse(line);
      if (request.action === "stop") { await stop(); return; }
      if (stopping || busy || request.action !== "handoff") return;
      busy = true;
      // Mark manual before awaiting handOff: if shutdown races it, retain the
      // space for the person instead of finishing an ownership-uncertain task.
      manual = true;
      await task.handOff();
      if (stopping) return;
      emit("manual");
      // Only the user's SDK handback resumes the agent. No forced takeover.
      await task.waitForControl({ interval: 1000, timeout: 600000 });
      if (stopping) return;
      manual = false;
      emit("agent");
      busy = false;
    } catch { emit("failed"); await stop(); }
  });
} catch { emit("failed"); process.exit(1); }
