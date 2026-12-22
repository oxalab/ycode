# ycode extensions

An extension is one TypeScript file that adds tools, slash commands, event handlers or providers.
ycode is a port of pi, but it supports only part of pi's extension API. This page covers
everything ycode supports. If something isn't here, assume it doesn't work.

## Rules that are easy to get wrong

1. **Tool `execute` must not be `async`** and must not return a promise. ycode doesn't wait for
   it, and the model gets an empty result. No error is shown.
2. **Event handlers that return a decision must not be `async`** either. An async `tool_call`
   handler can't block a call, so it can't ask the user first.
3. **No imports.** `import x from "..."` and `require` fail at load. Only `import type` is fine,
   because it is erased. Put everything in one file.
4. **No Node or browser APIs:** no `fs`, `process`, `Buffer`, `fetch` or `URL`. Use `pi.exec` to
   run programs for file, network or other system work.
5. **Tool parameters are plain JSON Schema objects.** TypeBox isn't available.
6. **Use `.ts`.** A `.js` file isn't transpiled, so `export default` fails there.

## Files

```ts
export default function (pi: any) {
  // register things here
}
```

ycode loads extensions from:

- `<project>/.ycode/extensions/` for one project
- `extensions/` in the ycode agent directory (the folder that contains `guides/`) for all projects
- `-e <path>` on the command line

In those folders each `.ts` file is one extension. A subfolder is an extension if it has an
`index.ts`, or a `package.json` with `{"ycode": {"extensions": ["./main.ts"]}}`. Don't put an
`index.ts` directly in `extensions/`: it would be loaded instead of all the others.

Run `/reload` to load new or changed extensions. Load errors are listed there. At startup a broken
extension stops ycode, so if that happens start with `ycode --no-extensions` and fix the file.

A session's preset can limit which extensions and tools are active. `bare` loads none.

## The `pi` object

| Method | Use |
|---|---|
| `pi.registerTool(def)` | Add a tool the model can call |
| `pi.registerCommand(name, { description, handler })` | Add `/name`. `handler(args, ctx)`; `args` is one string. May be async |
| `pi.on(event, handler)` | Handle an event. `handler(event, ctx)` |
| `pi.exec(command, args, opts?)` | Run a program and wait. Returns `{ stdout, stderr, code, killed }` directly, not a promise |
| `pi.registerFlag(name, { description, type, default })` | Add a `--name` option. `type` is `"boolean"` or `"string"` |
| `pi.getFlag(name)` | Read a flag. Call it inside handlers, not while loading |
| `pi.registerProvider(name, config)` | Add a model provider: `{ name, baseUrl, api, models: [{ id, name, contextWindow, maxTokens }] }` |
| `pi.unregisterProvider(name)` | Remove a provider |
| `pi.sendMessage(text)` | Add context that is sent along with the user's next message |

`pi.exec` takes the program and its arguments separately, with no shell. For pipes or shell
built-ins run a shell yourself: `pi.exec("bash", ["-c", "..."])`, or `cmd.exe` with `["/c", ...]`
on Windows. `opts` can hold `cwd`, `timeout` in milliseconds, and `signal`.

These exist but should not be used:

| Method | Problem |
|---|---|
| `pi.registerShortcut` | Accepted, but the key never triggers |
| `pi.registerMessageRenderer` | Accepted, but the renderer is never called |
| `pi.sendUserMessage` | Can freeze ycode, because the turn runs while the extension is locked |

## Tools

```ts
pi.registerTool({
  name: "word_count",            // what the model calls
  label: "Word count",           // shown to the user
  description: "Count words",    // tells the model when to use it
  promptSnippet: "Count words",  // optional one-liner for the prompt's tool list
  promptGuidelines: ["..."],     // optional extra prompt bullets
  parameters: { type: "object", properties: { text: { type: "string" } }, required: ["text"] },
  execute(toolCallId, params, signal, onUpdate, ctx) {
    const n = params.text.split(/\s+/).filter((w) => w !== "").length;
    return { content: [{ type: "text", text: String(n) }], details: { n } };
  },
});
```

