# Desktop & display-server backends

wingtip never hardcodes a compositor or session type. Backends are chosen by probing `WAYLAND_DISPLAY`, `XDG_SESSION_TYPE`, `XDG_CURRENT_DESKTOP`, and live capability checks. `wingtip doctor` prints the full decision table.

## Support matrix (v0.1.0)

| Desktop | Session | Capture | Input | Overlay tooltip |
| --- | --- | --- | --- | --- |
| KDE Plasma 6 | Wayland | ext-image-copy-capture / portal ScreenCast + PipeWire | portal RemoteDesktop (`uinput` fallback) | layer-shell (Plasma supports it) |
| GNOME | Wayland | portal ScreenCast + PipeWire | portal RemoteDesktop (`uinput` fallback) | xdg positioned tooltip (graceful fallback, no layer-shell on GNOME) |
| Sway / Hyprland / river / niri / labwc | Wayland (wlroots) | wlr-screencopy | `uinput` / portal | layer-shell |
| KDE / XFCE / i3 / Openbox / anything | X11 | XShm (MIT-SHM) | XTest | override-redirect + XShape empty input region |

All Wayland capture paths produce native compositor frames — **never** black XWayland captures of native Wayland windows, and never restricted to a single-window `--private` mode.

## Wayland details

- **ScreenCast portal:** `org.freedesktop.portal.ScreenCast` with `persist_mode=2` and a stored `restore_token` — consent is granted once, not spammed. The RemoteDesktop portal session combines capture + input: `CreateSession` → `SelectSources`/`SelectDevices` → `Start` (returns devices + streams + new restore token) → `NotifyPointerMotionAbsolute` etc. over the stream's coordinate space.
- **PipeWire:** frames arrive via the portal's PipeWire node; wingtip ships a **pure-Go PipeWire client** negotiating raw BGRx/BGRA memfd frames — no GStreamer, no libpipewire linkage, no cgo.
- **wlroots screencopy / ext-image-copy-capture:** direct compositor protocols for compositors that support them — no consent dialogs needed on local sessions, no portal round-trip.
- **uinput:** `/dev/uinput` virtual device fallback where permissions permit (`input` group). `wingtip doctor` tells you the exact `usermod` line if not.
- **HiDPI:** the model works in normalized 0..1000 coordinates over the captured image; each backend maps normalized → physical pixels (buffer space) → its own logical/portal coordinate space. A `1.78×` scale on 1920×1200 is handled transparently and is covered by unit tests.

## X11 details

- **Capture:** MIT-SHM full-screen reads (no per-frame full RGBA copies beyond the destination; downsample immediately).
- **Input:** XTest synthetic events.
- **Tooltip:** override-redirect window, click-through via an empty XShape input region, SHM-updated pixels rendered by wingtip's own pure-Go text renderer.
- **Takeover monitor:** XRecord global input hooks (evdev preferred when `/dev/input/event*` is readable).

## `wingtip doctor`

Detects and prints: session type, compositor, DPI/scale, chosen backends, portal availability (`org.freedesktop.portal.*` D-Bus names), `/dev/input/event*` group membership, uinput writability, optional voice tooling (piper, sherpa-onnx, pw-record/paplay/…), plus exact one-line fix commands for anything missing.

## Manual checks (not automatable in CI)

CI verifies X11 end-to-end under Xvfb, portal D-Bus flows against a mock portal, and the PipeWire protocol against a mock PipeWire server. Two things genuinely need a human at a real desktop:

1. **Interactive portal consent dialogs** (the first-run GNOME/KDE screen-share approval and restore-token grant).
2. **Real-microphone AEC** quality — the pure-Go NLMS canceller is unit-tested against synthesized echo, but acoustic conditions vary; `wingtip doctor --voice` runs a live loopback check.
