# The wingtip `@`-verb protocol and the single static GBNF grammar

*Version 0.1.0 — the normative spec.*

wingtip's model-facing action language is a set of short `@`-verbs. One assistant response = an **optional short speech line** followed by **exactly one action** (or a speech-only "closing line"). There is deliberately no JSON, no function-calling wrapper, no per-tool schemas: the verbs are terse enough to keep tokens (and prompt/KV caches) hot, and constrained enough to parse deterministically.

## Grammar philosophy

- **One single static GBNF file** (`build/grammar/wingtip.gbnf`) is used for *every* request to llama.cpp-compatible servers. There are no "normal" and "quiet" modes and no dynamic grammar switching — the grammar always gives the model the *option* of a short `"..."` speech line before its action, and the **system prompt** guides judgment about *when* to speak:
  - speak at meaningful phases: opening an app, navigating to a site, searching, asking a question, escalating (`@T`), finishing (`@D`);
  - stay silent during routine work: scrolling, minor retries, intermediate clicks.
- Speech and the following verb are separated by **a single space, not a newline** — one token cheaper, and the wingtip parser is lenient: a stray newline after the closing quote (common when no grammar enforcement exists, e.g. cloud endpoints) is tolerated. This is the "auto-inject `\n@`" trick in reverse: instead of forcing the model to emit separator tokens, wingtip's parser accepts both forms, and when *wingtip itself* echoes the assistant turn back into the transcript it writes `"speech" @C 500 500` — canonical, minimal.
- When the grammar reaches an accepting state, llama.cpp forces EOS — so every turn is naturally exactly one action. One action per turn is a core correctness property: **capture → decide → act → settle → re-capture**; the model never queues a burst of actions against a world it can no longer see.

## The verbs

Coordinates `x y` are **normalized 0..1000** over the visible screen image as sent to the model; wingtip maps them to physical/logical pixels per backend, correct under HiDPI scaling.

| Verb | Meaning | Notes |
| --- | --- | --- |
| `@C x y` | left click | |
| `@2 x y` | double click | |
| `@R x y` | right click | |
| `@M x y` | move pointer | hover to trigger menus/tooltips before capture |
| `@G x1 y1 x2 y2` | press, drag, release | sliders, file drags, region selection |
| `@S dx dy` | scroll | ±1000 scale; positive dy scrolls down |
| `@I "text"` | type text | literal; use `@K "enter"` for newlines/submit |
| `@K "combo"` | key combo | `enter`, `esc`, `ctrl+alt+t`, `shift+home`, `f5`… |
| `@X "command"` | built-in shell tool | gated: allowlist auto-runs, everything else asks |
| `@W sec` | **watch** | wait until the screen *changes* or `sec` elapses; wakes immediately on interrupt |
| `@P sec` | **pause** | plain interruptible sleep |
| `@Q "q" "a" "b" ["c" "d"]` | multiple-choice card | 2–4 clickable options rendered in the chat UI; timeout = no answer |
| `@T` | **think** | triggers a separate reasoning-on request; the reasoned content is retained in context even if the screen shifted meanwhile (the pre-click diff still protects stale clicks) |
| `@D` | **done** | exits the inner task loop back to the always-listening outer loop; interrupts active TTS and speaks the completion line |

Speech lines `"..."` may not contain `"`, newline, or `@` (grammar-enforced) so a speech line can never be confused with a verb. Typed text and command arguments may contain `@` and apostrophes (only `"` and newline are excluded).

## Grammar (exact)

See `build/grammar/wingtip.gbnf` (embedded into the binary via `go:embed`). Normalized summary:

```
root     ::= message
message  ::= (say " ")* final
final    ::= action | close
close    ::= say "\n"          # pure-speech turn end
say      ::= "\"" speech "\""
speech   ::= [^"\n@]+
action   ::= act-c | act-2 | act-r | act-m | act-i | act-k | act-s
           | act-g | act-x | act-w | act-p | act-q | act-t | act-d
act-c    ::= "@C " num " " num "\n"      # ... etc, per file
```

`num` and `sec` are digit strings; the Go parser validates `0..1000` and seconds bounds, clamping with a logged warning rather than failing the turn.

## Anti-loop guardrail

If the model repeats the exact same action **3 times**, or the screen is unchanged after **3 consecutive post-action captures**, wingtip automatically injects a `@T` reasoning pass (a separate reasoning-on request whose result is retained in context) and feeds the fresh frame, breaking the loop.

## Fallback parser (cloud endpoints)

Cloud endpoints don't accept GBNF, so the server-side grammar is omitted and the response is parsed with a tolerant scanner:

1. Strip markdown fences/backticks.
2. Speech lines: quoted runs matching the say pattern.
3. The first well-formed verb line (see the regex table in `internal/protocol/fallback.go`) wins; trailing prose after the verb is ignored.
4. Out-of-range coordinates are clamped and logged.

## Compaction contract (context)

wingtip never rewrites context per-turn (cache preservation). At ~80% of the configured context window it performs **one** explicit compaction pass through the same configured server, strictly:

```
GOAL:  <the user's objective>
DONE:  <executed actions / shell outputs — nothing is ever re-run>
STATE: <what is currently visible/open on screen>
OPEN:  <remaining steps or pending questions>
```

Older turns are replaced by the compacted block; the last 1–2 live screenshots and recent turns are preserved. `[screen unchanged]` markers keep unchanged frames out of the transcript entirely.
