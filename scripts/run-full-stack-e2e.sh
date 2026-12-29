#!/bin/bash
# FULL-STACK, start-to-finish wingtip run against real KDE Plasma
# software — no stand-ins for anything wingtip's code touches:
#
#	kwin_wayland --virtual  real Plasma compositor (session, outputs,
#	                        layer-shell overlay)
#	pipewire                real daemon + real SPA video source node
#	xdg-desktop-portal      real core: consent, permissions, the fd
#	                        handover to the daemon
#	stub-backend            instant consent; its stream targets the REAL
#	                        pipewire node so capture gets REAL frames
#	mock-model              grammar-faithful scripted model server
#	wingtip (desktop)       the REAL binary, full flavor, runs a task
#
# Phase A: library-level assertions (real frames, real overlay, exact
#          input coordinates) — internal/e2ewayland.
# Phase B: the wingtip BINARY from process start to task completion,
#          driven through its terminal chat, every startup stage
#          asserted, transcript printed in full.
#
# CI (all components from apt):
#   dbus-run-session -- scripts/run-full-stack-e2e.sh
# Local (extracted Plasma stack in the sandbox): same command — the
# script auto-detects the extraction under /tmp/kwin.
set -euo pipefail
cd "$(dirname "$0")/.."

GO=${GO:-go}
WORK=${WORK:-$(mktemp -d)}
echo "HARNESS WORK DIR: $WORK"
FAIL() { echo "FULL-STACK E2E: FAILED — $1" >&2; exit 1; }
PORTAL_PID=""
cleanup() {
  pkill -x wingtip 2>/dev/null || true
  # END-ANCHORED on purpose: the CI wrapper carries the portal PATH in
  # its own command line (dbus-run-session -- env PORTAL_BIN=…/xdg-
  # desktop-portal scripts/…), and a bare -f pattern matches the WRAPPER
  # — killing the job itself after the harness already passed (exit 143
  # on the first runner run). Match only processes whose command line
  # IS the portal binary, and kill our own instance by pid regardless.
  pkill -f '/xdg-desktop-portal$' 2>/dev/null || true
  [ -n "$PORTAL_PID" ] && kill "$PORTAL_PID" 2>/dev/null || true
  pkill -x stub-backend 2>/dev/null || true
  pkill -x kwin_wayland 2>/dev/null || true
  pkill -x pipewire 2>/dev/null || true
  pkill -x wireplumber 2>/dev/null || true
  pkill -x mock-model 2>/dev/null || true
}
trap cleanup EXIT

# ---- environment: real components from PATH, or the sandbox extraction
KWIN_BIN=${KWIN_BIN:-$(command -v kwin_wayland || echo /tmp/kwin/ux/usr/bin/kwin_wayland)}
# The portal daemon is NOT in PATH on Debian/Ubuntu (it lives in
# /usr/libexec, only bus-activation references it) — try every known
# location before failing, so the same script runs on apt runners and
# against the sandbox extraction.
PORTAL_BIN=${PORTAL_BIN:-}
if [ -z "$PORTAL_BIN" ]; then
  for c in "$(command -v xdg-desktop-portal || true)" \
           /tmp/xdp/ux/usr/libexec/xdg-desktop-portal \
           /usr/libexec/xdg-desktop-portal \
           /usr/lib/xdg-desktop-portal/xdg-desktop-portal; do
    if [ -n "$c" ] && [ -x "$c" ]; then PORTAL_BIN="$c"; break; fi
  done
