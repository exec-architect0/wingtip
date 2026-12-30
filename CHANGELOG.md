## [0.2.14] — 2026-12-30

The persona release. The field report had three bugs that no component test could see, because none of them live in a component: "insane latency between saying something and it showing up", "it just shows thinking at the top infinitely", and "after pausing, the cli keeps showing what i say using mic, but neither bot response nor anything really shows up in the ui". The testing answer this round is a suite that behaves like a person at a laptop — and every fix below is pinned by it.

### Fixed — the three field bugs
- **The first spoken line no longer pays the whole model load.** The in-process STT recognizer loaded LAZILY on the first utterance — dlopen + recognizer init + reading the 600M-parameter Parakeet model from disk, seconds to tens of seconds on a laptop, exactly the "insane latency the first time i say something" report. The engine now warms in the background at voice startup, the startup log NAMES what is live (`stt: in-process (sherpa-onnx 1.13.8) ready` — a silently slow machine looks identical to a healthy one without that line), and every utterance logs its decode time and engine (`stt: 172 ms (in-process)`).
- **`wingtip voice init` now installs the fast engine.** It fetched the models but never the sherpa-onnx shared library — so every machine provisioned by voice init silently ran the CLI fallback, cold-spawning a process that reloads the whole model from disk per line. It now downloads the 1.13 shared library (in-process engine) AND the CLI binary (bundled as the fallback, resolvable beside the models when not on PATH).
- **"Thinking forever" is now a legible, self-diagnosing state — and often a server error you can read.** Three changes together:
  - The status shows elapsed time while a turn runs (`thinking… 10s`, `thinking… 40s`) — a slow local VLM is visibly ALIVE, a hang is visibly stuck.
  - The stall watchdog moved from 2 to 5 minutes: time-to-first-token on a local VLM includes the whole image prefill, which legitimately runs minutes on CPU hardware — the old budget killed healthy requests on real laptops and read as exactly this bug.
  - The new real-model harness (below) found the most likely truth of the report on its first run: a llama-server without `--mmproj` refuses wingtip's screenshots with HTTP 500 `image input is not supported — hint: you may need to provide the mmproj`. That refusal now appears IN THE CHAT with the server's own words, three visible retries, a red verdict and a return to listening — where before this round it was a silent wedge.
- **Words spoken while paused (or into a running task) are the USER's words and must appear in the chat.** The field report's screenshot showed it exactly: one `You:` line, then four `· paused — you have control` notices, while the terminal kept printing `mic>` — the words were being appended straight into the task transcript with no signal to any front end. The bus now carries `user.steered`; both the chat window and the terminal chat render every steering line as the user's message. Pinned by the persona suite's pause phase, and by agent-level tests for the paused and barge-in paths.

### Added — the persona suites, pinned forever
- **`scripts/run-daily-use-e2e.sh`** (CI: `e2e-daily-use`): the REAL binary's REAL window and REAL microphone, driven like a person — eight phases, all asserted from the window's own transcript and the startup log. A typed question; a SPOKEN question timed from audio end to words in the chat (bound: 8 s); a spoken task that executes; a command card answered (`y` — the command must really run: the marker file must exist); choice cards answered; Pause by BUTTON (fixed 100×36 header buttons, so their geometry is deterministic) then words SPOKEN while paused (the phase-F pin: they must APPEAR, and they resume the task), then Stop by button with a `✓ stopped` verdict; a healthy-but-SLOW 12-second model waited out with the `thinking… 10s` counter visible mid-wait; and the window MOVED, then still typing and answering at its new position. Every launch asserts the startup log names the live STT engine and the window reaches `listening`.
- **`scripts/run-realmodel-e2e.sh`** (CI: `e2e-real-model`): the full agent loop against a REAL llama.cpp llama-server — real SSE chunking, real GBNF enforcement — with the chat window and the mic, asking typed and spoken questions and asserting a TERMINAL STATE within the bound (a reply, a visible failure, or a stop — never infinite thinking) and a return to `listening`. Serves the 45 KB random-weight grammar model by default; `WINGTIP_REAL_GGUF` + `WINGTIP_REAL_MMPROJ` swap in a real vision model for the positive path. The first run paid for itself (the mmproj finding above).

### Changed
- **The Stop button ends a task with a verdict.** `task.stopped` is published; the chat shows `✓ stopped` and returns to listening — a stopped task was previously indistinguishable from a dead window.
- **The status header starts live** (`listening` from the moment the window exists) instead of empty.
- **Pausing with no task running says so** (`nothing to pause — no task is running`) instead of silently doing nothing to a button that looks stuck.
- **The llmtest mock can simulate a slow prefill** (`Delay` per scripted reply) — the client's wait-it-out behavior is now pinned against it.
- **The tiny-GGUF generator moved into the package** (`llamacpp.WriteTinyGGUF`, exported) so the real-model harness can serve it through the production launcher.

## [0.2.13] — 2026-12-30

The daily-use release. A nine-point real-world audit ("compiles, passes tests, but hurts in daily use") drove every fix; each one is verified against real software, not just unit tests.

### Fixed — voice
- **The STT model now loads ONCE per session, not per utterance.** The CLI path cold-spawned `sherpa-onnx-offline` for every spoken line, reloading the 600M-parameter Parakeet model from disk each time — ~10 s of latency before any reply. wingtip now dlopens `libsherpa-onnx-c-api` (purego, like the GTK binding) and keeps a persistent in-process recognizer; the C config struct's field offsets are pinned to the 1.13 ABI and verified at load via `SherpaOnnxGetVersionStr`, with automatic fallback to the CLI on any mismatch or failure. `scripts/fetch-voice-models.sh` provisions the shared library next to the models. Pinned by a real-model test: warm in-process decode vs the cold CLI, on the model tarball's own test wav — measured at **~3× faster warm** (0.9–1.4 s in-process vs 3.2–3.4 s cold spawn) with identical transcripts, and the CLI fallback now also resolves the binary beside the models (`sherpa-cli-bin/`) when it is not on PATH. The very first run of that test earned its keep: it caught the string helper returning a zeroed buffer at the ABI gate — a phantom `"\x00\x00\x00\x00\x00\x00"` version (exactly len("1.13.8") NULs) refusing a perfectly good library.
- **A failed TTS is no longer pure silence.** `Router` logged nothing (the Speak error was discarded), and the piper subprocess ran without its bundled libs on the loader path and with stderr thrown away — any failure meant total silence with zero diagnostics. piper now runs with its own directory on `LD_LIBRARY_PATH`, stderr is captured into the error, and every Speak failure reaches stderr via a router logger.
- **One fd leaked per spoken line** — the playback pipe's read end was never closed in the parent after spawn.
- **The VAD calibrates to the room.** The fixed RMS threshold (900) false-triggered stage-1 barge-in after ~90 ms on a noisy mic — ducking the TTS and spamming STT with background noise. The threshold now tracks the measured noise floor (minimum-statistics: drops instantly toward quiet, creeps up toward loud at 0.5%/frame), riding 4x above it, clamped to a sane band. The utterance cap moved from ~3 s to ~6 s — the old cap cut normal sentences mid-thought.
- **`ModelSampleRate` honors the `--config` override** (it guessed from the model path even when a config was set).

