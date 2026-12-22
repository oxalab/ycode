// A tool the model can call. `execute` must be a plain (not async) function:
// ycode does not wait for a promise, so an async execute returns nothing.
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
