# Contributing to wingtip

wingtip is pure Go (plus optional GTK4 via build tags) and keeps a hard line on lightness: no Electron, no Chromium, no cgo in the default (headless) build, no new heavyweight dependencies without a very good reason.

## Dev setup

```bash
go 1.27+
make build          # headless flavor (CGO_ENABLED=0, static)
make build-gtk      # chat-window flavor (needs libgtk-4-dev; used by CI too)
make test           # unit tests
make test-e2e       # needs Xvfb + dbus-daemon: X11 e2e + mock portal + mock model server
make lint           # go vet + staticcheck (if installed)
```

e2e prerequisites on Debian/Ubuntu: `sudo apt install xvfb dbus-x11`. CI installs them automatically; locally `xvfb-run` and `dbus-run-session` wrap the tests.

## Code rules

- Every package lives under `internal/`; public API is the CLI and the config files.
- Long operations take `context.Context`; no tight loops polling pixels or the X server — waits sleep, captures are event/settle-driven.
- Memory discipline: one frame in flight, downsample immediately, thumbnails are 160×100 gray.
- New verbs: edit `build/grammar/wingtip.gbnf`, `internal/protocol`, the fallback regexes, `internal/agent` dispatch, and **add tests for all three** plus docs (`docs/protocol.md`).
- Commit style: conventional commits (`feat(agent): add @G drag verb`); keep history linear.

## Verification bar

A feature is "done" when: unit tests + e2e (where applicable) pass, `wingtip doctor` output stays truthful, and docs are updated. Features that need a real desktop session (portal consent dialogs, live mic) get a row in `docs/backends.md#manual-checks` — never a silent "works on my machine".

## Reporting bugs

Open an issue with `wingtip doctor` output attached. Security issues: see `SECURITY.md`.
