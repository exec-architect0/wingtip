#!/bin/bash
# DAILY-USE END-TO-END: drive the REAL wingtip GUI + microphone exactly
# the way a person at their laptop does, and assert everything answers.
#
# The premise of this suite: the bugs that reach the user do not live in
# any single component — they live in the INTERACTION between typed
# input, spoken input, the buttons, the window, and slow reality. So
# every phase here is a persona, not a unit test:
#
#   A  boot: window maps, the status dot says ready, the speech
#      engine is warm and NAMED in the log (the machine that silently
#      ran the slow CLI transcriber looked identical to a healthy one)
#   B  a person asks a question OUT LOUD and times how long the words
#      take to appear in the chat (the "insane latency" report, pinned
#      as a number)
#   C  a person gives a spoken TASK and watches it execute
#   D  a typed task whose command needs confirmation — the card, the
#      "y", the command actually running
#   E  a typed task where the model ASKS the user a question (/Q cards)
#   F  pause by BUTTON, SPEAK while paused (the words must appear in
#      the chat — the "cli shows mic> but the ui shows nothing"
#      report), resume, then STOP by button and get a verdict
#   G  a healthy-but-SLOW model (12 s prefill): the client must wait it
#      out, and the status must show the elapsed thinking time climbing
#      (the "thinking at the top infinitely" report becomes
#      self-diagnosing)
#   H  move the window and keep using it
#
# Real software everywhere: Xvfb display, kwin --virtual, pipewire +
# wireplumber, a loopback virtual microphone, piper voices the harness
# SPEAKS with, the real sherpa STT engine, the real portal, and the
# REAL wingtip GUI binary driven through wingtip's own XTEST input
# path — the same injection it uses on desktops.
#
# Usage: scripts/run-daily-use-e2e.sh
# Needs: the extracted Plasma stack under /tmp/kwin/ux (or system
# packages) + the voice models (scripts/fetch-voice-models.sh).
set -euo pipefail
cd "$(dirname "$0")/.."

GO=${GO:-go}
WORK=${WINGTIP_DAILY_WORK:-$(mktemp -d)}
echo "DAILY-USE WORK DIR: $WORK"
FAIL() { echo "DAILY-USE: FAILED — $1" >&2; exit 1; }
cleanup() {
  pkill -x wingtip 2>/dev/null || true
  pkill -x mock-model 2>/dev/null || true
  pkill -f '/xdg-desktop-portal$' 2>/dev/null || true
  pkill -x stub-backend 2>/dev/null || true
  pkill -x kwin_wayland 2>/dev/null || true
  pkill -x pipewire 2>/dev/null || true
  pkill -x wireplumber 2>/dev/null || true
  pkill -x Xvfb 2>/dev/null || true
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
  WPCTL_BIN=/tmp/kwin/ux/usr/bin/wpctl
  PWDUMP_BIN=/tmp/kwin/ux/usr/bin/pw-dump
  KWIN_BIN=/tmp/kwin/ux/usr/bin/kwin_wayland
  CGO_INCS="-I/tmp/kwin/ux/usr/include/pipewire-0.3 -I/tmp/kwin/ux/usr/include/spa-0.2"
  CGO_LIBDIR="-L/tmp/kwin/ux/usr/lib/x86_64-linux-gnu"
  PKGDIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/pkgconfig
  PORTAL_CAND=${PORTAL_BIN:-/tmp/kwin/ux/usr/libexec/xdg-desktop-portal}
  IMPORT_BIN=$(ls /tmp/kwin/ux/usr/bin/import-im7* 2>/dev/null | head -1 || echo import)
else
  PW_BIN=$(command -v pipewire); WP_BIN=$(command -v wireplumber); WP_ARGS=""
  PWCLI_BIN=$(command -v pw-cli); WPCTL_BIN=$(command -v wpctl)
  PWDUMP_BIN=$(command -v pw-dump); KWIN_BIN=$(command -v kwin_wayland)
  CGO_INCS=""; CGO_LIBDIR=""; PKGDIR=""
  PORTAL_CAND=${PORTAL_BIN:-$(command -v xdg-desktop-portal || echo /usr/libexec/xdg-desktop-portal)}
  IMPORT_BIN=import
fi
[ -x "$PW_BIN" ] && [ -x "$WP_BIN" ] && [ -x "$KWIN_BIN" ] || FAIL "pipewire/wireplumber/kwin not found"
[ -x "$PORTAL_CAND" ] || FAIL "no xdg-desktop-portal binary"
# the stack's own tools (pw-record, gdbus, ...) and the voice engines
# must be resolvable: wingtip's recorder spawns pw-record by name
if [ -d /tmp/kwin/ux ]; then
  export PATH="/tmp/kwin/ux/usr/bin:$PATH"
fi

# ---- the voice models (piper to SPEAK, sherpa to HEAR)
VOICE_MODELS=${VOICE_MODELS:-/tmp/voicemodels}
PIPER_DIR="$VOICE_MODELS/piper"
STT_DIR="$VOICE_MODELS/sherpa-parakeet"
SHERPA_LIB_DIR="$VOICE_MODELS/sherpa-lib"
for f in "$STT_DIR/encoder.int8.onnx" "$STT_DIR/tokens.txt" \
         "$PIPER_DIR/piper" "$PIPER_DIR/en_US-amy-medium.onnx" \
         "$SHERPA_LIB_DIR/libsherpa-onnx-c-api.so"; do
  [ -e "$f" ] || FAIL "voice model missing: $f (scripts/fetch-voice-models.sh)"
done
# the cache layout internal/voice expects, with the shared lib so the
# IN-PROCESS engine loads (the suite asserts it by name in the log)
VOICE_CACHE="$WORK/voice-cache"
mkdir -p "$VOICE_CACHE/wingtip/voice"
ln -sfn "$STT_DIR" "$VOICE_CACHE/wingtip/voice/sherpa-parakeet"
ln -sfn "$PIPER_DIR" "$VOICE_CACHE/wingtip/voice/piper"
ln -sfn "$SHERPA_LIB_DIR" "$VOICE_CACHE/wingtip/voice/sherpa-lib"
ln -sfn "$VOICE_MODELS/sherpa-cli-bin" "$VOICE_CACHE/wingtip/voice/sherpa-cli-bin"
export XDG_CACHE_HOME="$VOICE_CACHE"
export LD_LIBRARY_PATH="$PIPER_DIR${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"

export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/tmp/xdg-run}
mkdir -p "$XDG_RUNTIME_DIR" && chmod 700 "$XDG_RUNTIME_DIR"

