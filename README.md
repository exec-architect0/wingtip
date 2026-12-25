# wingtip

**A universal, production-ready computer-use agent for Linux desktops — X11 and Wayland, cloud models or fully local. One static Go binary. No Electron, no Chromium, no Python venvs.**

wingtip is an open competitor to OpenAI Skydive for everyone on Linux: it sees your screen, moves your cursor, types, and talks — while *you* stay in control, and while your frames and voice stay on *your* machine if you want them to.

- **For everyday users:** works out of the box with any OpenAI-compatible cloud key, with a clean voice + chat experience and a `wingtip doctor` that tells you exactly what to fix if something is missing.
- **For power users:** point it at your own local `llama.cpp` / `ik_llama.cpp` server, or let wingtip *manage* one for you (GGUF + mmproj + LoRA). Everything is configurable; nothing phones home.
- **For every desktop:** X11 fully verified end-to-end; native Wayland for wlroots compositors and Plasma 6.1+ (screencopy / ext-image-copy-capture + RemoteDesktop portal with restore-token consent); GNOME input via portal with capture landing in v0.2 — never black XWayland frames, never Electron.

## What it does

Give wingtip a task by voice, chat, or hotkey — "open Firefox, search for cheap flights to Lisbon, and bookmark the top three":

1. It **captures your screen** (portal/PipeWire on Wayland, XShm on X11), downsamples, and streams frames to a vision model.
2. It **acts one step at a time** — click, type, scroll, drag, key combo, or a safely-gated shell command — with settle windows and pre-click diff checks so it never clicks blind into a screen that changed mid-generation.
3. It **talks to you** through a click-through cursor tooltip: every line the model says appears next to your cursor, and is spoken aloud when the voice stack is enabled. Barge in at any time — speech or simply grabbing the mouse — and wingtip pauses instantly, replans, and never fights you for the cursor.
4. It **finishes cleanly**: `@D` ends the task, interrupts speech, and speaks the completion line.

It never tight-polls pixels, never spin-waits, and sits nearly asleep while blocked on inference, D-Bus, or audio. Idle RSS for the app itself is ~15–30 MB — it stays snappy on an 8 GB laptop with a small multimodal GGUF at `-c 16384`.

## Quick install

```bash
# download from GitHub Releases (see link on the repo page)
curl -L -o wingtip.tar.gz https://github.com/exec-architect0/wingtip/releases/latest/download/wingtip-linux-amd64.tar.gz
tar xf wingtip.tar.gz
sudo install -m755 wingtip /usr/local/bin/wingtip    # or anywhere in $PATH
wingtip init      # first-run configuration wizard
```

Or build from source (Go 1.27+):

```bash
git clone https://github.com/exec-architect0/wingtip
cd wingtip && make install
```

### Clean uninstall

```bash
wingtip uninstall        # removes binary, ~/.config/wingtip, ~/.local/share/wingtip, ~/.cache/wingtip
```

`wingtip update` performs an atomic self-update: fetch latest GitHub Release, verify SHA256SUMS, swap the binary in place.

## `wingtip doctor`

Prints the detected session, compositor, DPI/scale, active capture/input/overlay backends, hardware-takeover permissions, portal availability, voice tooling — and exact one-line fix commands for anything missing, e.g.:

```
session        : wayland (KDE, WAYLAND_DISPLAY=wayland-0)
compositor     : kwin_wayland (Plasma 6)
scale          : 2.0 (HiDPI)
capture        : portal ScreenCast (restore_token stored)   ✓
input          : portal RemoteDesktop                       ✓
overlay        : layer-shell (tooltip)                     ✓
takeover       : evdev /dev/input/event* readable          ✓
voice.stt      : sherpa-onnx + parakeet-tdt-0.6b-v3 int8   ✓
fix            : add yourself to the 'input' group for uinput fallback:
                 sudo usermod -aG input $USER  (then re-login)
```

## Inference: three modes, everyone covered

