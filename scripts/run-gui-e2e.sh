#!/bin/bash
# GUI END-TO-END: the REAL wingtip GTK chat window answering a question,
# in a real session, driven the way a user drives it.
#
#	Xvfb            the display
#	kwin --virtual   real Plasma compositor (layer-shell tooltip lives here)
#	pipewire + wp    real daemon (portal capture stream)
#	portal + stub    real core, instant consent, real video node
#	mock-model       the "question" scenario: one speech-only reply —
#	                the exact turn class of the "I asked if it can see
#	                my screen and it was silent" report
#	wingtip (gtk)    the REAL binary, chat = gtk
#
# The typed question goes in through wingtip's own XTEST actor (click
# the entry, type, Return) — the same input injection path wingtip uses
# on desktops. The conversation is asserted from the window's
# plain-text transcript mirror (WINGTIP_GTK_TRANSCRIPT_LOG) and a
# screenshot is taken for the layout audit.
#
# Usage: scripts/run-gui-e2e.sh   (from the repo; needs the extracted
# Plasma stack under /tmp/kwin or system packages + Xvfb + ImageMagick)
set -euo pipefail
cd "$(dirname "$0")/.."

GO=${GO:-go}
WORK=${WINGTIP_GUI_E2E_WORK:-$(mktemp -d)}
echo "GUI E2E WORK DIR: $WORK"
FAIL() { echo "GUI E2E: FAILED — $1" >&2; exit 1; }
cleanup() {
  pkill -x wingtip 2>/dev/null || true
  pkill -f xdg-desktop-portal$ 2>/dev/null || true
  pkill -x stub-backend 2>/dev/null || true
  pkill -x kwin_wayland 2>/dev/null || true
  pkill -x pipewire 2>/dev/null || true
  pkill -x wireplumber 2>/dev/null || true
  pkill -x Xvfb 2>/dev/null || true
  pkill -x mock-model 2>/dev/null || true
}
trap cleanup EXIT

# ---- environment: the extracted Plasma stack, or system packages
if [ -d /tmp/kwin/ux ]; then
  export LD_LIBRARY_PATH="/tmp/kwin/ux/usr/lib/x86_64-linux-gnu:/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/libproxy:/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/kwin${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
  export SPA_PLUGIN_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/spa-0.2
  export PIPEWIRE_MODULE_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/pipewire-0.3
  export QT_PLUGIN_PATH=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/qt6/plugins
  export QML2_IMPORT_PATH=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/qt6/qml
  export XDG_DATA_DIRS="/tmp/kwin/ux/usr/share:/usr/local/share:/usr/share"
  export WIREPLUMBER_MODULE_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/wireplumber-0.5
  export WIREPLUMBER_DATA_DIR=/tmp/kwin/ux/usr/share/wireplumber
  PW_BIN=/tmp/kwin/ux/usr/bin/pipewire
  WP_BIN=/tmp/kwin/ux/usr/bin/wireplumber
  WP_ARGS="-c /tmp/kwin/ux/usr/share/wireplumber/wireplumber.conf"
  PWCLI_BIN=/tmp/kwin/ux/usr/bin/pw-cli
  KWIN_BIN=/tmp/kwin/ux/usr/bin/kwin_wayland
  CGO_INCS="-I/tmp/kwin/ux/usr/include/pipewire-0.3 -I/tmp/kwin/ux/usr/include/spa-0.2"
  CGO_LIBDIR="-L/tmp/kwin/ux/usr/lib/x86_64-linux-gnu"
  PKGDIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/pkgconfig
  PORTAL_CAND=/tmp/kwin/ux/usr/libexec/xdg-desktop-portal
  IMPORT_BIN=$(ls /tmp/kwin/ux/usr/bin/import-im7* 2>/dev/null | head -1 || echo import)
else
  PW_BIN=$(command -v pipewire); WP_BIN=$(command -v wireplumber); WP_ARGS=""
  PWCLI_BIN=$(command -v pw-cli); KWIN_BIN=$(command -v kwin_wayland)
  CGO_INCS=""; CGO_LIBDIR=""; PKGDIR=""
  # PORTAL_BIN from the environment (the pinned Debian portal on CI)
  # wins over whatever the system happens to have — the first run of
  # the CI job failed on "no xdg-desktop-portal binary" exactly because
  # the env var was ignored here and runners ship no portal
  PORTAL_CAND=${PORTAL_BIN:-$(command -v xdg-desktop-portal || echo /usr/libexec/xdg-desktop-portal)}
  IMPORT_BIN=import
