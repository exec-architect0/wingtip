# Changelog

All notable changes to wingtip are documented here. Format follows Keep a Changelog; versions are semantic.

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
