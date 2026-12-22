// Asks before a dangerous bash command runs. ycode waits for the answer. With
// no UI to ask in, confirm gives false, so the command is blocked.
export default function (pi: any) {
  const dangerous = [/\brm\s+-\w*r/, /\bsudo\b/, /\bgit\s+push\b.*--force/];

  pi.on("tool_call", async (event: any, ctx: any) => {
    if (event.toolName !== "bash") return undefined;
    const command = String((event.input && event.input.command) || "");
    for (const pattern of dangerous) {
      if (pattern.test(command)) {
        const allowed = await ctx.ui.confirm("Dangerous command", "Run this? " + command);
        if (!allowed) {
          return { block: true, reason: "Blocked by permission-gate: " + command };
        }
        return undefined;
      }
    }
    return undefined;
  });
}