### Fixed — the local-VLM loop
- **A stalled model stream aborts.** The HTTP client had no timeouts at all: a hung llama-server or a silently dropped cloud connection hung the agent forever. Transport-level bounds (dial/TLS/response-header) are set — a total timeout would kill long streaming generations, which is worse — and a stall watchdog aborts any stream that receives no bytes for 2 minutes, for both the SSE and plain read paths. Pinned by a test with a server that goes silent mid-stream.
- **Only the last screenshot stays live in the context.** The budget was 2; every extra live image re-prefilled ~1200 tokens and invalidated the server's prompt cache from that turn onward — on a small local VLM, roughly triple the per-turn prefill for frames the model never acts on.
- **Settle waits for the action to land.** The old 250 ms window declared "settled" while a slow app (browser, Electron, heavy menu) was still reacting, captured the pre-action screen, and burned a whole model turn on an "unchanged" frame. The window is now 900 ms of wait-for-change, followed by a bounded wait-for-quiet (two consecutive matching quick frames).
- **The pre-click staleness check tolerates flicker.** One changed sample (blinking caret, hover highlight, spinner, video thumbnail in the target box) aborted valid clicks as "target moved" after a multi-second model turn. A changed box is now re-sampled 300 ms later; only a change that persists cancels the click.

### Fixed — shell
- **`/X` execution bounds moved to 60 s / 64 KB** (from 20 s / 8 KB). The gate — what may run without asking — is untouched; only the execution bounds moved, since real approved work (builds, installs, searches) routinely exceeded both old caps and got cut off mid-run with a truncated tail the model mistook for the whole output.

### Fixed — the silence bug (this round's own field report)
- **The model's replies never reached the chat.** "I asked if it can see my screen, and it was just...silent" — with the llama server working fine. Root cause: the event bus had no reply channel at all. Speech lines were parsed, dispatched and spoken, but their only visual trace was a transient tooltip; a speech-only reply — the exact reply class of a question like that — reached no front end, ever. The bus now carries `Said` (every parsed speech line, before dispatch), `TurnStarted` (every model call) and `Notice` (retries, protocol errors, loop guards, compaction), and both front ends render them as one conversation: `You: …`, `wingtip: …`, dim action lines, and a live status — so a slow turn shows "thinking…" instead of a dead-looking window, and a failing turn shows the retry, not nothing.
- Pinned by `scripts/run-gui-e2e.sh` (now a CI job of its own): the REAL binary's REAL GTK4 window gets the question typed through wingtip's own XTEST input path — click the entry, type, Return — and the window's own plain-text transcript mirror must contain the question, the model's speech reply, and the ✓. With the old code this scenario produces a transcript with no `wingtip:` line, which is the report, reproduced.

### Changed — the chat window, redesigned (the audit: "not only ugly but unintuitive")
- **One conversation window.** The floating status pill — a window the user never asked for — and the step panel that duplicated transcript lines are gone. The conversation is the single source of truth, styled relative to the system theme: rounded card, header, blue Send, red Stop, Pango-colored names.
- **One Pause/Resume toggle** — the visual audit caught both states shown at once; the single button now flips with the agent's real state, driven by the same bus events no matter who paused (the click, a typed `:pause`, a spoken command).
- **A live status header with a state dot**: green listening, blue thinking, amber for every transitional state (steps, retries, paused) — a plain gray label made the window look dead exactly when it was working hardest.
- **The verdict reads at a glance**: bold ✓/✗, set off from the last message by a breath of space.

## [0.2.12] — 2026-12-30

The negotiation release. The v0.2.11 field report: startup all green, first task — `x failed: capture failed 3 times: pipewire: stream failed`. Root-caused from kwin 6.3.6's own screencast source code: wingtip's PipeWire consumer answered every producer with two plain-Int pods — buffers=8 and a fixed dataType mask — and pipewire's pod filter intersects two plain Ints ONLY on exact equality. kwin offers a buffers CHOICE_RANGE(3,2,4) and a CHOICE_FLAGS dataType that is DmaBuf-ONLY on every GPU desktop: no intersection, the link dies with "error alloc buffers: Invalid argument", the stream errors. The e2e never caught it because its capture source was an SPA test source whose ranges happened to contain 8 — the source, the one component that stood in for kwin, was the bug. That gap is now closed with a source built from kwin's own negotiation code.