wingtip speaks the OpenAI-compatible chat API with vision (`image_url` parts) and streaming — any provider works.

| Mode | Who it's for | Config |
| --- | --- | --- |
| **1. Cloud key** | everyday users | `base_url`, `api_key`, `model` for any OpenAI-compatible vision endpoint |
| **2. Existing local server** | power users | e.g. `http://127.0.0.1:8080/v1` + model name + optional key (llama.cpp, ik_llama.cpp, vLLM, LM Studio…) |
| **3. Managed llama.cpp** | "just make it work, locally" | wingtip downloads & runs a standard `llama-server` underneath (GGUF + mmproj + optional LoRA, `-c 16384`), no reinvented inference stack |

In mode 3 (and any llama.cpp-compatible server), wingtip constrains decoding with **one single static GBNF grammar** — a lean `@`-verb action protocol (click / type / key / scroll / drag / shell / watch / pause / ask / think / done) with an optional one-line speech prefix, so every turn is fast, parseable, and cache-friendly. Cloud endpoints get a tolerant fallback parser instead. See `docs/protocol.md`.

## Architecture in one paragraph

Two independent loops: the **outer loop** (always on) listens for voice, chat, and hotkeys, keeps personality/memory/timers, and handles interrupts; the **inner task loop** runs `capture → screen-diff gate → stream LLM → action → settle → repeat` only while a task is active. A **hardware takeover guard** (evdev, X11 fallback) pauses the inner loop the instant a human touches the physical mouse/keyboard. Screen-diff gating means unchanged frames are never re-sent — just a `[screen unchanged]` marker, keeping prompt caches hot on the local server. Near 80% of the context window, one explicit compaction pass (GOAL/DONE/STATE/OPEN) folds history while keeping the last 1–2 live frames. Full detail: `docs/architecture.md`.

## Safety model (borrowed from the best, minus the bloat)

- **Observation-bound actions:** before any click, wingtip diffs the exact target box against the frame the model actually saw; if that spot changed mid-generation, the stale click is cancelled and the model re-looks.
- **Gated shell:** `@X` runs a command on its own only when the whole line is read-only — binaries called by bare name that cannot change anything, in their read-only forms, with no redirection to a file, no `$`/backtick expansion and no argument naming a credential store such as `~/.ssh`. Everything else asks first in the chat window, and no answer within two minutes is a denial. No MCP servers, no sudo. Full rules: `docs/shell-gate.md`.
- **Reconcile, never replay:** after any interrupt (barge-in, takeover, error), executed actions are logged to context and the plan is rebuilt against the freshly observed screen — nothing is blindly re-submitted.
- **Never fights the user:** physical input instantly pauses the agent; every wait (`@W`, `@P`) wakes immediately on your voice or your hands.

## Documentation

- `docs/research-synthesis.md` — the OpenAI Skydive + NVIDIA NOCA analysis behind wingtip's design
- `docs/protocol.md` — the `@`-verb protocol and single static GBNF grammar, in full
- `docs/architecture.md` — loops, cancellation, compaction, memory/RAM budget
- `docs/backends.md` — Wayland (Plasma 6 / GNOME / wlroots) + X11 backend matrix, HiDPI mapping, permissions
- `docs/skills-guide.md` — user skills, notes, personality, persistent memory

## Status

v0.1.0 — the core engine (two loops, GBNF protocol, screen-diff gating, pre-click diff checks, anti-loop, compaction), the **X11 backends and the whole agent run are verified end-to-end in CI under a real Xvfb server** (real frames captured, real clicks delivered, shell output round-tripped); the Wayland client and portal flows are verified against protocol-faithful mocks; interactive portal consent and real-microphone AEC need a desktop session and are documented as manual checks (`docs/backends.md`). The chat interface in v0.1.0 is the terminal (TUI) + the click-through tooltip; the GTK floating pill/chat window is on the v0.2 roadmap — the shipped binary is fully static with zero cgo.

MIT licensed. Contributions welcome — see `CONTRIBUTING.md`.