echo "== building wingtip (gtk+desktop), stub backend, mock model, xdriver"
PKG_CONFIG_PATH="$PKGDIR" CGO_CFLAGS="$CGO_INCS" CGO_LDFLAGS="$CGO_LIBDIR" \
  CGO_CFLAGS_ALLOW=".*" CGO_LDFLAGS_ALLOW=".*" \
  "$GO" build -tags "gtk desktop" -o "$WORK/wingtip" ./cmd/wingtip || FAIL "wingtip build"
"$GO" build -o "$WORK/stub-backend" ./internal/portal/testdata/stub-backend/ || FAIL "stub build"
"$GO" build -o "$WORK/mock-model" ./internal/llm/llmtest/testdata/mock-model/ || FAIL "mock build"
"$GO" build -o "$WORK/xdriver" ./internal/x11/testdata/xdriver/ || FAIL "xdriver build"

# ---- 1. the display (big enough to move the window around later)
XVFB_BIN=$(command -v Xvfb || ls /tmp/kwin/ux/usr/bin/Xvfb 2>/dev/null | head -1)
XWININFO_BIN=$(command -v xwininfo || ls /tmp/kwin/ux/usr/bin/xwininfo 2>/dev/null | head -1)
[ -x "$XVFB_BIN" ] || FAIL "Xvfb not found"
rm -f /tmp/.X99-lock /tmp/.X11-unix/X99
# Xvfb's output goes to a LOG, never the void: a CI run once lost its
# sixth launch to "gtk cannot open the display" with the server's own
# death cry discarded — an invisible crash is undebuggable
# -ac -nolisten tcp: the flags every OTHER Xvfb in CI uses. The bare
# default left the door open to an intermittent class of "display
# refuses GDK but answers raw X" the runner showed at random launches
"$XVFB_BIN" :99 -screen 0 1280x1024x24 -ac -nolisten tcp >"$WORK/xvfb.log" 2>&1 &
XVFB_PID=$!
export DISPLAY=:99
for i in $(seq 1 40); do if "$WORK/xdriver" getfocus >/dev/null 2>&1; then break; fi; sleep 0.25; done
"$WORK/xdriver" getfocus >/dev/null 2>&1 || FAIL "Xvfb never answered"
echo "== Xvfb up on :99"

# xvfb_alive (and its report form): the suite's whole GUI surface hangs
# off one X server started once; every launch must be able to tell
# "wingtip broke" from "the display itself went away" — and a display
# that went away gets ONE restart, since the runner's Xvfb proved
# able to die mid-suite while nothing else did.
xvfb_alive() { kill -0 "$XVFB_PID" 2>/dev/null; }
restart_xvfb() {
  echo "== Xvfb DIED mid-suite — restarting it once:" >&2
  tail -5 "$WORK/xvfb.log" >&2 || true
  pkill -x Xvfb 2>/dev/null || true
  rm -f /tmp/.X99-lock /tmp/.X11-unix/X99
  "$XVFB_BIN" :99 -screen 0 1280x1024x24 -ac -nolisten tcp >>"$WORK/xvfb.log" 2>&1 &
  XVFB_PID=$!
  for i in $(seq 1 40); do if "$WORK/xdriver" getfocus >/dev/null 2>&1; then return 0; fi; sleep 0.25; done
  echo "Xvfb restart failed:" >&2; tail -5 "$WORK/xvfb.log" >&2
  return 1
}