### Fixed — the capture negotiation (root-caused from kwin 6.3.6's screencaststream.cpp)
- **The buffers-count pod is now CHOICE_RANGE(4,2,4)** (built with the pod-builder push API — the CHOICE vararg macros still segfault this SPA build): a fixed count of 8 could never intersect kwin's 2..4 range. This alone broke EVERY kwin desktop, GPU or not.
- **The dataType pod is now CHOICE_FLAGS MemPtr|MemFd|DmaBuf**: a fixed MemPtr|MemFd mask ANDs to zero against kwin's DmaBuf-only mask on every machine with a GPU. wingtip now accepts DMA-BUF frames.
- **fd-carried buffers are read via mmap**: kwin allocates its screencast buffers as an fd with the data pointer NULL and only SPA_DATA_FLAG_READWRITE (not MAPPABLE — pipewire's MAP_BUFFERS maps nothing), so the consumer must map the fd itself: dmabuf on GPU desktops, memfd otherwise. Page-aligned, PROT_READ, unmapped after the copy; a non-mappable fd is now reported as exactly that.
- **Four more negotiated formats**: xRGB, xBGR, ARGB, ABGR (kwin picks among all eight 32-bit packings by GPU format). The converter now addresses channels by per-format byte offsets — one code path for all eight, each pinned by a pixel-exact unit test against the memory layout proven live by the SMPTE probe.
- **The grab no longer erases the real error**: the "stream failed" string overwrote the server's actual message (the reason this bug needed a debugging round at all). The true reason now flows through — this session's log went from `pipewire: stream failed` to `pipewire: stream: error alloc buffers: Invalid argument`, which named the bug.
- **Startup is honest**: "portal stream connected" is printed only after the negotiation actually completes (PAUSED/STREAMING), or the real error fails startup within 3 seconds — instead of claiming success and dying at the first task.

### Added — the kwin contract, pinned forever
- `internal/pipewire/testdata/kwinmock-src`: a PipeWire source replicating kwin 6.3.6's screencast negotiation exactly, built from kwin's source: DMA-BUF EnumFormat pods FIRST (modifier CHOICE flagged MANDATORY|DONT_FIXATE so it survives the consumer's fixation), the shm format only as the last alternative, DmaBuf-ONLY buffers on the GPU branch, fd-carried frames with READWRITE flags, and the SMPTE bars as content so byte order is verifiable. `WINGTIP_KWINMOCK_MODE` selects the branch.
- `scripts/run-kwinmock-test.sh` + a new CI job drive the production capture client against BOTH branches (memfd, dmabuf) on every push. With the pre-fix consumer this test fails with the server's real error; with the fix both branches negotiate cleanly. Where the environment's graph cycles, the SMPTE assertions also cover the fd read path end to end.
- The e2e's frame check grew teeth: the capture is verified against the SMPTE color bars (known channel values at known positions) — a channel-swap bug used to pass the old "non-uniform pixels" check silently.

## [0.2.11] — 2026-12-29

The context release. Two things: the system prompt got a review pass (four traps for small local models, all fixed), and the auto-compaction mechanism — which existed but had never once executed in any test — now runs for real in the e2e harness and CI, on a task whose context genuinely fills up.

### Fixed — the system prompt, after review
- **The markdown-fence "invalid" example was a valid turn.** The invalid-replies list showed a bare `/C 512 384` with no backticks (they cannot live inside the Go raw string that holds the prompt), so the list literally forbade a correct reply. It now shows the actually-fenced form — ```/C 512 384``` — via string concatenation.
- **The `/V` example carried a parenthetical** (`(after a /X turn:)`) that weak models in api mode would echo into their replies. Dropped; the vision-loop bullets already explain when to send /V.
- **`/S` and `/K` had no semantics documented.** The prompt now states the scroll sign convention (positive dy scrolls down, ~100 per wheel click — verified against both the X11 and portal implementations) and gives /K examples with the named-key list (`/K "ctrl+l"`, `/K "Return"`, enter esc tab space backspace delete home end pageup pagedown arrows f1..f35 — the actual keysym table).
- **Bare speech vs `/D` disambiguated**: bare speech is a plain final answer; `"summary" /D` ends an executed task and cuts off any speech still playing (which is what the code does — /D routes through the interrupting completion speak).

### Fixed — auto-compaction (existed since v0.2.3; first real execution now)
- **The e2e mock rejected the compaction reply.** `Strict` validated every scripted reply as a grammar turn — including replies to free-text requests (the @T reasoning pass, compaction), which the mock 500'd. The check now applies only to grammar-constrained requests, matching the mock's own documentation: a real grammar server cannot produce anything else, and free-text requests legitimately get plain text.
- **The harness gained a `compact` mode** (`scripts/run-full-stack-e2e.sh compact`): the binary runs with `context_window = 1500` (each screenshot estimates ~1200 tokens), so the context genuinely fills mid-task. Asserted end to end: the compaction pass fires (agent log), the free-text summarize request reaches the model, the four-label `[CONTEXT SUMMARY]` replaces the history for later turns (model request log), and the task runs to completion on the compacted transcript — click, typing, done, on the real Plasma/portal stack. A new CI step runs it on every push.

## [0.2.10] — 2026-12-29

The voice release. After v0.2.9 got wingtip all the way to a working session on real Plasma, the next real-world report was: consent ✓, capture ✓, tooltip ✓, chat open ✓, `mic>` transcripts appear when you speak — and then nothing. The entire voice loop had never executed in any test. It does now, end to end, against real software: a pipewire loopback node as the virtual microphone, the harness speaking a task out loud with piper (the same engine wingtip speaks with), wingtip's production pw-record capturing it, the real VAD → AEC → barge-in chain, the real sherpa-onnx Parakeet model transcribing it, the transcript becoming the task, the agent executing it on the real Plasma/portal stack, and the model's replies spoken back through the same loopback — where the AEC must cancel wingtip's own voice or the run fails. The first execution of that loop found real bugs; all are fixed and pinned by the new CI job.

### Fixed — found by the first full voice run
- **A mid-sentence pause split the sentence into two tasks.** The barge-in VAD closed an utterance after 150 ms of silence — but normal prosody pauses run 200–400 ms, so "please click the square" became "Please click" + "Square." two interruptions, two tasks, fragments of a sentence each treated as a whole objective (exactly the fragmenting visible in the real-world report). The silence hangover is now ~300 ms; the spoken task lands as one transcript, one task.
- **The terminal chat blocked shutdown.** `termUI.Serve` waited on a stdin Read that never ends when input is a pipe or an idle terminal — every TUI shutdown tripped the exit watchdog's "backend is not responding" force-exit and blamed an innocent backend. The scan now runs in its own goroutine and Serve returns the moment the run context ends; the watchdog stays as the last-resort guarantee, not the normal path.
- **The startup log now names the active chat front end** — `chat: opening the front end (terminal chat)` vs `(gtk chat window)`. With chat="auto" the conversation can land in a window while the user stares at an idle terminal; the log said only "opening the front end…" and gave them no way to tell where the conversation went.
- The e2e mock's typing turn used `/T "text"` — not a turn the grammar allows (`/T` is a reasoning request; typing is `/I`). The mock's strict grammar rejected it and the typing step had never executed in ANY run, invisible because the full-stack assertions never checked it. The scripted turn is now `/I "hello e2e"` and both harness modes assert the typed keys on the portal wire (keycode events verified in the backend log).

### Added — the voice e2e
- `scripts/run-full-stack-e2e.sh voice`: the complete voice loop above, asserted at every hop — the mic really opened (pw-record), the speech really played (pw-play), the transcript appears (`mic>`), it reached the model as `TASK OBJECTIVE: …`, the click and typing executed on the real portal wire, the task completed, the replies were spoken — and every task traces back to a human transcript, so an AEC failure (the agent hearing its own voice) fails the run.
- A new CI job runs it on every push with the real voice engines (piper + the amy voice, the sherpa-onnx CLI + the Parakeet STT model — the exact stack `wingtip voice init` provisions), models cached between runs by `scripts/fetch-voice-models.sh`, which also carries a GitHub-hosted fallback for the amy voice because HuggingFace rate-limits some CI egress IPs for hours.
- The mock-model server can now dump every recorded request (roles + text) so e2e asserts exactly what the binary sent — including the spoken transcript as the task objective.

## [0.2.9] — 2026-12-29

The full-stack release. For the first time, wingtip's ENTIRE Wayland path runs start to finish in CI against real KDE/FreeDesktop software: real kwin (Plasma 6.3.6, --virtual), a real pipewire daemon with a real SPA video source, real wireplumber as session manager, the real xdg-desktop-portal core, and the real wingtip binary executing a task through its terminal chat — every startup stage asserted, input coordinates verified on the portal wire, and the cgo PipeWire capture client receiving REAL video frames. The cgo capture path had never executed in any test before; running it for the first time found four real bugs, all fixed here.

### Fixed — portal capture (found by the full-stack run, all real on Plasma)
- **The node-id target used a property modern servers ignore.** Pre-v6 portals give only a node id; it was passed as TARGET_OBJECT (which matches by name/serial, never an id) — the link was never created and the stream sat suspended with zero frames forever. The id now goes through pw_stream_connect's target argument, the canonical form.
- **The client sent no format filter.** Portals that only enumerate formats (rather than fixing one, as kwin does) left the negotiation with no driver to complete it: suspended forever, silently. wingtip now sends its raw-video EnumFormat (BGRx/RGBx/BGRA/RGBA/RGB/BGR) on connect.
- **24-bit RGB/BGR frames are captured.** Sources offering plain RGB (X11-backed portals, SPA test sources) were refused as "unsupported pixel format"; the capture now handles 3-byte pixels end to end (the format constants were also corrected against spa_video_format — RGB is 15, not 3).
- **The buffer-negotiation pod no longer uses CHOICE macros**: SPA_POD_CHOICE_RANGE_Int/CHOICE_FLAGS segfault inside the pod builder of current SPA builds (reproduced in pure C, isolated by bisection); plain SPA_POD_Int values negotiate identically and are what the end-to-end run now proves good.

### Added — the full-stack harness
- scripts/run-full-stack-e2e.sh + internal/e2ewayland: phase A asserts REAL frames (non-uniform video data), a second capture, the layer-shell overlay on real kwin, and exact input coordinates/keycodes on the portal wire; phase B runs the real binary (config → GBNF verify → consent → capture connect → tooltip → chat) and drives a scripted grammar-strict task to completion, printing the full transcript and the backend wire log.
- A new CI job installs kwin-wayland, pipewire, wireplumber and libpipewire-0.3-dev from apt and runs the whole thing on every push; the portal core is the Debian stable build (Ubuntu's segfaults at Start on GitHub's runner hardware — the full record is in the e2e-real-portal job), with bus activation disabled so only the harness can start one.
- llmtest.NewOn: the scripted model server can bind a fixed address (the standalone mock-model binary behind phase B).

## [0.2.8] — 2026-12-29

The kwin release. After the consent flow finally worked on a real Plasma desktop, wingtip froze one call later: `wayland.NewOverlay` waited forever for kwin's first layer-surface configure. This release reproduces that freeze on real Plasma in this repo's test environment, proves the root cause, fixes it — and puts a real KDE kwin into CI permanently, so "works in tests, breaks on my Plasma" stops being possible for this class.

### Fixed — root-caused on real Plasma 6.3.6
- **The layer-shell tooltip binds to a real output.** `get_layer_surface` was called with a NULL output ("compositor decides", spec-legal) — and real kwin, proven with `kwin_wayland --virtual` running headless in this repo's test sandbox, NEVER sends the initial configure for a null-output layer surface. That was the startup freeze: no tooltip, no chat window, no terminal UI, SIGINT swallowed by the unbounded select. With the output bound (wingtip knows its outputs), the configure arrives immediately — verified live, three runs. The surface also sets an explicit 1x1 size before the first commit.
- **The initial configure wait is bounded** like every other wait in the client now: 3 seconds, then the tooltip is disabled with a clean object teardown and an error that says so. A compositor quirk can cost the tooltip — never the whole startup. Pinned by a never-configuring mock-compositor test AND the live-kwin test.
- **The GTK chat fallback is no longer silent**: with chat="auto", a failed GTK load now logs "gtk chat unavailable (…) — using the terminal chat" instead of looking like a hang with no window and no prompt.

### Added — real KDE Plasma in CI
- `kwin_wayland --virtual` (Plasma 6.3.6, headless, from apt) runs in CI on every push, and the live wayland suite runs against it: registry/binds, output geometry, round trips, object recycling — and `TestLiveOverlay`, which drives the exact call that froze the desktop. The null-output reproduction is captured in the job's history: with the old client code the test fails within the bound on real kwin; with the fix it passes.
- The test sandbox now carries a full extracted Plasma kwin (60+ packages) for local verification; `TestLiveOverlay` runs against any live compositor weston and kwin alike.

## [0.2.7] — 2026-12-29

The freeze release. A real Plasma desktop: the consent dialog appears, wingtip goes silent on a blank prompt, no window, no terminal chat, and Ctrl+C does nothing. One unbounded call explained all three symptoms — and the honest answer to "why does testing never catch this" is written into the fixes: this path had never executed in any test environment, nothing bounded it, and nothing logged it. Now all three are structural impossibilities.

### Fixed — the silent freeze
- **The PipeWire handover is bounded and cancellable.** `OpenPipeWireRemote` was a plain D-Bus call with no deadline; xdg-desktop-portal-kde intermittently never answers it after consent (its own PipeWire handshake stalls). It now runs under a 15-second deadline AND the run context, and the failure tells the user exactly what to do: restart the portal services, with the command printed. The in-flight call is abandoned cleanly; the session stays valid.
- **Ctrl+C always terminates wingtip — guaranteed.** SIGINT cancels the run context, but nothing between the consent dialog and the chat front end ever selected on it, so a wedged backend left the process unkillable short of SIGKILL. An exit watchdog now arms at startup: on interrupt it begins shutdown, and if a backend is still stuck after three seconds it forces the exit and says why. Three unit tests pin the guarantee (forces after grace, silent on clean shutdown, silent without interrupt).
- **Startup is never silent again.** One stderr line per stage — config loaded, consent granted, capture protocol selected, PipeWire connecting, stream connected, tooltip ready, chat front end opening. A future hang names the stage it froze at, on any machine, in any bug report.

### Fixed — testing (the deeper regressions this round exposed)
- The in-process mock portal never answered `org.freedesktop.DBus.Properties`, so every `Connect()` burned its full 5-second interface-readiness window — 30 seconds of suite time that also masked slow-connect regressions. The mock is now protocol-faithful (Properties answered like a real core); the suite is back to half a second.
- The hanging-backend test leaked its bus-name ownership into the next test (its delayed error reply poisoned the streams test); it now restores a clean portal and its late reply is an error, never a bogus fd.

### Added — sustainable coverage for the freeze class
- `TestOpenPipeWireRemoteBoundedOnHangingBackend`: a portal that never answers the PipeWire handover (the exact KDE stall) must fail within the deadline with the staged, actionable message — always-run, in CI on every push.
- The exit-watchdog tests; staged startup logging as the standing observability contract.

## [0.2.6] — 2026-12-29

The partial-grant release. A real KDE desktop reported: consent dialog appeared, input was granted — and wingtip died at capture with no ScreenCast stream. Three of this release's four client bugs were in the combined-session consent flow itself, and every one of them was found by extending the real-portal matrix with the exact reported scenario.

### Fixed — the partial-grant failure chain
- **An input-only grant is never persisted.** A Start that returns devices but no streams used to save its restore token — which then silently auto-restored "no screen selected" on every future run: the screen-selection dialog would never appear again while capture stayed broken, forever. The token is now cleared on any stream-less grant, so the next run always asks fresh (pinned by the new partial scenario and a mock unit test, including the stale-token-clearing path).
- **Combined-session persistence belongs to SelectDevices only.** The real core rejects restore tokens on the ScreenCast half of a combined session ("Remote desktop sessions cannot persist") — a stale token hard-failed source selection, which was then swallowed, silently degrading the session to input-only. SelectSources now carries only types/multiple, exactly as the core's own rule demands.
- **A declined screen part is the user's answer, not "Invalid session".** The core closes the session on any non-zero SelectSources response; the client used to ignore the decline and call Start on the corpse, surfacing a baffling protocol error. The SelectSources failure now surfaces immediately: a code-1 decline classifies as a user denial (never retried — a retry only spams another dialog), everything else as retryable (the input-only recovery path stays available where capture comes from the compositor). The failure is recorded and reachable via `Actor.SourcesFailure()`.
- **The ScreenCast availability probe can no longer skip the half silently.** Only an explicit "no such interface" counts as absent; any other probe error (transport hiccup, busy core, unusual property layout) now falls back to TRYING ScreenCast — a glitch once skipped the whole half and the user got an input-only dialog with no way to share a screen.

### Fixed — when capture needs the portal
On compositors that advertise no capture protocol (older Plasma is exactly that), a stream-less session is fatal — and the error now says what actually happened and what to do: whether source selection itself failed (with its reason), or the combined dialog's screen part was skipped, and that the partial grant was cleared so re-running wingtip brings the dialog back.

### Fixed — doctor's capture row stops lying
The Wayland capture row was hardcoded "✓ screencopy / ext-image-copy-capture" — printed on a kwin with neither protocol while the run died at portal capture. It now reports what the compositor actually advertises (live probe), and when neither protocol exists it says capture depends entirely on the portal granting a screen and points at `wingtip doctor --consent`.

### Added — sustainable coverage for the reported failure class
Two new real-portal scenarios (nine total), both born from the user report: `partial` (input granted, no screen shared — session succeeds stream-less, token never persists, a stale token is cleared) and `selerr` (source selection hard-fails — the core's sanitized DeclinedError code 2 must classify retryable, and the raw decline must classify as a user denial). Plus an always-run mock unit test pinning the never-persist rule, and a stub-backend mode for each scenario so CI reproduces the desktop behavior on every push.

## [0.2.5] — 2026-12-29

The hardening release: a repo-wide error-handling pass, then a four-way audit whose findings were all fixed and verified — including two HIGH shell-gate bypasses, an X11 authentication break, a nil-signal crash path, and the AEC's silent-disengagement root cause.

### Fixed — security (shell gate)
- **GNU long-option abbreviations defeated every denylist policy**: `sort --comp=cat file` ran an arbitrary program, `sort --o=out` wrote files, `file --comp` wrote magic.mgc, `journalctl --rot/--syn/--vacuum-s=` mutated the journal — all classified Auto (each proven live against the real binaries). Denylists now match GNU abbreviation semantics: the option part before `=` is matched as a prefix of the dangerous name.
- **A credential path glued to a short option bypassed the secret check**: `file -f/home/x/.ssh/id_rsa` printed the private key (proven live). Path suffixes inside short-option tokens are now checked hop by hop like any other path.

### Fixed — X11
- **Connect could not authenticate**: the timeout dial bypassed xgb's cookie lookup entirely, so every xauth-protected session (ssh -X, startx, Xwayland -auth) was refused — CI's `-ac` Xvfb masked it. The cookie is now looked up exactly like xgb's dial path (honoring `$XAUTHORITY`, matching family/address/display) and handed over via `NewConnNetWithCookieHex`; malformed screen suffixes are rejected like xgb; the requested screen is honored.
- **XTEST injection failures are no longer silent**: every synthetic click/key discarded its error, so a click that never landed looked like a broken agent. The actor records the first failure and every input method returns it; failed injections no longer arm the takeover grace window either.
- RandR resizes no longer brick capture: root geometry is re-read before every capture (a mode change used to make every GetImage a BadMatch forever, with clicks mapped into stale coordinates).
- The tooltip refuses 24-bpp-scanned depth-24 roots (3-byte pixmaps would shear), and a failed SHM grow no longer leaves a dangling mapping that the next Show writes through.
- `\n` in /T text types Enter (U+000A is XK_Clear — multi-line typing used to fail the whole Type); `"a+ctrl"` no longer drops the key; one poller per pointer monitor.

### Fixed — Wayland
- The startup deadline now covers the bind round trip too (a compositor answering the registry sync then going silent used to wedge connect forever).
- ext-copy: the frame destroy no longer fires for an object the compositor has never seen (a failed pool allocation once escalated to a lost connection), and each capture runs on a fresh session — from the second frame on, the protocol lets a compositor wait for content changes indefinitely, so a static screen used to wedge every /W, settle and pre-click capture.
- The layer-shell tooltip tracks the compositor's `closed` event (committing into a closed surface is a protocol error), remaps after Hide with the spec's bufferless-commit-and-wait (previously it waited without committing — a deadlock holding the agent's lock), drains stale configures, and bounds the wait.
- Wire writes are complete-or-fail, corrupt non-aligned sizes are rejected immediately, and `wl_display.error` closes the connection so waiters see `Dead()` at once.

### Fixed — portal
- **Restore tokens are validated the way the real portal validates them** (UUID *or* the base64-ish tokens current GNOME/KDE actually issue): accepting only UUIDs had silently disabled consent persistence on every modern desktop — the dialog re-appeared each run.
- The owner watch is a single process-wide drain (a channel per Actor leaked a goroutine per bus name change once it filled), cannot nil-deref when the bus dies, and pending sessions are released on every failure path (the portal used to keep a live session object per failed attempt until exit).
- The relative-motion fallback for input-only sessions clamps like the compositor (an unclamped virtual pointer accumulated a permanent offset) and re-seeds per session.
- Input-only recovery is skipped where it cannot help: on compositors whose only capture source is the portal, wingtip reports the real failure instead of settling for a session that would leave it blind.
- A denied consent dialog is announced when the uinput fallback takes over (it used to route around the denial silently).

### Fixed — voice
- **The AEC's silent disengagement, root-caused**: the reference is tapped before the player's stdin pipe, whose 64 KiB default capacity is ~1.5 s of audio — on any fast machine synthesis runs that far ahead of the speaker, past the AEC's 600 ms lag window, so cancellation never engaged and barge-in interrupted the agent on its own speech. The pipe is now capped at 16 KiB (~370 ms) via `F_SETPIPE_SZ`, keeping the reference inside the window; the estimator itself stays exactly as tested.
- A dead mic (device unplugged, PipePipe restart) logs and reaps instead of ending voice silently; voice-model downloads are bounded, atomic (.part + rename) and no longer treat a truncated model as complete; the managed server's `/props` probe uses a 10 s client and treats "could not verify" as a failure (a port-stealing non-llama server used to pass silently).

### Fixed — engine & plumbing
- The pre-click staleness check re-checks barge-in/stop after its capture and cancels the click when the check itself fails (it used to proceed unverified, silently).
- retryOrFail keeps per-source strike counters (a flaky capture no longer eats the model's strikes) and records the third strike in the transcript.
- Startup grammar verification is bounded at 30 s (a hung endpoint used to wedge `wingtip run`); agent-loop errors are logged instead of discarded; task-memory write failures are logged; config saves fsync the directory; `wingtip ""` no longer panics; the takeover monitor's Close unblocks its relay; `doctor --consent` closes its sessions, checks the pointer bit before claiming "input works", and reports both failure causes.
- Doctor no longer prints ✓ input when no probe ran and /dev/uinput is dead, and a failed portal probe now outranks the directory stat that used to print "available" next to it.

### Added — test rigor (the point of this release)
- The real-portal harness runs SEVEN scenarios (full, slow 3 s dialog, deny, backend crash mid-Start with recovery, failed source selection, no ScreenCast, core killed mid-flow) with per-scenario truthful portal configs, deterministic name-release cleanup between scenarios, a bounded crash babysitter, and exactly one retry when — and only when — the upstream core itself segfaults (Ubuntu's optimized build does; the identical deb runs clean locally).
- failsel/nosc now assert the stream-less degradation they exist to pin, the crash-recovery click targets a non-center point (a center click's relative delta is (0,0) and proved nothing), corekill must fail in under 2 s, and the stub logs the options it receives (persist_mode/restore_token finally have wire-level coverage).
- **CI now runs the live-weston wire test** (the test that would have caught the original swapped-header bug never ran in CI before) and a second X11 geometry.
- Input-only sessions click via relative `NotifyPointerMotion` deltas (the core rejects absolute motion without a stream).

## [0.2.4] — 2026-12-28

The real-portal release. `wingtip doctor` said "input ✓ portal RemoteDesktop" while the actual run failed with "portal RemoteDesktop unavailable" on the same machine — because doctor never talked to the portal at all, and neither did any test: the in-process mock mirrored the client's assumptions instead of the portal's behavior. Fixed by testing against the REAL xdg-desktop-portal: the daemon now runs in CI with a stub backend, and that one harness found six production bugs in the portal client, every one of them invisible to the mock and to spec-reading.

### Fixed — portal client (all found by the new real-portal harness)
- **`session_handle_token` was missing from CreateSession** — the real portal core requires it (`xdp-session.c`: "Missing token") and answers the very first call with an error. This was the exact failure behind "no Wayland input backend: portal RemoteDesktop unavailable": no consent dialog ever appeared because the session was refused before it.
- **`session_handle` arrives as a plain string, not an object-path variant** (`g_variant_new_string` in remote-desktop.c) — the strict decode always failed against the real core.
- **The predicted request path used `_` where the real core uses `/`** (`/request/<sender>/<token>`, xdp-request.c): the prediction never matched, so wingtip only received responses slower than its own method reply — instant responses (SelectDevices on KDE records without a dialog; any restore-token fast path) were dropped and hung until the 120s timeout.
- **Request tokens were per-Actor, not per-process**: a second session collided with the first's claimed paths, the core renamed the request with an unpredictable suffix, and the same hang followed.
- **The input coordinate space defaulted to 1920x1080 until a caller called SetStreamSize**: on any other stream geometry the core rejected every click with "Invalid position". The actor now seeds itself from the session's real stream results.
- **Restore tokens were persisted and re-sent without validation**: the real core validates them as UUIDs, so one malformed token from a misbehaving backend wedged every future session at the first call. Tokens are UUID-checked on save, and a portal that rejects a stale token now gets one clean retry without it (self-healing) instead of a permanent failure.
- Decline codes read like diagnoses now ("the consent dialog was denied or dismissed"), and `waylandInput`'s final error carries the actual portal failure instead of collapsing everything into "unavailable".

### Fixed — doctor stops guessing
- The Wayland `input` row was hardcoded ✓ and the "xdg-desktop-portal available" row was a filesystem stat of `/usr/share/xdg-desktop-portal`. Doctor now runs a real side-effect-free CreateSession + Session.Close round trip against the actual portal (no consent dialog involved) and reports the outcome — ✓ only when it genuinely works, ✗ with the real error and a fix when it does not.
- Fix lines are printed only under failing checks (✓ rows no longer carry a "fix:" that made passing checks look broken).

### Fixed — X11 (found by the CI failures this round forced to be reproducible)
- The ZPixmap decoder's 32-bpp big-endian (MSBFirst) mapping had R and B swapped: `[X,R,G,B]` was decoded as if the pad byte were blue — every red pixel on a big-endian server came out blue. The decoder is extracted and unit-tested for both byte orders, both depths, and padded strides.
- The tooltip wrote little-endian BGRx bytes regardless of the server's byte order; on MSBFirst servers every channel scrambled. It now writes `[X,R,G,B]` there.
- `x11.Connect` dials and handshakes under a hard 5-second deadline (xgb has none): a cold or wedged X server — one that accepts the socket but never answers — used to hang wingtip at startup forever. This is also what stalled CI test runs for minutes at a time.
- **The recurring "Xvfb flake" was never a flake**: `go test` runs the e2e and x11 packages' binaries in PARALLEL on the same X server, and their painted windows overwrote each other's pixel assertions (a blue cover window from the e2e is exactly the wrong-blue capture CI kept reporting). CI and `make test-e2e` now run with `-p 1`; four consecutive local combined runs are clean.
- The e2e tooltip-stacking assertion polls for the repaint instead of assuming one fixed sleep (slow shared runners schedule the post-restack repaint a beat late).

### Added
- **CI now runs the real xdg-desktop-portal** (`e2e-real-portal` job): a stub impl backend that responds INSTANTLY — the worst case for request-path prediction, exactly what a restore-token fast path does on real desktops — drives the full flow: CreateSession, SelectDevices with persistence options, SelectSources, combined Start with devices+streams, coordinate mapping, Notify* delivery, restore-token persistence across sessions, probe round trip, and session teardown. Every divergence found here is one the mock could never see.
- `Actor.ProbeSession()`: the side-effect-free round trip that powers doctor.
- `scripts/run-real-portal-test.sh`: runs the same harness locally with a system or extracted portal.

## [0.2.3] — 2026-12-28

The wire-format release: a panic on real compositors led to the discovery that the Wayland wire encoder had size and opcode swapped — and behind it, a whole family of client-vs-mock misunderstandings that only ever met each other. Fixed against libwayland itself, and now tested against a real headless weston.

### Fixed
- **Wayland wire format** (the `makeslice` panic): the message header packs size in the HIGH 16 bits and opcode in the LOW 16 (libwayland `connection.c`), not the other way around. Every event from a real compositor was misdecoded and the very first one crashed `ReadEvent`; requests were garbage too. The mock compositor mirrored the same swap, which is why CI stayed green — the mock now speaks (and only speaks) the real format, pinned byte-for-byte in tests.
- `wl_surface` request opcodes were off by one (the table skipped `destroy` = 0): `Show` sent *destroy* where it meant *attach*, `commit` sent `set_input_region`. All core-protocol constants re-verified against `wayland.xml` and the released `wayland-client-protocol.h`.
- fd arguments occupy **zero** bytes in the message body (SCM_RIGHTS only); the 4-byte placeholder shifted `wl_shm.create_pool`'s size into the fd slot → "invalid size (0)" protocol error on first capture.
- `wl_display` events: `error` (0) is surfaced as the connection's last error; `delete_id` (1) — previously never handled — now recycles client object ids (the object table grew without bound).
- ext-image-copy-capture passes an `ext_image_capture_source_v1` (created via the output source manager) to `create_session`, not a `wl_seat` — a type error every real compositor disconnects for. Live buffer constraints (re-sent on output resize) are honored; frames and buffers are destroyed on every error path (`duplicate_frame` no longer kills the connection); sessions leaked on cancelled creation are torn down.
- Round trips and captures select on the connection's `Dead()` channel: a compositor that dies mid-flight unwedges them instead of hanging forever; `ConnectClient` runs its init round trips under a deadline; `Close` is idempotent (the double-close of the `closed` channel was a crash); `wl_seat` is no longer a hard requirement (weston-headless has none).
- The layer-shell tooltip waits for the first configure before attaching (protocol error on real compositors), re-waits after `Hide` (the documented re-map flow), double-buffers with `wl_buffer.release` tracking, rolls back cleanly when an allocation fails, and destroys its full object tree on `Close`.
- Screencopy: geometry is validated (no more negative/huge allocations from a lying compositor), v3 compositors that offer no shm format fail with a clear error, cancelled captures destroy their buffer.
- Portal: every session-scoped method (`SelectDevices`, `SelectSources`, `Start`, `Notify*`) is addressed to `/org/freedesktop/portal/desktop` with the session handle as the first argument — real xdg-desktop-portal exports nothing but `Session` on the session path, so the entire RemoteDesktop/ScreenCast backend failed against every real portal (the mock re-exported the interfaces there and hid it). `Close` calls the real `org.freedesktop.portal.Session.Close`. `SelectDevices` carries `persist_mode` + `restore_token` so input consent is granted once, not re-asked. `Key("ctrl+question")` types ctrl+shift+slash, not ctrl+slash.
- AEC: the reference ring is re-based onto the mic clock — it ran on its own timeline whose index 0 was the first synthesized sample, seconds after mic index 0, so the echo lag always sat past the 600 ms search window and cancellation silently never engaged (the mic heard wingtip's own TTS and barge-in interrupted the agent).
- GTK4 frontend pins its goroutine with `runtime.LockOSThread` (GTK requires one thread for init + main loop; purego FFI calls migrate otherwise).
- `wingtip --version` / `-v` print the version instead of starting the agent.
- X11: `Key()` resolves the whole combo before pressing anything (Ctrl no longer sticks physically when the main key is missing from the keymap); non-Latin-1 keysyms use the 0x01000000 encoding; shift levels 2+ (AltGr) are refused instead of mistyped; the tooltip window inherits the root depth (no BadMatch on non-24 roots), restacks above windows created after it, and writes deterministic pixels for transparent corners; capture honors scanline padding and the server's image byte order, and the SHM segment is freed on the attach-failure path; `MaskRectInThumb` clips to the thumbnail; `EdgeFlip` no longer teleports the tooltip to the far screen edge.
- Shell gate: a `#` comment ends at the newline, not the end of the string (the gate was blind to every line after a comment on multi-line input); `/proc/<pid>/task/<tid>/environ` is recognized as a credential path; credential directories that are themselves symlinks (or reached through an alias chain) are still recognized — secrets are checked hop by hop.
- Config saves are atomic (temp file + fsync + rename); the self-updater keeps `.old` as a copy and swaps with a single atomic rename, fsyncing the binary and the directory; `VerifyGrammar` retries without `stream_options` like `Complete` does; `/S --5` is rejected instead of scrolling up.
- PipeWire: the stream-error wakeup takes the capture lock (grab no longer sleeps the full timeout through a missed signal); `Close` waits out an in-flight grab before freeing (no use-after-free at shutdown).

### Added
- A live-compositor test (`WINGTIP_TEST_LIVE_WAYLAND=1`): wingtip's client runs against a real headless weston — real registry bytes, real round trips, real object recycling, clean teardown.
- Wire-format pins (get_registry, string args, create_pool-with-fd), a corrupt-size rejection test, bounds-safe event decoding, a screencopy v1 (no `buffer_done`) variant, an ext-copy constraints-change test, a symlink-chain secrets test, and e2e assertions for click coordinates/button, typed keysyms, and the tooltip's restack above windows created after it.

## [0.2.2] — 2026-12-28

The bug-hunt release: a full-repository audit (engine, backends, CI, packaging — every package) plus verification against the real external contracts (the xdg-desktop-portal XML, the stable ext-image-copy-capture protocol, the Linux uinput ABI, the actual piper release tarball) fixed twenty-four defects, added the step checklist view, and made the self-updater flavor-aware.

### Added
- The GTK4 chat has a step checklist: a dedicated panel (not inline transcript lines) accumulates the running task's steps with `✓` / `–` state marks and the objective as its heading, stamps the outcome on completion, stays up for review, and is hidden until a task runs. Fed from the same bus events as the transcript (`TaskStarted`, `StepDone`, `TaskDone`, `TaskFailed`).
- Stage-1 barge-in now actually ducks the voice: the audit found `Router.Duck`/`Unduck` had zero callers, so TTS kept talking over the user during stage 1. `startVoice` wires them — speech onset holds the agent and cuts the active utterance (routine lines stay silent while the user talks), and stage 2 un-ducks on either outcome, so the reply to confirmed speech is audible again (unit-tested end to end alongside the interrupt chain).
- The mic recorder is owned by the session: cancelling the context now closes the mic source, which kills the `pw-record`/`parec`/`arecord` subprocess and ends the read loop — previously it lingered until process exit. `MicSource.Close` is idempotent and concurrency-safe, so the reader loop and the cancellation watchdog can both stop it.
- The piper AEC tap survives odd-length pipe reads: raw S16LE stdout is streamed through a carry-aware copier, so a lone byte at the end of a read is carried into the next one instead of misaligning every subsequent `int16` sample of the echo reference (unit-tested with deliberately odd chunk sizes).
- The GTK4 pill behaves on Wayland now: it is transient to the chat window (so compositors like KDE Plasma 6 keep it in the chat's layer instead of burying an unrelated top-level), it is only mapped — never presented — so it does not raise itself over the user's work, and on GTK ≥ 4.14 it is mapped unfocusable, so it never takes the keyboard.
- Pure-Go calling-convention fixes in the GTK4 bindings: `gtk_window_new` is called with its true zero arguments, and the label left-justify uses `gtk_widget_set_halign` (integer enum) — `gtk_label_set_xalign` takes a C float, which the integer-only purego helper cannot pass without violating the ABI.

### Fixed
- The letter keycodes were computed alphabetically (`30+n`) but Linux numbers its keyboard QWERTY — `KEY_B` is 48, `KEY_M` is 50 — so the uinput and portal backends typed the wrong letter for nearly every word ("hi" typed "hl"). Both paths now share the kernel's real table (pinned against `input-event-codes.h` by tests).
- Portal typing reached the shifted level: uppercase letters and `: ( ) _ + [ ] { } < > ? * & ^ " ~ |` typed lowercase or failed with "no keycode" before; they now wrap `KEY_LEFTSHIFT` exactly like the uinput path, and `Key` combos accept shifted members.
- The self-updater no longer replaces a `gtk` or `desktop` install with the headless build: the binary knows its own flavor (a build-tag constant), downloads the matching tarball (`wingtip-gtk-linux-….tar.gz` etc.), and extracts the flavor's binary name from it — a headless tarball cannot satisfy a GUI update. `wingtip version` and `wingtip update` name the flavor.
- `copyPCM` returns real read errors (anything but `io.EOF` used to be swallowed as success), and a broken piper→player pipe now kills both subprocesses so the failure surfaces instead of silently truncating speech. The tarball download also moved off the 60 s API timeout (slow links aborted healthy multi-megabyte downloads), and a failed rollback is reported with the `.old` path instead of leaving no binary.
- Barge-in has a soft pause: an utterance closes only after ~150 ms of consecutive unvoiced frames, so inter-word gaps stop fragmenting speech into per-word STT confirmations (and the stage-1 hold fires once per utterance, gaps included). The utterance cap counts the hangover too.
- The temp WAV for STT carries a correct header — byte rate 32000 and block align 2 (it duplicated the sample rate and claimed 1-byte blocks, breaking frame-count-validating readers).
- The AEC's first confident delay lock clears only the adaptive weights, keeping the normalization state warm, so the transition neither subtracts against the stale lag-0 alignment nor costs a cold re-convergence.
- The uinput `UI_ABS_SETUP` payload now matches `struct uinput_abs_setup` exactly — 28 bytes with aligned fields (the old packed 26-byte buffer handed the kernel an inverted ABS range), and `OpenUinput` closes the descriptor on every setup error path instead of pinning `/dev/uinput` for the process lifetime.
- The X11 tooltip recreates its SHM pixmap at every size change: the old one kept the first size's scanline pitch, so any shorter/differently-shaped tooltip after a longer one rendered sheared garbage. Its shared fields are also mutex-guarded against the agent's diff loop reading `Bounds`.
- X11 capture decodes per the root depth's real bits-per-pixel (a true 24-bit server no longer produces silently garbled frames) and fails loudly on formats it cannot decode.
- On Wayland, a compositor disconnect ends the read loop cleanly — `ReadEvent` used to map EOF to nil, busy-spinning a core forever. Every captured frame now destroys its `wl_buffer` (the compositor kept one buffer object — and its pool mapping — alive per capture, and pool resizes were pinned forever), and the overlay's buffer/pool are released on resize and close.
- ext-image-copy-capture is now covered end-to-end by the mock compositor (create_session → create_frame → attach/damage/capture on the frame object → ready, buffer and session teardown), after its wire usage was re-verified against the stable protocol XML.
- A cancelled utterance's cleanup can no longer clobber its successor: the router's finisher checks it is still the active utterance before hiding the tooltip, clearing `Busy`, or dropping the cancel handle — exactly the `InterruptAndSay` / barge-in-reply ordering (regression-tested).
- The GTK chat keeps its transcript line breaks (`gtk_text_buffer_insert` was given `len(line)` of a string whose newline lived at `len+1`, collapsing the whole transcript into one run-on line), clears the input with an empty string instead of NULL (submits left the typed text behind and logged a `Gtk-CRITICAL`), and survives a context cancellation that lands before the main loop starts running.
- The portal round trips no longer leak one D-Bus match rule and one 120 s timer per request, and absolute pointer motion passes the session's real stream node id (RemoteDesktop's third argument).
- `waylandInput` closes the portal connection when `StartSession` fails (it used to leak for the process lifetime), and both the portal and the uinput fallback seed the tooltip tracker from the compositor's real output geometry (mode ÷ scale, exposed by the new `Client.OutputSize`) instead of a hardcoded 1920×1080 or the uinput 1000×1000 normalized space.
- `wingtip doctor` no longer reports xdg-desktop-portal "not found" on machines where it is installed (the "maybe" directory probe counts as present now).
- Task memories record the objective again — `TaskDone` carries it, and the memory's GOAL line used to duplicate the summary.
- `/W` and `/P` stop their deadline timers when they end early (a bare `time.After` held up to an hour of MaxSeconds in memory per watch); the shell gate's children inherit `XDG_RUNTIME_DIR` and `DBUS_SESSION_BUS_ADDRESS` so the advertised `systemctl --user` / `journalctl` / `notify-send` tools actually reach the session bus; a typed line that races a prompt timeout falls through to the command loop instead of vanishing; and managed mode rejects `model_url`/`mmproj_url` without the matching filename at validation time, before the server ever starts with `-m ""`.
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
