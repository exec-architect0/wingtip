# Skills, notes, personality & memory

wingtip's extensibility is deliberately lean: Markdown files you own, a one-line index in the prompt, full content loaded on demand. No MCP servers, no web_search tool — the agent uses your browser and the gated `@X` shell like a power user would.

## Skills — `~/.config/wingtip/skills/*.md`

A skill is a Markdown playbook. Front matter (optional) gives it a title:

```markdown
---
title: Firefox cheap-flights search
---
1. Open Firefox (super key, type "firefox", enter).
2. In the address bar type: https://www.google.com/flights
3. ...
```

wingtip lists every skill as one line in the system prompt ("Skill: Firefox cheap-flights search"). When the model needs the full content it reads it through the shell gate — `@X "cat ~/.config/wingtip/skills/<file>.md"` is **auto-approved** (it is a read, and the file is not a credential store; see docs/shell-gate.md), so no confirmation is needed, and the content lands in context as a tool result.

## Notes — `~/.config/wingtip/notes/*.md`

Persistent knowledge ("my VPN endpoint is …", "the build machine is …"). Also one-line indexed; also readable via the auto-approved `cat` within the notes directory.

## Personality — `~/.config/wingtip/personality.md`

Free-form style/voice guidance appended to the system prompt ("Be terse. Dry humor. Never exclaim."). Keep it short — it rides along every request.

## Persistent memory

Task summaries (`GOAL/DONE/STATE/OPEN` compacted outcomes of finished tasks) are stored under `~/.local/share/wingtip/memory/` and indexed by one line each in the system prompt; the model can page them in on demand with the same auto-approved read. Nothing about you is uploaded anywhere unless you chose a cloud mode; local mode keeps every byte on your disk.

## Why no MCP / no web_search

The `@X` shell plus Markdown skills cover real-world extensibility with zero daemon bloat: a "skill" is just knowledge of how to use tools you already have. If you want a search engine, the model opens your browser and searches — visibly, on your screen, like you would.
