# Desktop & display-server backends — verified status (v0.2.0)

wingtip never hardcodes a compositor or session type. Backends are chosen by probing `WAYLAND_DISPLAY`, `XDG_SESSION_TYPE`, `XDG_CURRENT_DESKTOP`, and live capability checks. `wingtip doctor` prints the whole decision table with fix commands.

## Verified support matrix (v0.2.0)

What "verified" means here: exercised end-to-end in CI by real servers/protocol-faithful mocks (Xvfb, a D-Bus mock portal, a mock compositor, a mock model server). Rows marked *manual* need a real desktop session and are documented below.

| Desktop | Session | Capture | Input | Overlay tooltip | Verification |
| --- | --- | --- | --- | --- | --- |
| Anything (KDE/XFCE/i3/Openbox…) | **X11** | XShm (MIT-SHM) ✓ | XTest ✓ | override-redirect + XShape click-through ✓ | **CI end-to-end** (Xvfb): real frames, real clicks delivered as ButtonPress, tooltip visible in captures, full agent run |
| Sway / Hyprland / river / labwc | Wayland (wlroots) | wlr-screencopy ✓ | portal RemoteDesktop ✓ (uinput fallback) | layer-shell ✓ | **CI**: protocol round-trips against a mock compositor (fd passing, frame copy, pixel delivery); portal D-Bus against a mock portal; agent wiring compiled + unit-level |
| KDE Plasma 6.1+ | Wayland | ext-image-copy-capture ✓ | portal RemoteDesktop ✓ | layer-shell (Plasma supports it) | Same mock-based verification as wlroots |
| GNOME (and portal-only compositors) | Wayland | portal ScreenCast → PipeWire ✓ (`desktop` build) | portal RemoteDesktop ✓ | graceful: no tooltip (GNOME has no layer-shell) | input and ScreenCast session handling verified via mock portal; the PipeWire capture client builds against libpipewire 1.4 in CI, and the GTK-smoke desktop job exercises the real widget stack; live portal consent is a manual check |
| Any | — | — | uinput fallback ✓ (needs `input` group) | — | ioctl wiring + unit tests; device creation needs real `/dev/uinput` (manual) |

## What this means in practice

- **On X11 everything works today**, verified end-to-end under Xvfb in CI — including the full agent loop: capture → screen-diff gating → model turn → real click landing on the X server → shell gate → `/D`.
- **On wlroots compositors and Plasma 6.1+** all backend protocols are implemented and mock-verified; the real-compositor handshake needs a desktop session (one manual check, below).
- **GNOME**: input works via the portal; capture is the portal's ScreenCast stream consumed through PipeWire. The client-node protocol is far too large to reimplement honestly, so the `desktop` build tag links libpipewire (cgo) and connects to the portal's private PipeWire socket, honoring the VideoCrop meta that mutter pads its buffers with; the default pure build reports the limit with the build hint. The pure build stays pure: no fake frames, ever.
- **Never**: XWayland black-frame captures of native Wayland windows, single-window `--private` modes, Electron.

## Wayland details

- **wlr-screencopy / ext-image-copy-capture**: direct compositor protocols — no consent dialogs on local sessions, no portal round trip, raw SHM frames. Pure Go (see `internal/wayland`).
- **RemoteDesktop portal**: `CreateSession` → `SelectDevices` → `ScreenCast.SelectSources` (combined, `persist_mode=2`) → `Start` — with a stored `restore_token`, consent is granted once, not re-asked. `StartSession` returns the stream list (node id, position/size, and portal v6+ `pipewire-serial`); `OpenPipeWireRemote` hands wingtip the portal's private PipeWire socket, and the desktop build reads frames from it. `NotifyPointerMotionAbsolute`/`NotifyPointerButton`/`NotifyKeyboardKeycode` carry the input. Verified against a mock portal under `dbus-run-session`.
- **uinput**: `/dev/uinput` virtual device fallback where permissions permit (`input` group).
- **HiDPI**: the model works in normalized 0..1000 coordinates over the captured image; backends map to their own coordinate spaces.
- **Takeover guard**: evdev `/dev/input/event*` (preferred, needs `input` group) — on X11 a light pointer-motion monitor with injection-timestamp filtering is the fallback (200 ms `QueryPointer` poll, never pixel loops).

## X11 details

- **Capture:** MIT-SHM full-screen reads with a socket `GetImage` fallback for remote/SHM-less servers.
- **Input:** XTest synthetic events with a server-derived keycode table (letters, digits, symbols, modifiers, combos, F-keys, arrows).
- **Tooltip:** override-redirect window, empty XShape input region (click-through), SHM-pixmap background, pure-Go text rendering.

## `wingtip doctor`

Detects and prints: session type, compositor, DPI/scale, chosen backends, portal availability, `/dev/input/event*` readability, uinput writability, optional voice tooling (piper, sherpa-onnx, pw-record/pw-play/…), plus exact one-line fix commands for anything missing.

## Manual checks (cannot be automated in CI)

1. **Interactive portal consent dialogs** — the first-run GNOME/KDE screen-share approval (restore-token grant) on a real desktop.
2. **Real-compositor capture** — screencopy/ext-image-copy-capture on Sway/Hyprland/Plasma 6.1+ (CI verifies the protocol against the mock compositor; the one-time real-desktop smoke test is: `wingtip doctor` shows a capture backend, run a short task).
3. **Real-microphone AEC** — the pure-Go frequency-domain canceller is unit-tested against synthesized echo paths (multipath, 200–562 ms latency, double talk, headphone passthrough); acoustic conditions vary. `wingtip doctor --voice` guidance is printed by `wingtip voice init`.
4. **uinput device creation** — needs real `/dev/uinput`.