# reset_stack brings up a FRESH audio/video/portal stack, and it keeps
# the VIDEO and VOICE graphs on SEPARATE DAEMONS. The videotestsrc
# ADAPTER node that serves frames dies on an upstream SPA assertion
# (loop.c remove_from_poll) whenever a consumer on the SAME daemon is
# torn down mid-stream — piper finishing a TTS utterance, wireplumber's
# device-monitor churn at boot, the previous wingtip's capture — and
# pw_capture_grab's own timeout lives on the data loop that just died,
# so the next grab parks FOREVER (the r9 phase-D freeze: "thinking"
# with a climbing clock and zero trace). The video daemon hosts ONLY
# the adapter node — no session manager, no audio, nothing that ever
# tears down mid-run — while the mic loopback, wireplumber, piper and
# pw-record all live on the pipewire-e2e-voice daemon where teardowns
# cannot touch the video source. Every persona launch gets hermetic
# hardware on top: fresh daemons, stub backend and portal core.
reset_stack() {
  pkill -x wingtip 2>/dev/null || true
  pkill -x mock-model 2>/dev/null || true
  pkill -f '/xdg-desktop-portal$' 2>/dev/null || true
  pkill -x stub-backend 2>/dev/null || true
  pkill -x wireplumber 2>/dev/null || true
  pkill -x pipewire 2>/dev/null || true
  sleep 0.7
  rm -f "$XDG_RUNTIME_DIR"/pipewire-0* "$XDG_RUNTIME_DIR"/pipewire-e2e-voice* 2>/dev/null || true
  mkdir -p "$WORK/pw-video/pipewire.conf.d" "$WORK/pw-voice/pipewire.conf.d" "$WORK/wp-video/wireplumber.conf.d"
  PW_SHARE=$(dirname "$(dirname "$PW_BIN")")/share/pipewire
  cp "$PW_SHARE"/*.conf "$WORK/pw-video/" 2>/dev/null || true
  cp "$PW_SHARE"/*.conf "$WORK/pw-voice/" 2>/dev/null || true
  # THE video source, on the DEFAULT socket, alone. pipewire reads
  # pipewire.conf.d exactly ONCE at startup — the conf must exist
  # BEFORE the daemon starts (writing it afterwards yields a daemon
  # that never creates the node, and the capture then waits forever).
  cat > "$WORK/pw-video/pipewire.conf.d/10-e2e-src.conf" <<'CONFEOF'
context.spa-libs = { "videotestsrc" = "videotestsrc/libspa-videotestsrc" }
context.objects = [ { factory = adapter
  args = { factory.name = videotestsrc node.name = "e2e-video-src"
           media.type = "Video" media.category = "Capture" media.role = "Screen" } } ]
CONFEOF
  # the voice daemon: its own core.name/socket so nothing audio ever
  # shares a data loop with the video node
  sed -i 's/core.name   = pipewire-0/core.name   = pipewire-e2e-voice/' "$WORK/pw-voice/pipewire.conf"
  cat > "$WORK/pw-voice/pipewire.conf.d/20-e2e-mic.conf" <<'MICEOF'
# the virtual microphone: the loopback module turns a virtual SINK into
# a virtual SOURCE. The harness plays speech into the sink; wingtip's
# own pw-record captures the source.
context.modules = [
  { name = libpipewire-module-loopback
    args = {
      node.description = "e2e voice"
      capture.props = {
        node.name = "e2e-mic"
        node.description = "e2e virtual speaker"
        media.class = "Audio/Sink"
        audio.position = [ MONO ]
      }
      playback.props = {
        node.name = "e2e-mic-source"
        node.description = "e2e virtual microphone"
        media.class = "Audio/Source"
        audio.position = [ MONO ]
      }
    }
  }
]
MICEOF
  PIPEWIRE_CONFIG_DIR="$WORK/pw-video" "$PW_BIN" >"$WORK/pw.log" 2>&1 &
  # the session managers must not race the socket binds: a wireplumber
  # that starts before its daemon's socket exists just dies with
  # "Failed to connect to PipeWire" and the daemon then runs with NO
  # session manager — the capture connects but no frame ever flows (the
  # bare-daemon signature: "stream produced no frame" forever)
  for i in $(seq 1 50); do if [ -S "$XDG_RUNTIME_DIR/pipewire-0" ]; then break; fi; sleep 0.1; done
  [ -S "$XDG_RUNTIME_DIR/pipewire-0" ] || { cat "$WORK/pw.log"; FAIL "video daemon never bound its socket"; }
  # the voice daemon needs PIPEWIRE_REMOTE pointing at its OWN socket:
  # module-loopback connects as a CLIENT to the default remote, and with
  # a renamed core that put the mic loopback on the VIDEO daemon (the
  # exact churn the split exists to prevent) — or killed the daemon at
  # boot when no pipewire-0 existed at all ("Host is down").
  PIPEWIRE_REMOTE=pipewire-e2e-voice PIPEWIRE_CONFIG_DIR="$WORK/pw-voice" "$PW_BIN" >"$WORK/pw-voice.log" 2>&1 &
  VP_PID=$!
  # TWO session managers. The VIDEO daemon gets the harness-carried
  # e2e-video profile — the POLICY ENGINE ONLY (linking works, proven;
  # a bare daemon connects but never delivers a frame) with zero device
  # monitors, so nothing ever churns the video graph. The VOICE daemon
  # gets the full session manager for the audio graph — its churn can
  # no longer reach the video node.
  WP_SHARE=$(dirname "$(dirname "$WP_BIN")")/share/wireplumber
  [ -f "$WP_SHARE/wireplumber.conf" ] || WP_SHARE=/tmp/kwin/ux/usr/share/wireplumber
  cp "$WP_SHARE/wireplumber.conf" "$WORK/wp-video/wireplumber.conf"
  cat > "$WORK/wp-video/wireplumber.conf.d/99-e2e-video.conf" <<'WPEOF'
wireplumber.profiles = {
  e2e-video = {
    inherits = [ base ]
    metadata.sm-settings = required
    metadata.sm-objects = required
    policy.standard = required
  }
}
WPEOF
  [ -S "$XDG_RUNTIME_DIR/pipewire-e2e-voice" ] || { cat "$WORK/pw-voice.log"; FAIL "voice daemon never bound its socket"; }
  PIPEWIRE_REMOTE=pipewire-0 "$WP_BIN" -c "$WORK/wp-video/wireplumber.conf" -p e2e-video >"$WORK/wp-video.log" 2>&1 &
  WPV_PID=$!
  PIPEWIRE_REMOTE=pipewire-e2e-voice "$WP_BIN" $WP_ARGS >"$WORK/wp.log" 2>&1 &
  WP_PID=$!
  sleep 1
  kill -0 "$VP_PID" 2>/dev/null || { cat "$WORK/pw-voice.log"; FAIL "voice pipewire died"; }
  kill -0 "$WPV_PID" 2>/dev/null || { cat "$WORK/wp-video.log"; FAIL "wireplumber (e2e-video profile) died"; }
  kill -0 "$WP_PID" 2>/dev/null || { cat "$WORK/wp.log"; FAIL "wireplumber died"; }
  # the video node is discovered on the DEFAULT remote (the video
  # daemon); wingtip's capture reaches it through the portal fd
  NODE=""
  for i in $(seq 1 50); do
    NODE=$(PIPEWIRE_REMOTE=pipewire-0 PIPEWIRE_CONFIG_DIR="$WORK/pw-video" "$PWCLI_BIN" ls Node 2>/dev/null | awk '$1=="id"{id=$2} /e2e-video-src/{print id}' | head -1 | tr -d ',')
    if [ -n "$NODE" ]; then break; fi
    sleep 0.2
  done
  [ -n "$NODE" ] || { cat "$WORK/pw.log"; FAIL "no video node"; }
  # the loopback source must be the DEFAULT source on the VOICE daemon:
  # wingtip's pw-record captures the default, and its TTS plays to the
  # default sink (feeding the same loopback, so the AEC has real work)
  SINK_ID=""; SRC_ID=""
  for i in $(seq 1 60); do
    IDS=$(PIPEWIRE_REMOTE=pipewire-e2e-voice PIPEWIRE_CONFIG_DIR="$WORK/pw-voice" python3 - "$PWDUMP_BIN" <<'DUMPEOF' 2>/dev/null
import json, subprocess, sys
dump = subprocess.run([sys.argv[1]], capture_output=True, text=True).stdout
for o in json.loads(dump or "[]"):
    if o.get("type") != "PipeWire:Interface:Node":
        continue
    name = ((o.get("info") or {}).get("props") or {}).get("node.name", "")
    if name == "e2e-mic":
        print("SINK", o["id"])
    if name == "e2e-mic-source":
        print("SOURCE", o["id"])
DUMPEOF
)
    SINK_ID=$(awk '$1=="SINK"{print $2}' <<<"$IDS")
    SRC_ID=$(awk '$1=="SOURCE"{print $2}' <<<"$IDS")
    if [ -n "$SINK_ID" ] && [ -n "$SRC_ID" ]; then break; fi
    sleep 0.25
  done
  if [ -z "$SINK_ID" ] || [ -z "$SRC_ID" ]; then FAIL "virtual mic nodes never appeared"; fi
  PIPEWIRE_REMOTE=pipewire-e2e-voice PIPEWIRE_CONFIG_DIR="$WORK/pw-voice" "$WPCTL_BIN" set-default "$SINK_ID" || FAIL "wpctl set-default sink"
  PIPEWIRE_REMOTE=pipewire-e2e-voice PIPEWIRE_CONFIG_DIR="$WORK/pw-voice" "$WPCTL_BIN" set-default "$SRC_ID" || FAIL "wpctl set-default source"
  echo "== pipewire up (video daemon: node $NODE alone; voice daemon: virtual mic)"


  # ---- 4. real portal + stub backend (instant consent)
  mkdir -p "$WORK/portals" "$WORK/home/.config/wingtip"
  cat > "$WORK/portals/e2e.portal" <<'PORTEOF'
[portal]
Name=e2e
DBusName=org.freedesktop.impl.portal.desktop.wingtiptest
Interfaces=org.freedesktop.impl.portal.RemoteDesktop;org.freedesktop.impl.portal.ScreenCast;
UseIn=wingtiptest
PORTEOF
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
  # The portal core is PINNED to the VIDEO daemon's config and remote:
  # OpenPipeWireRemote makes the PORTAL create a PipeWire context, and
  # a context needs a reachable client.conf (this extracted stack has
  # no /usr/share/pipewire) plus the DEFAULT socket (the capture stream
  # node lives on the video daemon). Inline env, never an export — a
  # leaked PIPEWIRE_REMOTE=pipewire-e2e-voice from a previous launch
  # would hand wingtip an fd to the wrong daemon.
  PIPEWIRE_CONFIG_DIR="$WORK/pw-video" PIPEWIRE_REMOTE=pipewire-0 \
    "$PORTAL_CAND" >"$WORK/xdp.log" 2>&1 &
  for i in $(seq 1 50); do if gdbus wait --session --timeout 1 org.freedesktop.portal.Desktop 2>/dev/null; then break; fi; sleep 0.2; done
  gdbus wait --session --timeout 2 org.freedesktop.portal.Desktop 2>/dev/null || { cat "$WORK/xdp.log"; FAIL "portal core never came up"; }
  echo "== portal up"

}

# ---- 3. real kwin (the layer-shell tooltip lives there)
rm -f "$XDG_RUNTIME_DIR/kwin-daily"*
"$KWIN_BIN" --virtual --no-lockscreen --socket=kwin-daily >"$WORK/kwin.log" 2>&1 &
for i in $(seq 1 60); do if [ -S "$XDG_RUNTIME_DIR/kwin-daily" ]; then break; fi; sleep 0.25; done
[ -S "$XDG_RUNTIME_DIR/kwin-daily" ] || { cat "$WORK/kwin.log"; FAIL "kwin never came up"; }

# ---- shared helpers ------------------------------------------------------
XDRIVER="$WORK/xdriver"
WINGTIP_PID=""

# find_win prints "GEOM WID" of the first REAL wingtip window. GTK maps
# a 1x1 pre-map ghost first; grabbing the first tree match raced it on
# CI (the entry position was computed from a 1x1 window and every
# click landed nowhere). Only a window bigger than a ghost counts.
find_win() {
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

# wait_grep FILE NEEDLE SECS — poll a file until the needle appears
wait_grep() {
  local file=$1 needle=$2 secs=$3 i
  for i in $(seq 1 $((secs * 2))); do
    grep -qF "$needle" "$file" 2>/dev/null && return 0
    sleep 0.5
  done
  echo "--- $file (waiting for: $needle) ---" >&2
  tail -25 "$file" 2>/dev/null >&2
  return 1
}

# launch_wingtip SCENARIO N — fresh mock + fresh wingtip GUI+voice
launch_wingtip() {
  local scenario=$1 n=$2
  reset_stack
  export WINGTIP_MOCK_PORT=18091
  export WINGTIP_MOCK_SCENARIO=$scenario
  export WINGTIP_MOCK_LOG="$WORK/mock-$n.log"
  : > "$WORK/mock-$n.log"
  "$WORK/mock-model" >"$WORK/mock-$n.out" 2>&1 &
  for i in $(seq 1 30); do grep -q MOCK_URL "$WORK/mock-$n.out" 2>/dev/null && break; sleep 0.2; done
  MOCK_URL=$(grep -oE 'http://[^ ]+' "$WORK/mock-$n.out" | head -1)
  [ -n "$MOCK_URL" ] || FAIL "mock never came up (scenario $scenario)"

  cat > "$WORK/home/.config/wingtip/wingtip.toml" <<EOF
[inference]
mode = "local-server"
base_url = "$MOCK_URL"
model = "mock-vision"

[ui]
chat = "gtk"

[voice]
enabled = true
EOF
  export HOME="$WORK/home"
  export XDG_CONFIG_HOME="$WORK/home/.config"
  export WAYLAND_DISPLAY=kwin-daily
  export GDK_BACKEND=x11
  export GSK_RENDERER=cairo
  export GTK_A11Y=none
  # wingtip's AUDIO (pw-record mic, piper TTS) lives on the voice
  # daemon; its VIDEO capture travels the portal fd to the video daemon.
  # Both env vars: the remote picks the daemon, the config dir supplies
  # client.conf (the extracted stack has no /usr/share/pipewire).
  export PIPEWIRE_REMOTE=pipewire-e2e-voice
  export PIPEWIRE_CONFIG_DIR="$WORK/pw-voice"
  export WINGTIP_GTK_TRANSCRIPT_LOG="$WORK/phase-$n.log"
  : > "$WORK/phase-$n.log"
  export WINGTIP_LOG="$WORK/wingtip-$n.log"
  : > "$WORK/wingtip-$n.log"
  "$WORK/wingtip" >>"$WORK/stdout-all.log" 2>"$WORK/wingtip-$n.log" &
  WINGTIP_PID=$!
  # a FIFO read-open blocks until a writer exists: hold one open so the
  # takeover guard's device open completes the instant it runs
  exec 9>"$WORK/takeover.fifo"

  GEOM=""
  RETRIED=0
  for i in $(seq 1 80); do
    if ! kill -0 "$WINGTIP_PID" 2>/dev/null; then
      # A startup death is a runner-side transient more often than a
      # real bug — the CI runner showed "gtk cannot open the display"
      # at a random launch (once phase 6, once phase 1) with Xvfb alive
      # and answering raw X. Handle both classes ONCE: a dead display
      # is restarted; a live one just relaunches. The second death of
      # the same phase prints everything and fails for real.
      if [ "$RETRIED" -ge 1 ]; then
        echo "--- wingtip-$n.log (second death) ---" >&2
        cat "$WORK/wingtip-$n.log" >&2
        echo "--- the display right now: ---" >&2
        if xvfb_alive; then
          echo "Xvfb pid $XVFB_PID alive; DISPLAY=$DISPLAY" >&2
          "$XWININFO_BIN" -root -tree 2>&1 | head -5 >&2
        else
          echo "XVFB PID $XVFB_PID DEAD" >&2
        fi
        echo "--- xvfb.log ($(wc -c < "$WORK/xvfb.log" 2>/dev/null || echo 0) bytes) ---" >&2
        tail -5 "$WORK/xvfb.log" >&2 || true
        FAIL "wingtip died at startup twice (phase $n)"
      fi
      RETRIED=1
      if ! xvfb_alive; then
        restart_xvfb || FAIL "the X display died and its restart failed (phase $n)"
        echo "== Xvfb died mid-suite; restarted it and retrying launch $n" >&2
      else
        echo "== launch $n died at startup with Xvfb alive — retrying it once" >&2
        tail -3 "$WORK/wingtip-$n.log" >&2 || true
      fi
      "$WORK/wingtip" >>"$WORK/stdout-all.log" 2>"$WORK/wingtip-$n.log" &
      WINGTIP_PID=$!
      exec 9>"$WORK/takeover.fifo"
      sleep 0.5
      continue
    fi
    FOUND=$(find_win || true)
    [ -n "$FOUND" ] && { GEOM=$(awk '{print $1}' <<<"$FOUND"); WID=$(awk '{print $2}' <<<"$FOUND"); break; }
    sleep 0.5
  done
  [ -n "$GEOM" ] || { "$XWININFO_BIN" -root -tree; FAIL "no wingtip window (phase $n)"; }
  WW=$(cut -dx -f1 <<<"$GEOM" | grep -oE '^[0-9]+')
  WH=$(cut -dx -f2 <<<"$GEOM" | grep -oE '^[0-9]+')
  OFF=$(grep -oE '[-+][0-9]+[-+][0-9]+$' <<<"$GEOM")
  WX=$(cut -d+ -f2 <<<"${OFF/-/+}")
  WY=$(cut -d+ -f3 <<<"${OFF/-/+}")
  WID_HEX=$WID
  "$XDRIVER" focus "$WID_HEX" || FAIL "cannot focus the chat window"
  sleep 1
  # the startup phase of EVERY launch is pinned: the engine line names
  # what is actually live (a silently slow machine looks identical to a
  # healthy one without it). The warmup loads the model in the
  # BACKGROUND next to the GUI — under load that takes a good while,
  # so poll for the VERDICT (ready or fallback), never the interim
  # "warming" line.
  STT_OK=""
  for i in $(seq 1 180); do
    if grep -q "stt: in-process (sherpa-onnx 1.13" "$WORK/wingtip-$n.log" 2>/dev/null; then STT_OK=1; break; fi
    if grep -q "stt: CLI fallback" "$WORK/wingtip-$n.log" 2>/dev/null; then break; fi
    sleep 0.5
  done
  if [ -z "$STT_OK" ]; then
    cat "$WORK/wingtip-$n.log"; FAIL "phase $n: the in-process STT engine did not come up"
  fi
  wait_grep "$WORK/phase-$n.log" "[status] ready" 40 \
    || { cat "$WORK/wingtip-$n.log"; FAIL "phase $n: window never reached ready state"; }
  # the startup warm-up MUST have fired: the server got the system
  # prompt + first screenshot BEFORE any user task — the report's
  # "waits for the user to say something" root cause, pinned
  wait_grep "$WORK/wingtip-$n.log" "model: warming the server" 30 \
    || { cat "$WORK/wingtip-$n.log"; FAIL "phase $n: the warm-up never started"; }
  echo "== phase $n ($scenario): wingtip up at ${WX},${WY} ${WW}x${WH}, window $WID_HEX"
}

# type_line TEXT — click the entry, type, Return (the entry row sits at
# the window bottom, vertically centered in the input bar)
type_line() {
  local text=$1
  "$XDRIVER" focus "$WID_HEX"
  "$XDRIVER" click "$((WX + WW/2)),$((WY + WH - 26))"
  sleep 0.3
  "$XDRIVER" type "$text"
  sleep 0.2
  "$XDRIVER" key "Return"
}

# say TEXT — SPEAK the line into the virtual mic with piper, wait for
# the audio to finish playing, and print the time the audio ended
say() {
  local text=$1 wav="$WORK/spoken-$RANDOM.wav"
  echo "$text" | "$PIPER_DIR/piper" --model "$PIPER_DIR/en_US-amy-medium.onnx" \
    --output_file "$wav" >>"$WORK/piper-synth.log" 2>&1
  PW_PLAY=$(command -v pw-play || echo /tmp/kwin/ux/usr/bin/pw-play)
  PIPEWIRE_REMOTE=pipewire-e2e-voice "$PW_PLAY" --target e2e-mic "$wav" >>"$WORK/piper-synth.log" 2>&1
  rm -f "$wav"
}

# click the header buttons: fixed 100x36 widgets flush right (box
# margin 10, spacing 8) — Stop occupies [WW-110, WW-10], Pause
# [WW-218, WW-118], both vertically centered in the top strip
click_stop()   { "$XDRIVER" click "$((WX + WW - 60)),$((WY + 30))"; }
click_pause()  { "$XDRIVER" click "$((WX + WW - 168)),$((WY + 30))"; }

rm -f "$WORK/stdout-all.log"

# the takeover guard's evdev input, played from a FIFO: the suite
# writes 24-byte kernel input_event records so the guard's real path
# (evdev read -> correlation -> pause) runs without hardware
export WINGTIP_TAKEOVER_DEVICES="$WORK/takeover.fifo"
rm -f "$WORK/takeover.fifo"
mkfifo "$WORK/takeover.fifo"
evdev_click() { # one BTN_LEFT press, the exact record layout the guard parses
  python3 -c "import struct,sys; sys.stdout.buffer.write(struct.pack('<qqHHi', 0, 0, 1, 0x110, 1))" >&9
}

# ---- PHASE A: boot — the window, the status, the named engine ---------
launch_wingtip question 1
"$IMPORT_BIN" -window "$WID_HEX" "$WORK/shot-boot.png" 2>/dev/null || true

# ---- PHASE B: a spoken question, timed --------------------------------
say "hello there, can you see my screen"
AUDIO_END=$(date +%s.%N)
for i in $(seq 1 60); do
  grep -q "^You: " "$WORK/phase-1.log" 2>/dev/null && break
  sleep 0.5
done
SEEN_AT=$(date +%s.%N)
LATENCY=$(python3 -c "print(round($SEEN_AT - $AUDIO_END, 1))")
echo "== spoken-question latency: ${LATENCY}s (audio end → words in the chat)"
grep -q "^You: " "$WORK/phase-1.log" || { cat "$WORK/phase-1.log"; FAIL "phase B: the spoken question never appeared in the chat"; }
grep -q "screen" "$WORK/phase-1.log" || { cat "$WORK/phase-1.log"; FAIL "phase B: the transcript doesn't contain the question"; }
python3 -c "import sys; sys.exit(0 if $LATENCY < 8.0 else 1)" \
  || FAIL "phase B: ${LATENCY}s from audio end to the words appearing is insane latency (bound: 8s)"
wait_grep "$WORK/phase-1.log" "wingtip: yes — I can see your screen" 30 \
  || { cat "$WORK/phase-1.log"; cat "$WORK/wingtip-1.log"; FAIL "phase B: the model's spoken reply never reached the chat"; }
grep -q "stt: [0-9]* ms (in-process)" "$WORK/wingtip-1.log" \
  || { grep "stt:" "$WORK/wingtip-1.log"; FAIL "phase B: per-utterance STT timing is missing from the log"; }
echo "PHASE B: PASSED — spoken question answered in the chat, latency ${LATENCY}s"
grep -m1 "stt: .* ms" "$WORK/wingtip-1.log" | sed 's/^/         /'

# ---- PHASE C: a spoken TASK that does something ------------------------
launch_wingtip voice 2
say "click the square"
wait_grep "$WORK/phase-2.log" "· /C 250 250" 40 \
  || { cat "$WORK/phase-2.log"; FAIL "phase C: the spoken task never executed"; }
wait_grep "$WORK/phase-2.log" "✓ done" 60 || { cat "$WORK/phase-2.log"; FAIL "phase C: task did not finish"; }
echo "PHASE C: PASSED — spoken task executed on the desktop"

# ---- PHASE D: a command that needs the confirmation card ---------------
rm -f /tmp/wingtip-e2e-marker
launch_wingtip confirm 3
type_line "create a marker file"
wait_grep "$WORK/phase-3.log" "You: create a marker file" 20 || FAIL "phase D: the task never appeared"
sleep 2   # the card builds on the next poll tick; the answer goes through the entry
type_line "y"
wait_grep "$WORK/phase-3.log" "✓ done" 60 \
  || { cat "$WORK/phase-3.log"; cat "$WORK/wingtip-3.log"; FAIL "phase D: the confirmed command never completed"; }
[ -e /tmp/wingtip-e2e-marker ] || { cat "$WORK/phase-3.log"; FAIL "phase D: the marker file was never created — the card answered nothing"; }
echo "PHASE D: PASSED — command card answered, command really ran"

# ---- PHASE E: the model ASKS the user (choice cards) -------------------
launch_wingtip ask 4
type_line "click one of the squares for me"
wait_grep "$WORK/phase-4.log" "You: click one of the squares" 20 || FAIL "phase E: the task never appeared"
sleep 2
type_line "red"   # the entry answers a waiting prompt
wait_grep "$WORK/phase-4.log" "✓ done" 60 \
  || { cat "$WORK/phase-4.log"; cat "$WORK/wingtip-4.log"; FAIL "phase E: answering the cards did not continue the task"; }
echo "PHASE E: PASSED — /Q cards answered through the entry"

# ---- PHASE F: pause by button, SPEAK while paused, resume, stop --------
launch_wingtip long 5
type_line "keep refreshing the screen"
wait_grep "$WORK/phase-5.log" "long run: sleeping, step one" 40 || { cat "$WORK/phase-5.log"; FAIL "phase F: the long task never started"; }
# the /P timer runs 5 s: the state machine must show WAITING, and the
# job clock (working…) must be visible beside it — the exact spec
wait_grep "$WORK/phase-5.log" "waiting" 30 \
  || { cat "$WORK/phase-5.log"; FAIL "phase F: the waiting state never appeared during the timer"; }
grep -q "working…" "$WORK/phase-5.log" \
  || { cat "$WORK/phase-5.log"; FAIL "phase F: the working… job clock never appeared while a job ran"; }
click_pause
wait_grep "$WORK/phase-5.log" "[status] paused" 20 \
  || { cat "$WORK/phase-5.log"; FAIL "phase F: the Pause BUTTON never paused the task"; }
# THE pin: words spoken while paused must APPEAR in the chat — this is
# the exact report ("cli keeps showing mic> but nothing shows up in
# the ui"), and a paused message resumes the task with the words in it
N_BEFORE=$(grep -c "^You: " "$WORK/phase-5.log" || true)
say "hello there, keep going please"
STEER_OK=""
for i in $(seq 1 60); do
  N_DURING=$(grep -c "^You: " "$WORK/phase-5.log" 2>/dev/null || echo 0)
  if [ "$N_DURING" -gt "$N_BEFORE" ]; then STEER_OK=1; break; fi
  sleep 0.5
done
[ -n "$STEER_OK" ] || { cat "$WORK/phase-5.log"; FAIL "phase F: words spoken while PAUSED never appeared in the chat"; }
tail -n +$((N_BEFORE+1)) "$WORK/phase-5.log" | grep -m1 "^You: " | sed 's/^/         (steered) /' || true
wait_grep "$WORK/phase-5.log" "[status] ready" 30 \
  || { cat "$WORK/phase-5.log"; FAIL "phase F: the spoken message never resumed the task"; }
click_stop
wait_grep "$WORK/phase-5.log" "✓ stopped" 20 \
  || { cat "$WORK/phase-5.log"; FAIL "phase F: the Stop BUTTON left no verdict in the chat"; }
# the stopped state must NOT carry the working… clock — no job runs
STOP_LINE=$(grep -n "✓ stopped" "$WORK/phase-5.log" | head -1 | cut -d: -f1)
tail -n +"$STOP_LINE" "$WORK/phase-5.log" | grep -m1 "\[status\] stopped" | grep -v "working…" >/dev/null \
  || { tail -n +"$STOP_LINE" "$WORK/phase-5.log" | head -5; FAIL "phase F: the stopped state still shows working… — the job clock must end with the job"; }
wait_grep "$WORK/phase-5.log" "[status] ready" 10 || FAIL "phase F: stop never returned to ready"
echo "PHASE F: PASSED — pause/speak-while-paused/resume/stop all visible and working"

# ---- PHASE G: a healthy-but-slow model — wait it out, visibly ---------
launch_wingtip slow 6
SLOW_T0=$(date +%s)
type_line "are you there"
# the 12 s delay is ALL server-side prefill (no byte flows): the state
# machine must show PROCESSING with its elapsed clock ticking — the
# exact state the report confused with thinking
wait_grep "$WORK/phase-6.log" "processing 1s" 30 \
  || { cat "$WORK/phase-6.log"; FAIL "phase G: the processing state never appeared — a prefill still reads as a dead window"; }
wait_grep "$WORK/phase-6.log" "processing 10s" 30 \
  || { cat "$WORK/phase-6.log"; FAIL "phase G: the processing elapsed clock never reached 10s — a slow prefill still reads as a hang"; }
# and once the reply streams, the state flips to THINKING (first byte)
wait_grep "$WORK/phase-6.log" "thinking" 15 \
  || { cat "$WORK/phase-6.log"; FAIL "phase G: the thinking state never appeared after the prefill ended"; }
wait_grep "$WORK/phase-6.log" "slow server: finally answering" 40 \
  || { cat "$WORK/phase-6.log"; cat "$WORK/wingtip-6.log"; FAIL "phase G: the client killed or lost a HEALTHY 12-second reply"; }
wait_grep "$WORK/phase-6.log" "✓ done" 20 || { cat "$WORK/phase-6.log"; FAIL "phase G: the slow turn never completed"; }
echo "PHASE G: PASSED — 12s prefill shown as processing with a ticking clock, then thinking"

# ---- PHASE H: move the window, keep using it ---------------------------
launch_wingtip question 7
"$XDRIVER" move "$WID_HEX" 300 200
sleep 1
# re-read the geometry: every later interaction uses the NEW position
GEOM=$("$XWININFO_BIN" -root -tree 2>/dev/null | grep -m1 '"wingtip"' | grep -oE '[0-9]+x[0-9]+[-+][0-9]+[-+][0-9]+' | head -1)
WW=$(cut -dx -f1 <<<"$GEOM" | grep -oE '^[0-9]+')
WH=$(cut -dx -f2 <<<"$GEOM" | grep -oE '^[0-9]+')
OFF=$(grep -oE '[-+][0-9]+[-+][0-9]+$' <<<"$GEOM")
WX=$(cut -d+ -f2 <<<"${OFF/-/+}")
WY=$(cut -d+ -f3 <<<"${OFF/-/+}")
[ "$WX" = "300" ] && [ "$WY" = "200" ] || { echo "geometry after move: $GEOM"; FAIL "phase H: the window did not move"; }
"$IMPORT_BIN" -window "$WID_HEX" "$WORK/shot-moved.png" 2>/dev/null || true
type_line "can you see my screen now"
wait_grep "$WORK/phase-7.log" "You: can you see my screen now" 20 || FAIL "phase H: typing at the new position failed"
wait_grep "$WORK/phase-7.log" "wingtip: yes — I can see your screen" 30 \
  || { cat "$WORK/phase-7.log"; FAIL "phase H: the reply never came after the move"; }
echo "PHASE H: PASSED — the window moved and everything kept working"

# ---- PHASE I: a click on wingtip's own window is interaction, not a grab
launch_wingtip long 8
type_line "keep waiting around"
wait_grep "$WORK/phase-8.log" "long run: sleeping, step one" 40 \
  || { cat "$WORK/phase-8.log"; FAIL "phase I: the long task never started"; }
# a raw click event lands in evdev AND the same physical click lands on
# wingtip's own window: correlated -> interaction, NO pause
evdev_click &
"$XDRIVER" click "$((WX + WW/2)),$((WY + WH/2))"   # the conversation area
sleep 3
if grep -q "\[status\] paused" "$WORK/phase-8.log"; then
  cat "$WORK/phase-8.log"
  FAIL "phase I: a click on wingtip's OWN window paused the agent (the correlation filter is broken)"
fi
echo "PHASE I-a: PASSED — a click on our own window does not pause the agent"
# the same raw click with NO window click under the cursor: a real
# desktop grab -> the guard MUST pause
evdev_click
# NOTE: wait_grep greps with -F (fixed string) — the needle must be the
# literal "[status] paused", never the regex form "\[status\] paused"
# (whose backslashes never match literally — the pause happened and
# the assertion still failed on exactly that once)
wait_grep "$WORK/phase-8.log" "[status] paused" 15 \
  || { cat "$WORK/phase-8.log"; FAIL "phase I: a real desktop grab did not pause the agent"; }
echo "PHASE I-b: PASSED — a real desktop grab still pauses the agent"
kill "$WINGTIP_PID" 2>/dev/null || true
echo
echo "-------- STARTUP LOG (final phase) --------"
cat "$WORK/wingtip-7.log"
echo "-------------------------------------------"
echo "DAILY-USE E2E: PASSED — spoken, typed, paused, steered, stopped, moved: everything a person does answered"
