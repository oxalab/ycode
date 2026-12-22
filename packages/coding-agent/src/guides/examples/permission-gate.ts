// Blocks dangerous bash commands before they run. The handler must decide
// synchronously: an async handler's result is ignored, so the call would run.
export default function (pi: any) {
  const dangerous = [/\brm\s+-\w*r/, /\bsudo\b/, /\bgit\s+push\b.*--force/];

  pi.on("tool_call", (event: any, ctx: any) => {
    if (event.toolName !== "bash") return undefined;
    const command = String((event.args && event.args.command) || "");
    for (const pattern of dangerous) {
      if (pattern.test(command)) {
        return { block: true, reason: "Blocked by permission-gate: " + command };
      }
    }
    return undefined;
  });
}