- Return `{ content: [{ type: "text", text }], details? }`. Only text content is supported.
- Throw an `Error` to report failure to the model.
- `signal.aborted` tells you if the user cancelled. Pass `signal` to `pi.exec`.
- `onUpdate` is always `null`, so there is no streaming output.

## `ctx`

These are plain values, not functions:

`ctx.cwd`, `ctx.hasUI`, `ctx.isIdle`, `ctx.hasPendingMessages`, `ctx.model`, `ctx.contextUsage`,
`ctx.systemPrompt`, `ctx.signal` (only during a turn).

Actions: `ctx.abort()`, `ctx.compact()`, `ctx.shutdown()`.

Only in command handlers, and all return promises: `ctx.waitForIdle()`, `ctx.newSession()`,
`ctx.fork(entryId)`, `ctx.navigateTree(id)`, `ctx.switchSession(path)`, `ctx.reload()`.

## `ctx.ui`

| Method | Result |
|---|---|
| `ctx.ui.notify(message, level?)` | Line in the chat. `level`: `"info"`, `"warning"`, `"error"` |
| `ctx.ui.status(key, text)` | Footer text. There is one slot, so the latest wins |
| `ctx.ui.select(title, options, opts?)` | Promise of the chosen **index**, or `-1` if cancelled |
| `ctx.ui.confirm(title, message, opts?)` | Promise of `true` or `false` |
| `ctx.ui.input(title, placeholder?, opts?)` | Promise of the text |
| `ctx.ui.editor(title, prefill?)` | Promise of the text, multi-line |

`opts` can hold `timeout` in milliseconds. The four dialogs need `await`, so use them in command
handlers only.

## Events

Events whose return value counts (synchronous handlers only):

| Event | Fields | Return |
|---|---|---|
| `tool_call` | `toolName`, `toolCallId`, `args` | `{ block: true, reason }` stops the call |
| `session_before_switch` | `reason`, `targetSessionFile` | `{ cancel: true }` |
| `session_before_fork` | `entryId`, `position` | `{ cancel: true }` |
| `session_before_compact` | `preparation`, `branchEntries`, `customInstructions` | `{ cancel: true }` or `{ compaction: { summary, firstKeptEntryId, tokensBefore } }` |

Events you can only observe. Don't return anything from these:

| Event | Fields |
|---|---|
| `session_start` | `reason`: `startup`, `new`, `resume`, `fork` or `reload` |
| `session_compact` | `compactionEntry`, `fromExtension` |
| `input` | `text`, `images`, `inputSource` |
| `before_agent_start` | `prompt`, `images`, `systemPrompt` |
| `agent_start` | none |
| `agent_end` | `messages` |
| `turn_start` | `turnIndex` |
| `turn_end` | `turnIndex`, `message` |
| `message_start`, `message_update`, `message_end` | `message` |
| `tool_execution_start` | `toolName`, `toolCallId`, `args` |
| `tool_execution_update` | the same, plus `partialResult` |
| `tool_execution_end` | `toolName`, `toolCallId`, `result`, `isError` |
| `tool_result` | `toolName`, `toolCallId`, `args`, `result`, `isError` |
| `model_select` | `model`, `previousModel`, `source` |
| `thinking_level_select` | `level`, `previousLevel` |

Unlike pi, tool arguments are in `event.args`, not `event.input`. Rewriting input, prompts,
messages or tool results from a handler isn't supported. `session_shutdown` and `user_bash` never
reach handlers.

## Examples

- `examples/hello-tool.ts`: the smallest tool
- `examples/git-status-tool.ts`: a tool that runs a program
- `examples/command-with-dialog.ts`: a slash command with a dialog
- `examples/permission-gate.ts`: block dangerous commands
