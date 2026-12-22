// Runs a program with pi.exec. exec is synchronous and never throws for a
// failing program: check `code`.
export default function (pi: any) {
  pi.registerTool({
    name: "git_status",
    label: "Git status",
    description: "Show the current branch and changed files of the project",
    promptSnippet: "Show the git branch and changed files",
    parameters: { type: "object", properties: {} },
    execute(toolCallId: string, params: any, signal: any, onUpdate: null, ctx: any) {
      const result = pi.exec("git", ["status", "--short", "--branch"], {
        cwd: ctx.cwd,
        timeout: 10000,
        signal: signal,
      });
      if (result.code !== 0) {
        // A thrown error is reported to the model as a failed tool call.
        throw new Error("git status failed: " + result.stderr);
      }
      return { content: [{ type: "text", text: result.stdout }] };
    },
  });
}