fi
[ -n "$PORTAL_BIN" ] || FAIL "no xdg-desktop-portal binary found (set PORTAL_BIN)"
PW_BIN=${PW_BIN:-$(command -v pipewire || echo /tmp/kwin/ux/usr/bin/pipewire)}
PWCLI_BIN=${PWCLI_BIN:-$(command -v pw-cli || echo /tmp/kwin/ux/usr/bin/pw-cli)}
if [ -d /tmp/kwin/ux ]; then
  export LD_LIBRARY_PATH="/tmp/kwin/ux/usr/lib/x86_64-linux-gnu:/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/libproxy:/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/kwin:/tmp/xdp/ux/usr/lib/x86_64-linux-gnu${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
  export SPA_PLUGIN_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/spa-0.2
  export PIPEWIRE_MODULE_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/pipewire-0.3
  export QT_PLUGIN_PATH=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/qt6/plugins
  export QML2_IMPORT_PATH=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/qt6/qml
  export XDG_DATA_DIRS="/tmp/kwin/ux/usr/share:/usr/local/share:/usr/share"
  CGO_INCS="-I/tmp/kwin/ux/usr/include/pipewire-0.3 -I/tmp/kwin/ux/usr/include/spa-0.2"
  CGO_LIBDIR="-L/tmp/kwin/ux/usr/lib/x86_64-linux-gnu"
  PKGDIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/pkgconfig
else
  CGO_INCS=""; CGO_LIBDIR=""; PKGDIR=""
fi

export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/tmp/xdg-run}
mkdir -p "$XDG_RUNTIME_DIR" && chmod 700 "$XDG_RUNTIME_DIR"

# ---- build everything from this tree
echo "== building wingtip (desktop flavor), stub backend, mock model"
PKG_CONFIG_PATH="$PKGDIR" CGO_CFLAGS="$CGO_INCS" CGO_LDFLAGS="$CGO_LIBDIR" \
  CGO_CFLAGS_ALLOW=".*" CGO_LDFLAGS_ALLOW=".*" \
  "$GO" build -tags "desktop gtk" -o "$WORK/wingtip" ./cmd/wingtip || FAIL "desktop build"
"$GO" build -o "$WORK/stub-backend" ./internal/portal/testdata/stub-backend/ || FAIL "stub build"
"$GO" build -o "$WORK/mock-model" ./internal/llm/llmtest/testdata/mock-model/ || FAIL "mock build"

