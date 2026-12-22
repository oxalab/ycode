// A tool the model can call. `execute` may also be async: ycode waits for the
// promise, and a rejection is reported to the model as a failed call.
export default function (pi: any) {
  pi.registerTool({
    name: "hello",
    label: "Hello",
    description: "Greet someone by name",
    promptSnippet: "Greet someone by name",
    parameters: {
      type: "object",
      properties: { name: { type: "string", description: "Who to greet" } },
      required: ["name"],
    },
    execute(toolCallId: string, params: any, signal: any, onUpdate: null, ctx: any) {
      return {
        content: [{ type: "text", text: "Hello, " + params.name + "!" }],
        details: { greeted: params.name },
      };
    },
  });
}
