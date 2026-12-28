## [Unreleased]

### Added
- Stage-1 barge-in now actually ducks the voice: the audit found `Router.Duck`/`Unduck` had zero callers, so TTS kept talking over the user during stage 1. `startVoice` wires them — speech onset holds the agent and cuts the active utterance (routine lines stay silent while the user talks), and stage 2 un-ducks on either outcome, so the reply to confirmed speech is audible again (unit-tested end to end alongside the interrupt chain).
- The mic recorder is owned by the session: cancelling the context now closes the mic source, which kills the `pw-record`/`parec`/`arecord` subprocess and ends the read loop — previously it lingered until process exit. `MicSource.Close` is idempotent and concurrency-safe, so the reader loop and the cancellation watchdog can both stop it.
- The piper AEC tap survives odd-length pipe reads: raw S16LE stdout is streamed through a carry-aware copier, so a lone byte at the end of a read is carried into the next one instead of misaligning every subsequent `int16` sample of the echo reference (unit-tested with deliberately odd chunk sizes).
- The GTK4 pill behaves on Wayland now: it is transient to the chat window (so compositors like KDE Plasma 6 keep it in the chat's layer instead of burying an unrelated top-level), it is only mapped — never presented — so it does not raise itself over the user's work, and on GTK ≥ 4.14 it is mapped unfocusable, so it never takes the keyboard.
- Pure-Go calling-convention fixes in the GTK4 bindings: `gtk_window_new` is called with its true zero arguments, and the label left-justify uses `gtk_widget_set_halign` (integer enum) — `gtk_label_set_xalign` takes a C float, which the integer-only purego helper cannot pass without violating the ABI.

### Fixed
- The AEC doc comments claimed a 0–400 ms delay search window; the code searches 600 ms (`aecMaxLag = 9600`) and the docs now say so.
- The GTK4 chat window and pill now actually launch on Wayland (KDE Plasma 6 included): the Wayland session wires the same front-end selection as X11 (`chat = "auto"|"gtk"|"tui"`), falling back to the terminal chat only when the GTK4 stack is missing.
- The CI workflow's push trigger (a typo meant pushes to `main` never started CI; tags and pull requests were unaffected).

### Added (from the api-mode release line)
- Real echo cancellation: a partitioned-block frequency-domain NLMS (MDF, 512 ms / 8192 taps after alignment) fed by the TTS engine's own output tap as reference — still fully in-process, no virtual PipeWire/PulseAudio devices. FFT cross-correlation estimates the reference→mic lag over 0–600 ms of combined player buffering and acoustic latency and re-aligns the filter when it drifts, so speaker echo is cancelled past the 187 ms real-world mic latency (unit-tested at 200 ms and 562 ms, including a mid-run delay change). A normalized-correlation double-talk detector freezes adaptation while the user speaks (the near-end survives the cancellation, unit-tested), a coherence-gated postfilter mops up the residue a linear filter cannot model (speaker exciters, late reverb), and with headphones the mic passes through untouched.
- `api` inference mode (opt-in): any OpenAI-compatible provider works without GBNF — `wingtip init --mode api --base-url URL --model NAME`. A one-line notice states that the endpoint cannot enforce the grammar so syntax reliability depends on the model. Replies are parsed strictly first; common slips (unquoted speech or `/I` `/K` `/X` arguments, markdown fences) are recovered once, and anything that still does not parse is rejected and fed back — never executed. The system prompt now explains the vision loop (quoted speech ends the task, `/X` sends no screenshot, `/V` requests one, GUI verbs resume diff-gating, `/D` interrupts TTS) with valid and invalid reply examples. `llama-server` / llama.cpp-compatible endpoints stay strictly grammar-enforced, unchanged.
- Release binaries for the `gtk` (GTK4 chat, still pure Go) and `desktop` (portal capture + GTK4) flavors on linux/amd64, plus `gtk` on linux/arm64, alongside the headless static binaries and a full `SHA256SUMS`.

## [0.2.0] — 2026-12-28

The local-first release: the protocol moved to slash verbs, the vision loop stopped wasting frames, the voice stack grew real echo cancellation and end-to-end barge-in, GNOME capture and the native chat window shipped.

### Added
- GTK4 chat window and status pill behind the `gtk` build tag: transcript, input entry, pause/resume/stop, `/Q` choice cards and `/X` command confirmations as card rows, live pill text. Bound with purego dlopen — the flavor still builds with `CGO_ENABLED=0` and falls back to the terminal chat whenever the desktop stack is missing. `chat = "auto"|"gtk"|"tui"` in the config; `wingtip doctor` reports the front end.
- GNOME screen capture: portal ScreenCast streams (node id, geometry, `pipewire-serial`) consumed through the portal's private PipeWire socket by a libpipewire client behind the `desktop` build tag (cgo); mutter's padded buffers are honored via the VideoCrop meta, and the pure build reports the limit honestly. Wayland input uses the real stream geometry.
- `/V` (peek): one fresh screenshot on the next turn. Together with the new zero-waste vision policy — pure speech ends the task, a `/X` turn sends zero screenshots the next turn, `/V` bypasses the diff gate exactly once — unchanged frames never reach the model.
- Voice model downloads: `wingtip voice init` fetches sherpa-onnx's Parakeet TDT 0.6B v3 int8 (flat release layout, `--encoder/--decoder/--joiner/--tokens`) and a piper voice; piper plays raw PCM at the model's own rate, resampled onto the 16 kHz mic clock for the canceller.
- Echo cancellation groundwork: a 1600-tap (100 ms) time-domain NLMS fed by the TTS engine's own output tap as reference. Honest limits: it cannot cancel speaker echo past ~100 ms of combined latency, and real desktop latency is larger — the frequency-domain canceller with delay estimation lands in the next release.
- Two-stage barge-in, end to end: voice activity holds the agent (`Hold()`, plus a hold generation counter so an interrupted turn can never act after release); confirmed speech interrupts the stream with the transcript; false alarms and every error path release the hold exactly once (per-utterance `sync.Once`).
- Tooltip router: readable hold timers without TTS, silent replacement of routine updates while busy, urgent events (`/T` `/Q` `/D`, errors) bypass coalescing, `/D` interrupts speech; `Duck`/`Unduck` for barge-in.
- X11: the real pointer position and screen geometry (`QueryPointer`/`Geometry`) instead of a hardcoded 1920×1080; the takeover guard ignores the input device wingtip itself creates (EVIOCGNAME).
- Wayland uinput: real double click, right click, drags and key combos.

### Changed
- The action protocol switched from `@`-verbs to `/`-verbs (`/C /2 /R /M /G /S /I /K /X /V /W /P /Q /T /D`): speech lines are always quoted, so a `/` inside speech (paths, fractions) reads naturally and can never be read as an action.
- The default `chat` config is `auto`: the GTK chat when the desktop stack is present, the terminal otherwise.

### Fixed
- The llama.cpp release unpacker restores SONAME symlinks (`libllama.so.1 → libllama.so.1.2.0`) and hard links the archives ship; they were silently dropped, which left the loader unable to resolve the binary's NEEDED entries ("exit status 127"). `Start` also sets `LD_LIBRARY_PATH` on the unpacked build directory.
- A hold released between dispatch and execution can no longer let an interrupted turn act: the dispatch re-checks the hold generation after waking.
- Ubuntu's libpipewire-0.3.pc carries `-fno-strict-overflow`, which cgo refuses; `make build-desktop` and the CI job allow it through `CGO_CFLAGS_ALLOW`.
- llama-server release archive: the whole build is unpacked flat beside its libraries; exit 127 on launch is gone (verified in CI against the current llama.cpp release, from download through grammar probes and sampled constrained turns).

### CI
- The desktop job vets and builds all three flavors, runs the pipewire tests and a GTK smoke test against the real GTK4 under Xvfb; the real-llama job exercises downloader, launcher, GBNF probes and grammar-constrained turns against the current llama.cpp release.

## [0.1.0] — 2026-12-25

First public release: the complete engine, protocol, backends, and packaging.

### Added
- Two independent loops (always-on outer loop; per-task inner loop) with race-free context cancellation, hardware takeover guard, settle windows, and pre-click diff checks (observation-bound actions).
- Single static GBNF grammar + lenient fallback parser for the 14-verb `@`-protocol (`@C @2 @R @M @G @S @I @K @X @W @P @Q @T @D` + speech lines), anti-loop guard, `@T` reasoning escalation, `@D` TTS-interrupting completion.
- OpenAI-compatible streaming client with vision, grammar injection for llama.cpp servers, `[screen unchanged]` screen-diff gating, explicit GOAL/DONE/STATE/OPEN compaction at ~80% context.
- Backends: X11 (XShm capture, XTest input, override-redirect tooltip, XRecord takeover), Wayland (wlroots screencopy, ext-image-copy-capture, portal ScreenCast/RemoteDesktop with restore_token, layer-shell/xdg tooltips, pure-Go PipeWire client), evdev takeover monitor, uinput fallback.
- `wingtip doctor` with exact fix commands; `wingtip init` wizard; three inference modes (cloud key / existing local server / managed llama-server launcher with GGUF + mmproj + LoRA and `-c 16384` baseline).
- Voice stack: pure-Go VAD, 2-stage barge-in, sherpa-onnx STT (Parakeet TDT 0.6B v3 int8), piper TTS, in-app NLMS AEC, TTS availability routing with audio-synced tooltip lifetimes (mic/echo hardware checks are manual-verify; see docs).
- UX: click-through edge-flipping cursor tooltip (700 ms latest-wins coalescing, urgent bypass), floating pill, chat box, `@Q` choice cards, step checklist, shell confirmation prompts.
- Skills / notes / personality / persistent memory via plain Markdown.
- Packaging: single fully-static binary (CGO_ENABLED=0, zero cgo), terminal chat + click-through tooltip (GTK pill/chat window on the v0.2 roadmap), clean uninstall, atomic SHA256-verified self-updater, GitHub Actions CI (vet, staticcheck, race tests, Xvfb e2e, D-Bus mock portal, mock compositor, mock model server), tagged releases with SHA256SUMS.
