# The wingtip `/`-verb protocol and the single static GBNF grammar

*The normative spec of what the model may say and how wingtip reads it.*

wingtip's model-facing action language is a set of short `/`-verbs. One assistant response is **zero or more short speech lines followed by exactly one action**, or a **bare speech line** that says something without acting. There is no JSON, no function-calling wrapper and no per-tool schemas: the verbs are terse enough to keep tokens (and the prompt/KV cache) hot, and constrained enough to parse deterministically.

## Grammar-required, with no fallback

- **One static GBNF grammar** (`build/grammar/wingtip.gbnf`, embedded in the binary) is sent as the top-level `grammar` field of **every** action request. There is no "normal" and no "quiet" mode and nothing is switched at runtime: the grammar always gives the model the *option* of speech lines before its action, and the **system prompt** guides judgment about *when* to speak.
- **The server must enforce the grammar.** At startup (and in `wingtip doctor`) wingtip runs two probes against the configured server before any task can start:
  1. a canary request whose grammar admits exactly one string, `WINGTIP-GBNF-OK`, attached to an unrelated question ("Write one sentence about the weather."). A server that enforces grammars can only answer with the canary; a server that ignores the `grammar` field answers the question.
  2. a one-token request carrying wingtip's own grammar, which proves the server's GBNF dialect parses it.
  A server that ignores the field, rejects it, or rejects wingtip's grammar is refused with an actionable error naming the endpoint and what it did. An unreachable server is reported as a connection problem, not as a grammar verdict.
- **Grammar modes: strict by default, one opt-in exception.** The `local-server` and `managed` modes above are the product: grammar always on, verified, no fallback. The opt-in `api` mode (`wingtip init --mode api --base-url URL --model NAME`) exists for users who already have an OpenAI-compatible provider and don't know about `llama-server` — wingtip prints a one-line notice that the endpoint cannot enforce GBNF so syntax reliability depends on the model, and never sends the grammar field.
- **Strict-first parsing everywhere; a narrowly-scoped lenient fallback in api mode.** Every reply is parsed by the strict parser first. In api mode only, a reply the strict parser rejects gets one pass through a lenient recovery parser that fixes exactly the formatting slips a non-grammar model makes (markdown fences, unquoted speech lines, missing quotes around `/I` `/K` `/X` arguments, unquoted `/Q` options). It recovers nothing semantic: more than one action verb, invented verbs, quotes inside arguments and pure prose with no verb are all rejected. A recovered turn is canonicalized back into the strict wire form before it enters the transcript, so the model only ever sees grammar-shaped history; a reply that still does not parse is fed back as a protocol error instead of executed.
- **Endpoints.** The grammar-guaranteed modes end at a llama.cpp-compatible server: `local-server` (your own `llama-server`, optionally on another machine) or `managed` (wingtip downloads and starts `llama-server`). `api_key` exists for an authenticated self-hosted server or an API provider.

## Grammar philosophy

- Speak at meaningful phases: opening an app, navigating to a site, searching, asking a question, escalating (`/T`), finishing (`/D`). Stay silent during routine work: scrolling, minor retries, intermediate clicks. The system prompt says so; the grammar merely allows it.
- Speech and the following verb are separated by **a single space, not a newline**: one token cheaper, and the transcript stays one line per turn. When wingtip echoes an assistant turn back into the transcript it writes the same canonical form, `"speech" /C 500 500`.
- When the grammar reaches an accepting state, llama.cpp forces EOS, so every turn is naturally exactly one action. One action per turn is a core correctness property: **capture → decide → act → settle → re-capture**; the model never queues a burst of actions against a world it can no longer see.
- Numbers are capped at four digits (`[0-9]{1,4}`): nothing the agent does needs more, and a short class is cheaper to enforce while sampling.

## The verbs

Coordinates `x y` are **normalized 0..1000** over the visible screen image as sent to the model; wingtip maps them to physical/logical pixels per backend, correct under HiDPI scaling.

| Verb | Meaning | Notes |
| --- | --- | --- |
| `/C x y` | left click | |
| `/2 x y` | double click | |
| `/R x y` | right click | |
| `/M x y` | move pointer | hover to trigger menus/tooltips before capture |
| `/G x1 y1 x2 y2` | press, drag, release | sliders, file drags, region selection |
| `/S dx dy` | scroll | ±1000 scale; positive dy scrolls down |
| `/I "text"` | type text | literal; use `/K "enter"` for newlines/submit |
| `/K "combo"` | key combo | `enter`, `esc`, `ctrl+alt+t`, `shift+home`, `f5`… |
| `/X "command"` | built-in shell tool | gated: allowlisted commands auto-run, everything else asks |
| `/V` | **peek** | one-shot fresh screenshot: the next turn runs with a newly captured frame instead of a diff-gated one |
| `/W sec` | **watch** | wait until the screen *changes* or `sec` elapses; wakes immediately on interrupt |
| `/P sec` | **pause** | plain interruptible sleep |
| `/Q "q" "a" "b" ["c" ["d"]]` | multiple-choice card | 2–4 clickable options; timeout = no answer |
| `/T` | **think** | triggers a separate reasoning-on request; the reasoned content is retained in context even if the screen shifted meanwhile (the pre-click diff still protects stale clicks) |
| `/D` | **done** | exits the inner task loop back to the always-listening outer loop; interrupts active TTS and speaks the completion line |

