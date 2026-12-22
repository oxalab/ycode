# ycode extensions

An extension is one TypeScript file that adds tools, slash commands, event handlers or providers.
ycode is a port of pi, but it supports only part of pi's extension API. This page covers
everything ycode supports. If something isn't here, assume it doesn't work.

## Rules that are easy to get wrong

1. **`async` works** for tools, event handlers and commands. ycode waits for a tool's or a
   handler's promise, and a rejection counts as an error. An event handler that never finishes
   holds up later events until the user aborts, so always let it settle.
2. **Change things by returning them.** Handlers get a copy of the event, so assigning to
   `event.input` or `event.message` does nothing, unlike in pi. The tables under "Events" list
   what each handler can return.
3. **No imports.** `import x from "..."` and `require` fail at load. Only `import type` is fine,
   because it is erased. Put everything in one file.
4. **No Node or browser APIs:** no `fs`, `process`, `Buffer`, `fetch` or `URL`. Use `pi.exec` to
   run programs for file, network or other system work. `setTimeout`, `setInterval` and their
   `clear` functions do work.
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
| `pi.sendUserMessage(text)` | Send a message as if the user typed it, which starts a turn. Returns at once; the turn runs in the background |

`pi.exec` takes the program and its arguments separately, with no shell. For pipes or shell
built-ins run a shell yourself: `pi.exec("bash", ["-c", "..."])`, or `cmd.exe` with `["/c", ...]`
on Windows. `opts` can hold `cwd`, `timeout` in milliseconds, and `signal`.

These exist but should not be used:

| Method | Problem |
|---|---|
| `pi.registerShortcut` | Accepted, but the key never triggers |
| `pi.registerMessageRenderer` | Accepted, but the renderer is never called |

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

- Return `{ content: [{ type: "text", text }], details? }`, or a promise of it. Only text content
  is supported.
- Throw an `Error` to report failure to the model.
- `signal.aborted` tells you if the user cancelled, and `signal.addEventListener("abort", fn)`
  runs `fn` when they do. Pass `signal` to `pi.exec`. After a cancel ycode stops waiting, and
  whatever the tool returns later is dropped.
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

`opts` can hold `timeout` in milliseconds. The four dialogs need `await`. They work in commands,
tools and event handlers. Without a UI (`ctx.hasUI` is false, as in print mode) nobody can answer:
`confirm` gives `false` and `select` gives `-1`. All other extension code waits while a dialog
is open.

## Events

Events whose return value counts. Return nothing to leave things as they are:

| Event | Fields | Return |
|---|---|---|
| `input` | `text`, `images`, `source` | `{ action: "transform", text, images? }` replaces the input, `{ action: "handled" }` swallows it |
| `before_agent_start` | `prompt`, `images`, `systemPrompt` | `{ systemPrompt }` for this prompt only, `{ message: { customType, content, display } }` to add a message, or both |
| `context` | `messages` | `{ messages }`: what the model is sent this time. The session keeps the originals |
| `before_provider_request` | `payload` | The new payload itself. Its shape depends on the provider |
| `tool_call` | `toolName`, `toolCallId`, `input` | `{ block: true, reason }` stops the call. A handler that throws also stops it |
| `tool_result` | `toolName`, `toolCallId`, `input`, `content`, `details`, `isError` | Any of `{ content, details, isError }` |
| `message_end` | `message` | `{ message }` with the same `role` replaces it everywhere |
| `resources_discover` | `cwd`, `reason` | `{ skillPaths, promptPaths, themePaths }`, each a list of absolute paths |
| `session_before_switch` | `reason`, `targetSessionFile` | `{ cancel: true }` |
| `session_before_fork` | `entryId`, `position` | `{ cancel: true }` |
| `session_before_compact` | `preparation`, `branchEntries`, `customInstructions` | `{ cancel: true }` or `{ compaction: { summary, firstKeptEntryId, tokensBefore } }` |

Events you can only observe. Don't return anything from these:

| Event | Fields |
|---|---|
| `session_start` | `reason`: `startup`, `new`, `resume`, `fork` or `reload` |
| `session_compact` | `compactionEntry`, `fromExtension` |
| `agent_start` | none |
| `agent_end` | `messages` |
| `turn_start` | `turnIndex` |
| `turn_end` | `turnIndex`, `message` |
| `message_start`, `message_update` | `message` |
| `tool_execution_start` | `toolName`, `toolCallId`, `args` |
| `tool_execution_update` | the same, plus `partialResult` |
| `tool_execution_end` | `toolName`, `toolCallId`, `result`, `isError` |
| `model_select` | `model`, `previousModel`, `source` |
| `thinking_level_select` | `level`, `previousLevel` |

If several handlers change the same thing, each sees the result of the one before. A returned
message or content block ycode can't read is reported as an extension error, and the original is
kept.

A message has a `role` and `content`, a list of blocks such as `{ type: "text", text }`. Roles are
`user`, `assistant`, `tool` (pi's `toolResult`, also accepted), and `custom` for messages added by
extensions.

`event.args` is the same as `event.input` in `tool_call` and `tool_result`. `session_shutdown` and
`user_bash` never reach handlers.

## Examples

- `examples/hello-tool.ts`: the smallest tool
- `examples/git-status-tool.ts`: a tool that runs a program
- `examples/command-with-dialog.ts`: a slash command with a dialog
- `examples/permission-gate.ts`: ask before dangerous commands run
