# wingtip architecture

*Version 0.2.0.*

## The two independent loops

```
┌──────────────────────────────────────────────────────────────────┐
│ OUTER LOOP (always on — never exits when a task finishes)          │
│  · listens: mic/VAD, chat box, hotkeys, timers                     │
│  · owns: personality, memory, skills/notes index, TTS router      │
│  · spawns/cancels inner loops; handles interrupts (barge-in)      │
└─────────┬────────────────────────────────────────────────────────┘
          │ task = objective + seed context
          ▼
┌──────────────────────────────────────────────────────────────────┐
│ INNER LOOP (task loop — runs only while a task is active)         │
│  capture → screen-diff gate → stream LLM → parse →                │
│  [pre-click diff check] → execute action → settle → repeat        │
│  exits on /D, task failure, or cancel                              │
└──────────────────────────────────────────────────────────────────┘
```

Both loops are goroutine groups under `context.Context`; cancellation is race-free and instant (the HTTP stream abort, `/W`/`/P` timers, and TTS all watch the same context).

- **Action-before-settle:** after firing an action, wingtip waits a 150–300 ms settle window (or until 2 quick consecutive frames match) before the next capture — animations and page fades are not misread as failed clicks.
- **Pre-click diff (observation-bound action):** before a click, the exact target box is re-diffed against the frame the model saw. Changed → the click is cancelled, the model is told the screen moved, and gets a fresh frame.
- **Hardware takeover guard:** real human mouse/keyboard activity (evdev `/dev/input/event*`, X11 fallback) pauses the inner loop *instantly*; it never fights the user for the cursor. Resumption is explicit (user resumes in the pill/chat).

## Screen-diff gating

Frames are downsampled to a 160×100 grayscale thumbnail:

1. wingtip's own tooltip/overlay rectangle is masked out (status text never triggers false diffs),
2. a small pixel-diff threshold ignores blinking cursors/clocks, and a cooldown suppresses animated content,
3. unchanged frames are not sent at all — a `[screen unchanged]` marker goes in the transcript, keeping prompt caches hot for local *and* cloud inference.

## Context management

- Last 1–2 screenshots as live images only.
- No per-turn rewrites (KV-cache friendly).
- At ~80% of the context window: one explicit compaction pass (GOAL/DONE/STATE/OPEN — see `docs/protocol.md`), preserving recent turns + live frames.

## Package layout

```
cmd/wingtip          CLI entry (run, doctor, init, update, uninstall, voice)
internal/protocol    strict /-verb parser + the embedded GBNF grammar
internal/llm         OpenAI-compatible streaming client (vision parts, grammar, /T)
internal/agent       outer/inner loops, anti-loop, /T /D /W /P, compaction
internal/diff        thumbnailing, masking, thresholds, change detection
internal/shell       /X gate: shell lexer, read-only binaries, argument policies, credential paths, runner
internal/capture     CaptureBackend: x11-shm, wayland screencopy/ext-image-copy, portal
internal/input       InputBackend: xtest, uinput, portal RemoteDesktop
internal/overlay     OverlayBackend: X11 override-redirect tooltip, Wayland layer-shell/xdg
internal/takeover    evdev + X11 XRecord hardware takeover monitors
internal/voice       VAD, STT (sherpa-onnx), TTS (piper), in-app AEC, barge-in
internal/ui          GTK chat/pill/choice-cards (build tag gtk, purego dlopen) + TUI fallback; the speech router
internal/bus         typed event bus connecting loops, UI, voice
internal/platform    session/compositor/DPI detection; wingtip doctor
internal/config      3-mode inference config + first-run wizard
internal/llamacpp    managed llama-server launcher (GGUF/mmproj/LoRA/-c 16384)
internal/update      atomic self-updater (GitHub Release, SHA256SUMS, swap)
internal/memory      personality, notes, skills, persistent task memory
```

## Backend interfaces

```go
type CaptureBackend interface {
    Capture(ctx context.Context) (*Frame, error)   // full-screen RGBA + size + when
    Close()
}
type InputBackend interface {
    Click(x, y int) error; DoubleClick(...); RightClick(...)
    Move(x, y int) error; Drag(x1,y1,x2,y2 int) error
    Scroll(dx, dy int) error
    Type(text string) error; Key(combo string) error
    Close()
}
type OverlayBackend interface {
    Show(tooltip Tooltip) error; Hide() error
    Bounds() (w, h int)  // overlay geometry for masking
    Close()
}
type TakeoverMonitor interface {
    Events() <-chan TakeoverEvent   // human input: source + time
    Close()
}
type AudioBackend interface { /* mic + speaker streams for the voice stack */ }
```

Selection happens in `internal/platform` from `WAYLAND_DISPLAY` / `XDG_SESSION_TYPE` / `XDG_CURRENT_DESKTOP` and capability probes; `wingtip doctor` prints the whole decision table with fix commands. macOS/Windows backends slot in later without touching the engine.

## RAM & CPU budget (the discipline)

- Idle app target **~15–30 MB RSS** (excluding any optional local model process): no resident frame buffers; one RGBA frame in flight, downsampled immediately; thumbnails are 160×100 gray (16 KB).
- No tight pixel-poll loops anywhere: capture waits on events/settle, diff works on thumbnails, waits sleep on `select` with the interrupt channel.
- The tooltip is a tiny (typically ≤ 400×64) SHM-backed surface; it is excluded from capture via diff masking.
- While blocked on inference, D-Bus, or audio the process sleeps in `select` — near-zero CPU.

## Threading & cancellation summary

Every long operation takes a `context.Context`. The task loop uses a derived context cancelled by: `/D`, error, user stop, takeover-pause, or outer-loop interrupt. Barge-in aborts the in-flight HTTP stream via its context and cancels `/W`/`/P` timers through the same cancel chain — verified in tests (`TestBargeInAbortsStreamAndTimers`).

## Self-update & packaging

- Three flavors from one code base: the default build is a single static binary (`CGO_ENABLED=0`, terminal chat); the `gtk` flavor adds the GTK4 chat window and pill by dlopening the system libraries at run time through purego — still `CGO_ENABLED=0`; the `desktop` flavor additionally links libpipewire for GNOME's portal screen capture. No Python, no Node.
- `wingtip update`: resolve latest release → download → verify SHA256SUMS → atomically swap the running binary (write temp, chmod, rename over old, exec-restart) → keep config/data untouched.
- `wingtip uninstall`: removes binary, `~/.config/wingtip`, `~/.local/share/wingtip`, `~/.cache/wingtip` (asks first; `--yes` to skip).