fi
[ -x "$PW_BIN" ] && [ -x "$WP_BIN" ] && [ -x "$KWIN_BIN" ] || FAIL "pipewire/wireplumber/kwin not found"
[ -x "$PORTAL_CAND" ] || PORTAL_CAND=$(command -v xdg-desktop-portal || true)
[ -x "$PORTAL_CAND" ] || FAIL "no xdg-desktop-portal binary"
PORTAL_BIN=$PORTAL_CAND

export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/tmp/xdg-run}
mkdir -p "$XDG_RUNTIME_DIR" && chmod 700 "$XDG_RUNTIME_DIR"

echo "== building wingtip (gtk+desktop), stub backend, mock model, xdriver"
PKG_CONFIG_PATH="$PKGDIR" CGO_CFLAGS="$CGO_INCS" CGO_LDFLAGS="$CGO_LIBDIR" \
  CGO_CFLAGS_ALLOW=".*" CGO_LDFLAGS_ALLOW=".*" \
  "$GO" build -tags "gtk desktop" -o "$WORK/wingtip" ./cmd/wingtip || FAIL "wingtip build"
"$GO" build -o "$WORK/stub-backend" ./internal/portal/testdata/stub-backend/ || FAIL "stub build"
"$GO" build -o "$WORK/mock-model" ./internal/llm/llmtest/testdata/mock-model/ || FAIL "mock build"
"$GO" build -o "$WORK/xdriver" ./internal/x11/testdata/xdriver/ || FAIL "xdriver build"

# ---- 1. the display
"$WORK/Xvfb" --help >/dev/null 2>&1 || true
XVFB_BIN=$(command -v Xvfb || ls /tmp/kwin/ux/usr/bin/Xvfb 2>/dev/null | head -1)
XPROP_BIN=$(command -v xprop || ls /tmp/kwin/ux/usr/bin/xprop 2>/dev/null | head -1)
XWININFO_BIN=$(command -v xwininfo || ls /tmp/kwin/ux/usr/bin/xwininfo 2>/dev/null | head -1)
[ -x "$XVFB_BIN" ] || FAIL "Xvfb not found"
rm -f /tmp/.X99-lock /tmp/.X11-unix/X99
"$XVFB_BIN" :99 -screen 0 1024x768x24 >/dev/null 2>&1 &
export DISPLAY=:99
for i in $(seq 1 40); do if "$WORK/xdriver" click 1,1 >/dev/null 2>&1; then break; fi; sleep 0.25; done
"$WORK/xdriver" click 1,1 >/dev/null 2>&1 || FAIL "Xvfb never answered"
echo "== Xvfb up on :99"