Speech text is always quoted and may not contain `"`, a newline or a carriage return (grammar-enforced). A `/` is allowed inside speech — a path or a fraction reads naturally — because a verb is only ever recognized outside quotes, so speech can never be confused with an action. Typed text and command arguments exclude the same three characters; typing text with slashes and apostrophes must work, and wingtip replaces the excluded characters when it echoes such text back.

## The zero-waste vision policy

Frames are the most expensive tokens in the prompt, so the screen-diff gate and the verbs cooperate to send as few as possible:

- **Unchanged frame, no frame.** After every action the capture is diff-gated: an unchanged screen sends no image at all, only a `[screen unchanged]` marker, keeping the server's prompt/KV cache hot.
- **Pure speech ends the task.** A speech-only turn is an answer, not a step: the inner loop exits and the next screenshot waits for the next task.
- **After `/X`, the screen is presumed unchanged.** A shell command changes the world outside the model's view, so the *next* turn is sent with zero screenshots — the model reads the command's output instead of a stale frame — unless it asks to look.
- **`/V` forces a fresh look.** When the model needs eyes — after a wait, a `/X`, or several speech turns — `/V` marks the next turn to run with a newly captured frame, bypassing the diff gate exactly once.

## How a speech-only turn ends

A turn that only talks has no verb. Two designs were considered:

| Design | Wire form | Extra tokens per speech-only turn | Reliability under the grammar |
| --- | --- | --- | --- |
| **A. Bare speech closed by a newline** (chosen) | `"I'm still looking at the page."` + newline | 0 | The grammar forces the newline after the closing quote; the model cannot forget it |
| B. Explicit say-only verb | `"I'm still looking at the page." /E` + newline | 2–3 (space, verb, newline) | Also forced by the grammar |

Both are equally reliable once the server enforces the grammar, because neither terminator can be omitted; B only adds tokens to every conversational turn and one more rule the model has to learn from the transcript. The grammar is therefore:

```
root     ::= message
message  ::= (say " ")* final
final    ::= action | close
close    ::= say "\n"
say      ::= "\"" speech "\""
speech   ::= [^"\n\r]+
action   ::= act-c | act-2 | act-r | act-m | act-i | act-k | act-s
           | act-g | act-x | act-v | act-w | act-p | act-q | act-t | act-d
act-c    ::= "/C " num " " num "\n"
act-2    ::= "/2 " num " " num "\n"
act-r    ::= "/R " num " " num "\n"
act-m    ::= "/M " num " " num "\n"
act-i    ::= "/I " arg "\n"
act-k    ::= "/K " arg "\n"
act-s    ::= "/S " snum " " snum "\n"
act-g    ::= "/G " num " " num " " num " " num "\n"
act-x    ::= "/X " arg "\n"
act-v    ::= "/V\n"
act-w    ::= "/W " sec "\n"
act-p    ::= "/P " sec "\n"
act-q    ::= "/Q " arg " " arg (" " arg)? (" " arg)? "\n"
act-t    ::= "/T\n"
act-d    ::= "/D\n"
arg      ::= "\"" [^\n"]+ "\""
num      ::= [0-9]{1,4}
snum     ::= "-" num | num
sec      ::= [0-9]{1,4}
```

The form stays unambiguous for the parser because of what `speech` excludes: a closing quote followed by a newline can only end a speech-only turn, and a closing quote followed by a space must be followed by another speech line or an action.

## Strict parsing

`internal/protocol.Parse` accepts exactly what the grammar can produce, plus CRLF line endings and trailing whitespace. Everything else is an error:

- prose, Markdown fences or commentary around or after a verb;
- a newline between a speech line and its verb (not in the grammar);
- more than one action in a turn, or content after a complete action;
- fewer than 2 or more than 4 options for `/Q`.

When a turn does not parse, the agent logs the reason, keeps the raw text in the transcript together with a `[protocol error: …]` note so the model can recover, executes nothing, and after three broken turns in a row runs a reasoning pass. On a server that passed the startup probes this path is only reachable if the server's grammar enforcement is broken; wingtip never guesses at what a malformed turn meant.

Coordinates and seconds outside their bounds (`0..1000`, `0..3600`) are clamped to the bound rather than failing the turn.

## Anti-loop guardrail

If the model repeats the exact same action **3 times**, or the screen is unchanged after **3 consecutive post-action captures**, wingtip automatically injects a reasoning pass (a separate unconstrained request whose result is retained in context) and feeds the fresh frame, breaking the loop.

## Compaction contract (context)

wingtip never rewrites context per-turn (cache preservation). When the prompt reaches ~80% of the configured context window it performs an explicit compaction pass through the same server, with the grammar lifted for that one request, strictly:

```
GOAL:  <the user's objective>
DONE:  <executed actions / shell outputs — nothing is ever re-run>
STATE: <what is currently visible/open on screen>
OPEN:  <remaining steps or pending questions>
```

Older turns are replaced by the compacted block; the newest live screenshot is preserved. `[screen unchanged]` markers keep unchanged frames out of the transcript entirely. The size is measured with the **token count the server reports** for the request it just answered (llama-server reports it in the final streaming chunk), plus an estimate for the few messages appended since; without a reported count the whole transcript is estimated from its characters (about four characters per token, plus a fixed cost per image). Compaction can therefore repeat in a long task, but at most once every eight turns, so a summary that fails to shrink the transcript cannot trigger a loop.