# ---- 1. real pipewire daemon with a real video source node.
# The STOCK daemon config verbatim (proven to run in this environment)
# plus a pipewire.conf.d drop-in adding the video source node — pipewire
# merges drop-in sections, so nothing else about the daemon changes.
mkdir -p "$WORK/pw/pipewire.conf.d"
PW_SHARE=${PW_SHARE:-$(dirname "$(dirname "$PW_BIN")")/share/pipewire}
[ -d "$PW_SHARE" ] || PW_SHARE=/tmp/kwin/ux/usr/share/pipewire
cp "$PW_SHARE"/*.conf "$WORK/pw/" 2>/dev/null || true
cp -r "$PW_SHARE"/filter-chain "$WORK/pw/" 2>/dev/null || true
cat > "$WORK/pw/pipewire.conf.d/10-e2e-src.conf" <<'EOF'
context.spa-libs = {
  "videotestsrc" = "videotestsrc/libspa-videotestsrc"
}
context.objects = [
  { factory = adapter
    args = {
      factory.name = videotestsrc
      node.name = "e2e-video-src"
      media.type = "Video"
      media.category = "Capture"
      media.role = "Screen"
    }
  }
]
EOF
export PIPEWIRE_CONFIG_DIR="$WORK/pw"
# a stale socket or an orphan daemon from a previous run must never be
# mistaken for this run's daemon (portal pattern end-anchored: see the
# cleanup trap for why a bare -f would kill the CI wrapper itself)
pkill -x pipewire 2>/dev/null || true
pkill -x wireplumber 2>/dev/null || true
pkill -f '/xdg-desktop-portal$' 2>/dev/null || true
sleep 0.5
rm -f "$XDG_RUNTIME_DIR"/pipewire-0*
"$PW_BIN" >"$WORK/pw.log" 2>&1 &
for i in $(seq 1 50); do if [ -S "$XDG_RUNTIME_DIR/pipewire-0" ]; then break; fi; sleep 0.2; done
[ -S "$XDG_RUNTIME_DIR/pipewire-0" ] || { cat "$WORK/pw.log"; FAIL "pipewire daemon never came up"; }
# the SESSION MANAGER: on a real desktop wireplumber is what links a
# portal capture stream to its source node — without it the link is
# never created and no frames ever flow. Same software here.
WP_BIN=${WP_BIN:-$(command -v wireplumber || echo /tmp/kwin/ux/usr/bin/wireplumber)}
if [ -d /tmp/kwin/ux ]; then
  export WIREPLUMBER_MODULE_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/wireplumber-0.5
fi
"$WP_BIN" >"$WORK/wp.log" 2>&1 &
sleep 2
NODE=""
for i in $(seq 1 50); do
  NODE=$("$PWCLI_BIN" ls Node 2>/dev/null | awk '$1=="id"{id=$2} /e2e-video-src/{print id}' | head -1 | tr -d ',')
  if [ -n "$NODE" ]; then break; fi
  sleep 0.2
done
[ -n "$NODE" ] || { echo "PWCLI sees:"; "$PWCLI_BIN" ls Node 2>&1 | head; echo "processes:"; ps aux | grep pipewire | grep -v grep; echo "runtime dir: $XDG_RUNTIME_DIR"; ls -la "$XDG_RUNTIME_DIR" | head; FAIL "no e2e-video-src node in the real daemon"; }
echo "== pipewire: real daemon up, video node id $NODE"

# ---- 2. real kwin (Plasma)
rm -f "$XDG_RUNTIME_DIR/kwin-e2e"*
"$KWIN_BIN" --virtual --no-lockscreen --socket=kwin-e2e >"$WORK/kwin.log" 2>&1 &
for i in $(seq 1 60); do if [ -S "$XDG_RUNTIME_DIR/kwin-e2e" ]; then break; fi; sleep 0.25; done
[ -S "$XDG_RUNTIME_DIR/kwin-e2e" ] || { cat "$WORK/kwin.log"; FAIL "kwin never came up"; }
echo "== kwin: real Plasma compositor up (socket kwin-e2e)"

# ---- 3. real portal core + instant-consent stub backend
mkdir -p "$WORK/portals" "$WORK/home/.config/wingtip"
cat > "$WORK/portals/e2e.portal" <<'EOF'
[portal]
Name=e2e
DBusName=org.freedesktop.impl.portal.desktop.wingtiptest
Interfaces=org.freedesktop.impl.portal.RemoteDesktop;org.freedesktop.impl.portal.ScreenCast;
UseIn=wingtiptest
EOF
export XDG_DESKTOP_PORTAL_DIR="$WORK/portals"
export XDG_CURRENT_DESKTOP=wingtiptest
export WINGTIP_STUB_MODE=instant
export WINGTIP_STUB_NODE_ID="$NODE"
export WINGTIP_STUB_STREAM_SIZE=640x480
export WINGTIP_STUB_LOG="$WORK/stub.log"
rm -f "$WORK/stub.log"
"$WORK/stub-backend" "$WORK/stub.log" &
STUB_NAME=org.freedesktop.impl.portal.desktop.wingtiptest
for i in $(seq 1 50); do if gdbus wait --session --timeout 1 "$STUB_NAME" 2>/dev/null; then break; fi; sleep 0.2; done
gdbus wait --session --timeout 2 "$STUB_NAME" 2>/dev/null || FAIL "stub backend never claimed its name"
# no bus activation: only the harness starts a portal
sudo rm -f /usr/share/dbus-1/services/org.freedesktop.portal.Desktop.service 2>/dev/null || rm -f /usr/share/dbus-1/services/org.freedesktop.portal.Desktop.service 2>/dev/null || true
"$PORTAL_BIN" >"$WORK/xdp.log" 2>&1 &
PORTAL_PID=$!
for i in $(seq 1 50); do if gdbus wait --session --timeout 1 org.freedesktop.portal.Desktop 2>/dev/null; then break; fi; sleep 0.2; done
gdbus wait --session --timeout 2 org.freedesktop.portal.Desktop 2>/dev/null || { cat "$WORK/xdp.log"; FAIL "portal core never came up"; }
echo "== portal: real core up, instant consent via stub backend"

# ---- 4. the mock model server
export WINGTIP_MOCK_PORT=18081
"$WORK/mock-model" >"$WORK/mock.out" 2>&1 &
for i in $(seq 1 30); do if grep -q MOCK_URL "$WORK/mock.out" 2>/dev/null; then break; fi; sleep 0.2; done
MOCK_URL=$(grep -oE 'http://[^ ]+' "$WORK/mock.out" | head -1)
[ -n "$MOCK_URL" ] || { cat "$WORK/mock.out"; FAIL "mock model never came up"; }
echo "== mock model up at $MOCK_URL"

export WAYLAND_DISPLAY=kwin-e2e

# ---- Phase A: library-level assertions on the live stack
echo "== PHASE A: library assertions (real frames, overlay, input wire)"
WINGTIP_TEST_FULL_E2E=1 WINGTIP_STUB_NODE_ID="$NODE" WINGTIP_STUB_LOG="$WORK/stub.log" \
  PKG_CONFIG_PATH="$PKGDIR" CGO_CFLAGS="$CGO_INCS" CGO_LDFLAGS="$CGO_LIBDIR" \
  CGO_CFLAGS_ALLOW=".*" CGO_LDFLAGS_ALLOW=".*" \
  "$GO" test -tags "desktop gtk" -count=1 -v -timeout 120s ./internal/e2ewayland/ \
  || FAIL "phase A"

# ---- Phase B: the REAL BINARY, start to finish
echo "== PHASE B: the wingtip binary, start to finish"
cat > "$WORK/home/.config/wingtip/wingtip.toml" <<EOF
[inference]
mode = "local-server"
base_url = "$MOCK_URL"
model = "mock-vision"

[ui]
chat = "tui"

[agent]
no_takeover = true
EOF
export HOME="$WORK/home"
export XDG_CONFIG_HOME="$WORK/home/.config"
# fresh stub log for phase B: restart the backend (the portal re-resolves
# it by name; the old instance dies with the portal's proxy)
pkill -x stub-backend 2>/dev/null || true
rm -f "$WORK/stub.log"
"$WORK/stub-backend" "$WORK/stub.log" &
for i in $(seq 1 50); do if gdbus wait --session --timeout 1 "$STUB_NAME" 2>/dev/null; then break; fi; sleep 0.2; done

set +e
( echo "click the square, then type hello, then finish"; sleep 50 ) | \
  timeout 65 "$WORK/wingtip" >"$WORK/transcript.out" 2>"$WORK/wingtip.err"
RC=$?
set -e
echo "---- wingtip exit: $RC"
echo "-------- STARTUP LOG (stderr) --------"
cat "$WORK/wingtip.err"
echo "-------- TRANSCRIPT (stdout) --------"
cat "$WORK/transcript.out"
echo "-------- STUB BACKEND WIRE LOG --------"
cat "$WORK/stub.log" 2>/dev/null || echo "(empty)"
echo "---------------------------------------"

for want in \
  "consent: input granted" \
  "capture: connecting to the portal" \
  "capture: portal stream connected" \
  "tooltip: ready" \
  "chat: opening the front end" ; do
  grep -q "$want" "$WORK/wingtip.err" || FAIL "missing startup stage: $want"
done
grep -q '"event":"notify_button"\|"event":"notify_keycode"\|"event":"notify_motion_absolute"' "$WORK/stub.log" \
  || FAIL "no input injection reached the portal backend"
grep -q "full stack" "$WORK/transcript.out" || FAIL "task never produced output"
echo "FULL-STACK E2E: PASSED — real kwin, real pipewire frames, real portal, real binary"