# ---- 2. real pipewire + a MONITOR-FREE wireplumber + the video node
# The session manager's linking is what makes frames flow (proven: a
# bare daemon connects but never delivers a frame) — but wireplumber's
# DEVICE MONITORS are exactly the churn that kills the adapter node
# (the upstream SPA teardown assert — r9's "thinking forever" freeze:
# any stream teardown on the shared daemon races the video node's data
# loop dead, and pw_capture_grab then parks forever). This suite uses
# no audio at all, so the harness carries an e2e-video profile with
# the POLICY ENGINE ONLY: linking without a single device monitor.
mkdir -p "$WORK/pw/pipewire.conf.d" "$WORK/wp/wireplumber.conf.d"
PW_SHARE=$(dirname "$(dirname "$PW_BIN")")/share/pipewire
cp "$PW_SHARE"/*.conf "$WORK/pw/" 2>/dev/null || true
WP_SHARE=$(dirname "$(dirname "$WP_BIN")")/share/wireplumber
[ -f "$WP_SHARE/wireplumber.conf" ] || WP_SHARE=/tmp/kwin/ux/usr/share/wireplumber
cp "$WP_SHARE/wireplumber.conf" "$WORK/wp/wireplumber.conf"
cat > "$WORK/wp/wireplumber.conf.d/99-e2e-video.conf" <<'EOF'
# the e2e video profile: the POLICY ENGINE only. policy.standard is
# what links a portal capture stream to its source node; the hardware.*
# features are pure device-monitor churn on a daemon hosting a single
# videotestsrc node.
wireplumber.profiles = {
  e2e-video = {
    inherits = [ base ]
    metadata.sm-settings = required
    metadata.sm-objects = required
    policy.standard = required
  }
}
EOF
# THE video source. NOTE: pipewire reads pipewire.conf.d exactly ONCE at
# startup — this file must exist BEFORE the daemon starts (writing it
# afterwards produces a daemon that never creates the node, and the
# capture then waits forever).
cat > "$WORK/pw/pipewire.conf.d/10-e2e-src.conf" <<'EOF'
context.spa-libs = { "videotestsrc" = "videotestsrc/libspa-videotestsrc" }
context.objects = [ { factory = adapter
  args = { factory.name = videotestsrc node.name = "e2e-video-src"
           media.type = "Video" media.category = "Capture" media.role = "Screen" } } ]
EOF
export PIPEWIRE_CONFIG_DIR="$WORK/pw"
pkill -x pipewire 2>/dev/null || true
pkill -x wireplumber 2>/dev/null || true
sleep 0.5
rm -f "$XDG_RUNTIME_DIR"/pipewire-0*
"$PW_BIN" >"$WORK/pw.log" 2>&1 &
# never race the socket bind: a session manager that starts before the
# daemon's socket exists dies with "Failed to connect to PipeWire" and
# the daemon then runs with NO session manager — the capture connects
# but no frame ever flows
for i in $(seq 1 50); do if [ -S "$XDG_RUNTIME_DIR/pipewire-0" ]; then break; fi; sleep 0.1; done
[ -S "$XDG_RUNTIME_DIR/pipewire-0" ] || { cat "$WORK/pw.log"; FAIL "pipewire never bound its socket"; }
"$WP_BIN" -c "$WORK/wp/wireplumber.conf" -p e2e-video >"$WORK/wp.log" 2>&1 &
WP_PID=$!
sleep 2
kill -0 "$WP_PID" 2>/dev/null || { cat "$WORK/wp.log"; FAIL "wireplumber (e2e-video profile) died"; }
NODE=""
for i in $(seq 1 50); do
  NODE=$("$PWCLI_BIN" ls Node 2>/dev/null | awk '$1=="id"{id=$2} /e2e-video-src/{print id}' | head -1 | tr -d ',')
  if [ -n "$NODE" ]; then break; fi
  sleep 0.2
done
[ -n "$NODE" ] || FAIL "no video node"
echo "== pipewire up (monitor-free session manager, video node $NODE)"

# ---- 3. real kwin (the tooltip's layer-shell lives there)
rm -f "$XDG_RUNTIME_DIR/kwin-gui"*
"$KWIN_BIN" --virtual --no-lockscreen --socket=kwin-gui >"$WORK/kwin.log" 2>&1 &
for i in $(seq 1 60); do if [ -S "$XDG_RUNTIME_DIR/kwin-gui" ]; then break; fi; sleep 0.25; done
[ -S "$XDG_RUNTIME_DIR/kwin-gui" ] || { cat "$WORK/kwin.log"; FAIL "kwin never came up"; }

# ---- 4. real portal + stub backend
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
"$PORTAL_BIN" >"$WORK/xdp.log" 2>&1 &
for i in $(seq 1 50); do if gdbus wait --session --timeout 1 org.freedesktop.portal.Desktop 2>/dev/null; then break; fi; sleep 0.2; done
gdbus wait --session --timeout 2 org.freedesktop.portal.Desktop 2>/dev/null || { cat "$WORK/xdp.log"; FAIL "portal core never came up"; }
echo "== portal up (instant consent)"

# ---- 5. the mock model, question scenario
export WINGTIP_MOCK_PORT=18081
export WINGTIP_MOCK_SCENARIO=question
"$WORK/mock-model" >"$WORK/mock.out" 2>&1 &
for i in $(seq 1 30); do if grep -q MOCK_URL "$WORK/mock.out" 2>/dev/null; then break; fi; sleep 0.2; done
MOCK_URL=$(grep -oE 'http://[^ ]+' "$WORK/mock.out" | head -1)
[ -n "$MOCK_URL" ] || FAIL "mock model never came up"

# ---- 6. the REAL wingtip, GUI chat
cat > "$WORK/home/.config/wingtip/wingtip.toml" <<EOF
[inference]
mode = "local-server"
base_url = "$MOCK_URL"
model = "mock-vision"

[ui]
chat = "gtk"

[agent]
no_takeover = true
EOF
export HOME="$WORK/home"
export XDG_CONFIG_HOME="$WORK/home/.config"
export WAYLAND_DISPLAY=kwin-gui
export GDK_BACKEND=x11 # the GUI must live on the Xvfb server XTEST drives
export GSK_RENDERER=cairo # bare Xvfb has no GL: GTK4's GL renderer paints nothing
export GTK_A11Y=none
export WINGTIP_GTK_TRANSCRIPT_LOG="$WORK/transcript.log"
: > "$WORK/transcript.log"
"$WORK/wingtip" >"$WORK/stdout.log" 2>"$WORK/stderr.log" &
WINGTIP_PID=$!

# wait for the window to map on the X server (no WM: the client list
# property does not exist, so poll the window tree for the title).
# GTK first maps a 1x1 pre-map ghost; a tree grep that takes the FIRST
# "wingtip" match raced it (a CI run grabbed the ghost, computed the
# entry position from a 1x1 window, and every later click landed
# nowhere). Only a window bigger than a ghost counts.
XDRIVER="$WORK/xdriver"
find_win() { # prints "GEOM WID"
  "$XWININFO_BIN" -root -tree 2>/dev/null | awk '
    /"wingtip"/ {
      if (match($0, /0x[0-9a-f]+/)) { id = substr($0, RSTART, RLENGTH) }
      if (match($0, /[0-9]+x[0-9]+[-+][0-9]+[-+][0-9]+/)) {
        g = substr($0, RSTART, RLENGTH)
        split(g, a, "x"); w = a[1] + 0
        split(a[2], b, /[+-]/); h = b[1] + 0
        if (w > 2 && h > 2) { print g, id; exit }
      }
    }'
}
GEOM=""
for i in $(seq 1 80); do
  if ! kill -0 "$WINGTIP_PID" 2>/dev/null; then
    cat "$WORK/stderr.log"; FAIL "wingtip died at startup"
  fi
  FOUND=$(find_win || true)
  [ -n "$FOUND" ] && { GEOM=$(awk '{print $1}' <<<"$FOUND"); WID=$(awk '{print $2}' <<<"$FOUND"); break; }
  sleep 0.5
done
[ -n "$GEOM" ] || { "$XWININFO_BIN" -root -tree; FAIL "the wingtip window never mapped on :99"; }
WW=$(cut -dx -f1 <<<"$GEOM" | grep -oE '^[0-9]+')
WH=$(cut -dx -f2 <<<"$GEOM" | grep -oE '^[0-9]+')
OFF=$(grep -oE '[-+][0-9]+[-+][0-9]+$' <<<"$GEOM")
WX=$(cut -d+ -f2 <<<"${OFF/-/+}")
WY=$(cut -d+ -f3 <<<"${OFF/-/+}")
echo "== wingtip GUI up (pid $WINGTIP_PID) at ${WX},${WY} ${WW}x${WH}"
sleep 1
# every shot captures the WINDOW, not the root: the bare Xvfb root
# around an unmanaged window is not part of the app, and an earlier
# layout audit misread that black border as the app's own dead space
"$IMPORT_BIN" -window "$WID" "$WORK/shot-before.png" 2>/dev/null || true

# ---- 7. drive it like a user: click the entry, type, Return
# the entry row sits at the window bottom: center-x, bottom - 26
CX=$((WX + WW/2))
CY=$((WY + WH - 26))
"$XDRIVER" focus "$WID" || FAIL "cannot focus the chat window"
echo "== focus after set: $("$XDRIVER" getfocus)"
"$XDRIVER" click "$CX,$CY"
sleep 0.3
echo "== focus after click: $("$XDRIVER" getfocus)"
"$IMPORT_BIN" -window "$WID" "$WORK/shot-clicked.png" 2>/dev/null || true
"$XDRIVER" type "can you see my screen?"
sleep 0.5
echo "== focus after typing: $("$XDRIVER" getfocus)"
"$IMPORT_BIN" -window "$WID" "$WORK/shot-typed.png" 2>/dev/null || true
"$XDRIVER" key "Return"
echo "== question typed and sent"

# ---- 8. the reply must land IN the conversation
for i in $(seq 1 120); do
  if grep -q "✓ done" "$WORK/transcript.log" 2>/dev/null; then break; fi
  if ! kill -0 "$WINGTIP_PID" 2>/dev/null; then cat "$WORK/stderr.log"; FAIL "wingtip died mid-task"; fi
  sleep 0.5
done
for want in \
  "You: can you see my screen?" \
  "wingtip: yes — I can see your screen and the colored test pattern" \
  "✓ done" ; do
  grep -qF "$want" "$WORK/transcript.log" \
    || { cat "$WORK/transcript.log"; FAIL "conversation missing: $want"; }
done

# ---- 9. the screenshot for the layout audit
"$IMPORT_BIN" -window "$WID" "$WORK/gui.png" 2>/dev/null || "$IMPORT_BIN" "$WORK/gui.png" 2>/dev/null || true
if [ -s "$WORK/gui.png" ]; then
  cp "$WORK/gui.png" /tmp/wingtip-gui-audit.png
  echo "SCREENSHOT: /tmp/wingtip-gui-audit.png"
fi

echo "-------- GUI TRANSCRIPT --------"
cat "$WORK/transcript.log"
echo "-------- STARTUP LOG (stderr) --------"
cat "$WORK/stderr.log"
echo "---------------------------------"
kill "$WINGTIP_PID" 2>/dev/null || true
echo "GUI E2E: PASSED — the question was typed, understood, answered IN the chat, and the task completed"
