# ycode presets

A preset is a named bundle of tools, skills, extensions and a system-prompt change. A session
picks one when it starts.

## Where presets live

- User: `presets.json` in the ycode agent directory (the folder that contains `guides/`).
- Project: `<project>/.ycode/presets.json`. It wins when both files define the same id.

Each file is a JSON object keyed by preset id:

```json
{
  "logo-design": {
    "description": "Logo work",
    "base": "forge",
    "tools": ["read", "write", "bash"],
    "skills": ["brandkit"],
    "extensions": [],
    "prompt": { "mode": "append", "text": "You are helping with logo design." }
  }
}
```

## Fields

| Field | Meaning |
|---|---|
| `description` | One line shown in the lists |
| `base` | Built-in preset to start from: `forge`, `bare` or `workshop`. Not another custom preset |
| `tools` | Tool names, built-in (`read`, `bash`, `edit`, `write`, `grep`, `find`, `ls`) or from extensions |
| `skills` | Skill names |
| `extensions` | Extension names: the file name without its suffix, or the folder name for `index.ts` |
| `prompt` | `mode` is `append` (add after the base prompt) or `replace` (use only this text) |

Leaving a field out inherits it from the base. An empty list `[]` means none. If `tools` is set,
it must also name the tools that extensions provide, or they are switched off.

Built-in ids (`forge`, `bare`, `workshop`) can't be redefined.

## When changes apply

A session keeps its own full copy of its preset, so editing the file never changes a running
session, and `/reload` doesn't either. To use a new or edited preset, start a new session:

- `ycode --preset <id>`
- `/preset <id>` or alt+p, only before the session's first message
- `/presets` to browse, create, edit and delete
- the "Default preset" item in `/settings`
