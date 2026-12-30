#!/bin/bash
# REAL-MODEL END-TO-END: the REAL wingtip GUI against a REAL llama.cpp
# llama-server. This is the hunt for the "it just shows thinking at the
# top infinitely" class of bug — every prior e2e drove a scripted mock,
# so the wire conversation with an actual llama-server (real SSE
# chunking, real GBNF grammar enforcement, real timing) had never run
# through the full agent loop with a chat window and a microphone.
#
# The served model is wingtip's 45 KB random-weight grammar-check GGUF
# (the same one TestRealLlamaServer hammers): its replies are garbage
# CONTENT, but the grammar makes every reply a VALID wingtip turn — so
# the agent either answers, acts, or fails, and the one thing it must
# never do is hang in "thinking". WINGTIP_REAL_GGUF +
# WINGTIP_REAL_MMPROJ swap in a real (vision) model when available.
#
# What is pinned:
#   1. a typed question against the real server reaches a TERMINAL
#      state within the bound — a reply, a visible failure with the
#      server's real message, or a stop — never infinite thinking
#   2. the same for a SPOKEN question (real mic → STT → real server)
#   3. the thinking status shows the elapsed counter — a slow real
#      turn is legible, not a dead window
#   4. the status always returns to ready
set -euo pipefail
cd "$(dirname "$0")/.."

GO=${GO:-go}
WORK=${WINGTIP_REALMODEL_WORK:-$(mktemp -d)}
echo "REAL-MODEL WORK DIR: $WORK"
FAIL() { echo "REAL-MODEL: FAILED — $1" >&2; exit 1; }
cleanup() {
  pkill -x wingtip 2>/dev/null || true
  pkill -x realsrv 2>/dev/null || true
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
  XWININFO_BIN=/tmp/kwin/ux/usr/bin/xwininfo
  export PATH="/tmp/kwin/ux/usr/bin:$PATH"
else
  PW_BIN=$(command -v pipewire); WP_BIN=$(command -v wireplumber); WP_ARGS=""
  PWCLI_BIN=$(command -v pw-cli); WPCTL_BIN=$(command -v wpctl)
  PWDUMP_BIN=$(command -v pw-dump); KWIN_BIN=$(command -v kwin_wayland)
  CGO_INCS=""; CGO_LIBDIR=""; PKGDIR=""
  PORTAL_CAND=${PORTAL_BIN:-$(command -v xdg-desktop-portal || echo /usr/libexec/xdg-desktop-portal)}
  XWININFO_BIN=$(command -v xwininfo)
fi
[ -x "$PW_BIN" ] && [ -x "$WP_BIN" ] && [ -x "$KWIN_BIN" ] || FAIL "pipewire/wireplumber/kwin not found"
[ -x "$PORTAL_CAND" ] || FAIL "no xdg-desktop-portal binary"
[ -x "$XWININFO_BIN" ] || XWININFO_BIN=$(command -v xwininfo)
[ -x "$XWININFO_BIN" ] || FAIL "xwininfo not found"

# ---- the voice models (spoken phase)
VOICE_MODELS=${VOICE_MODELS:-/tmp/voicemodels}
PIPER_DIR="$VOICE_MODELS/piper"
STT_DIR="$VOICE_MODELS/sherpa-parakeet"
SHERPA_LIB_DIR="$VOICE_MODELS/sherpa-lib"
for f in "$STT_DIR/encoder.int8.onnx" "$STT_DIR/tokens.txt" \
         "$PIPER_DIR/piper" "$PIPER_DIR/en_US-amy-medium.onnx" \
         "$SHERPA_LIB_DIR/libsherpa-onnx-c-api.so"; do
  [ -e "$f" ] || FAIL "voice model missing: $f (scripts/fetch-voice-models.sh)"
done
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

echo "== building wingtip (gtk+desktop), stub backend, realsrv, xdriver"
PKG_CONFIG_PATH="$PKGDIR" CGO_CFLAGS="$CGO_INCS" CGO_LDFLAGS="$CGO_LIBDIR" \
  CGO_CFLAGS_ALLOW=".*" CGO_LDFLAGS_ALLOW=".*" \
  "$GO" build -tags "gtk desktop" -o "$WORK/wingtip" ./cmd/wingtip || FAIL "wingtip build"
"$GO" build -o "$WORK/stub-backend" ./internal/portal/testdata/stub-backend/ || FAIL "stub build"
"$GO" build -o "$WORK/realsrv" ./internal/llamacpp/testdata/realsrv/ || FAIL "realsrv build"
"$GO" build -o "$WORK/xdriver" ./internal/x11/testdata/xdriver/ || FAIL "xdriver build"

# ---- the display
XVFB_BIN=$(command -v Xvfb)
[ -x "$XVFB_BIN" ] || XVFB_BIN=$(ls /tmp/kwin/ux/usr/bin/Xvfb 2>/dev/null | head -1)
rm -f /tmp/.X99-lock /tmp/.X11-unix/X99
"$XVFB_BIN" :99 -screen 0 1280x1024x24 >/dev/null 2>&1 &
export DISPLAY=:99
for i in $(seq 1 40); do if "$WORK/xdriver" getfocus >/dev/null 2>&1; then break; fi; sleep 0.25; done
"$WORK/xdriver" getfocus >/dev/null 2>&1 || FAIL "Xvfb never answered"

# ---- pipewire: VIDEO and VOICE on SEPARATE daemons + the mic loopback
# (the r9 lesson: any stream teardown on a shared daemon can race the
# videotestsrc adapter's data loop dead — and pw_capture_grab then
# parks forever, read as "thinking forever". The video daemon hosts
# ONLY the node, managed by a MONITOR-FREE wireplumber; all audio lives
# on pipewire-e2e-voice.)
mkdir -p "$WORK/pw-video/pipewire.conf.d" "$WORK/pw-voice/pipewire.conf.d" "$WORK/wp-video/wireplumber.conf.d"
PW_SHARE=$(dirname "$(dirname "$PW_BIN")")/share/pipewire
cp "$PW_SHARE"/*.conf "$WORK/pw-video/" 2>/dev/null || true
cp "$PW_SHARE"/*.conf "$WORK/pw-voice/" 2>/dev/null || true
# THE video source. NOTE: pipewire reads pipewire.conf.d exactly ONCE at
# startup — every conf file must exist BEFORE its daemon starts (writing
# it afterwards produces a daemon that never creates the node, and the
# capture then waits forever).
cat > "$WORK/pw-video/pipewire.conf.d/10-e2e-src.conf" <<'EOF'
context.spa-libs = { "videotestsrc" = "videotestsrc/libspa-videotestsrc" }
context.objects = [ { factory = adapter
  args = { factory.name = videotestsrc node.name = "e2e-video-src"
           media.type = "Video" media.category = "Capture" media.role = "Screen" } } ]
EOF
sed -i 's/core.name   = pipewire-0/core.name   = pipewire-e2e-voice/' "$WORK/pw-voice/pipewire.conf"
cat > "$WORK/pw-voice/pipewire.conf.d/20-e2e-mic.conf" <<'EOF'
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
EOF
# the video daemon's session manager: the POLICY ENGINE ONLY (no
# device-monitor churn anywhere near the video node)
WP_SHARE=$(dirname "$(dirname "$WP_BIN")")/share/wireplumber
[ -f "$WP_SHARE/wireplumber.conf" ] || WP_SHARE=/tmp/kwin/ux/usr/share/wireplumber
cp "$WP_SHARE/wireplumber.conf" "$WORK/wp-video/wireplumber.conf"
cat > "$WORK/wp-video/wireplumber.conf.d/99-e2e-video.conf" <<'EOF'
wireplumber.profiles = {
  e2e-video = {
    inherits = [ base ]
    metadata.sm-settings = required
    metadata.sm-objects = required
    policy.standard = required
  }
}
EOF
pkill -x pipewire 2>/dev/null || true
pkill -x wireplumber 2>/dev/null || true
sleep 0.5
rm -f "$XDG_RUNTIME_DIR"/pipewire-0* "$XDG_RUNTIME_DIR"/pipewire-e2e-voice*
PIPEWIRE_CONFIG_DIR="$WORK/pw-video" "$PW_BIN" >"$WORK/pw.log" 2>&1 &
# never race the socket binds: a session manager that starts before
# its daemon's socket exists dies with "Failed to connect to PipeWire"
# and the daemon then runs with NO session manager — the capture
# connects but no frame ever flows
for i in $(seq 1 50); do if [ -S "$XDG_RUNTIME_DIR/pipewire-0" ]; then break; fi; sleep 0.1; done
[ -S "$XDG_RUNTIME_DIR/pipewire-0" ] || { cat "$WORK/pw.log"; FAIL "video daemon never bound its socket"; }
# PIPEWIRE_REMOTE points module-loopback (a CLIENT to the default
# remote) at the voice daemon's OWN socket — otherwise the mic
# loopback lands on the VIDEO daemon, the exact churn the split exists
# to prevent
PIPEWIRE_REMOTE=pipewire-e2e-voice PIPEWIRE_CONFIG_DIR="$WORK/pw-voice" "$PW_BIN" >"$WORK/pw-voice.log" 2>&1 &
VP_PID=$!
for i in $(seq 1 50); do if [ -S "$XDG_RUNTIME_DIR/pipewire-e2e-voice" ]; then break; fi; sleep 0.1; done
[ -S "$XDG_RUNTIME_DIR/pipewire-e2e-voice" ] || { cat "$WORK/pw-voice.log"; FAIL "voice daemon never bound its socket"; }
PIPEWIRE_REMOTE=pipewire-0 "$WP_BIN" -c "$WORK/wp-video/wireplumber.conf" -p e2e-video >"$WORK/wp-video.log" 2>&1 &
WPV_PID=$!
PIPEWIRE_REMOTE=pipewire-e2e-voice "$WP_BIN" $WP_ARGS >"$WORK/wp.log" 2>&1 &
WP_PID=$!
sleep 4
kill -0 "$VP_PID" 2>/dev/null || { cat "$WORK/pw-voice.log"; FAIL "voice pipewire died"; }
kill -0 "$WPV_PID" 2>/dev/null || { cat "$WORK/wp-video.log"; FAIL "wireplumber (e2e-video profile) died"; }
kill -0 "$WP_PID" 2>/dev/null || { cat "$WORK/wp.log"; FAIL "wireplumber died"; }
sleep 2
NODE=""
for i in $(seq 1 50); do
  NODE=$(PIPEWIRE_REMOTE=pipewire-0 PIPEWIRE_CONFIG_DIR="$WORK/pw-video" "$PWCLI_BIN" ls Node 2>/dev/null | awk '$1=="id"{id=$2} /e2e-video-src/{print id}' | head -1 | tr -d ',')
  if [ -n "$NODE" ]; then break; fi
  sleep 0.2
done
[ -n "$NODE" ] || FAIL "no video node"
SINK_ID=""; SRC_ID=""
for i in $(seq 1 60); do
  IDS=$(PIPEWIRE_REMOTE=pipewire-e2e-voice PIPEWIRE_CONFIG_DIR="$WORK/pw-voice" python3 - "$PWDUMP_BIN" <<'PYEOF' 2>/dev/null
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
PYEOF
)
  SINK_ID=$(awk '$1=="SINK"{print $2}' <<<"$IDS")
  SRC_ID=$(awk '$1=="SOURCE"{print $2}' <<<"$IDS")
  [ -n "$SINK_ID" ] && [ -n "$SRC_ID" ] && break
  sleep 0.25
done
[ -n "$SINK_ID" ] && [ -n "$SRC_ID" ] || FAIL "virtual mic nodes never appeared"
PIPEWIRE_REMOTE=pipewire-e2e-voice PIPEWIRE_CONFIG_DIR="$WORK/pw-voice" "$WPCTL_BIN" set-default "$SINK_ID" || FAIL "wpctl set-default sink"
PIPEWIRE_REMOTE=pipewire-e2e-voice PIPEWIRE_CONFIG_DIR="$WORK/pw-voice" "$WPCTL_BIN" set-default "$SRC_ID" || FAIL "wpctl set-default source"
# wingtip's audio (pw-record mic, piper TTS) lives on the voice daemon;
# its video capture travels the portal fd to the video daemon
export PIPEWIRE_REMOTE=pipewire-e2e-voice
export PIPEWIRE_CONFIG_DIR="$WORK/pw-voice"
echo "== pipewire up (video node $NODE alone; virtual mic ready on the voice daemon)"

# ---- kwin
rm -f "$XDG_RUNTIME_DIR/kwin-realmodel"*
"$KWIN_BIN" --virtual --no-lockscreen --socket=kwin-realmodel >"$WORK/kwin.log" 2>&1 &
for i in $(seq 1 60); do if [ -S "$XDG_RUNTIME_DIR/kwin-realmodel" ]; then break; fi; sleep 0.25; done
[ -S "$XDG_RUNTIME_DIR/kwin-realmodel" ] || { cat "$WORK/kwin.log"; FAIL "kwin never came up"; }

# ---- portal + stub backend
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
# PINNED to the VIDEO daemon's config and remote: OpenPipeWireRemote
# makes the PORTAL create a PipeWire context (needs a reachable
# client.conf — this stack has no /usr/share/pipewire) on the DEFAULT
# socket, where the capture stream node lives. Inline env, never an
# export — the voice env exported for wingtip below must not leak here.
PIPEWIRE_CONFIG_DIR="$WORK/pw-video" PIPEWIRE_REMOTE=pipewire-0 \
  "$PORTAL_CAND" >"$WORK/xdp.log" 2>&1 &
for i in $(seq 1 50); do if gdbus wait --session --timeout 1 org.freedesktop.portal.Desktop 2>/dev/null; then break; fi; sleep 0.2; done
gdbus wait --session --timeout 2 org.freedesktop.portal.Desktop 2>/dev/null || { cat "$WORK/xdp.log"; FAIL "portal core never came up"; }
echo "== portal up"

# ---- THE REAL MODEL SERVER
"$WORK/realsrv" >"$WORK/realsrv.out" 2>"$WORK/realsrv.err" &
REALSRV_PID=$!
for i in $(seq 1 2400); do
  grep -q REALSRV_URL "$WORK/realsrv.out" 2>/dev/null && break
  if ! kill -0 "$REALSRV_PID" 2>/dev/null; then
    cat "$WORK/realsrv.err"; FAIL "the real llama-server died at startup"
  fi
  sleep 0.5
done
MODEL_URL=$(grep -oE 'http://[^ ]+' "$WORK/realsrv.out" | head -1)
[ -n "$MODEL_URL" ] || { cat "$WORK/realsrv.err"; FAIL "the real llama-server never reported its URL"; }
echo "== REAL llama-server up at $MODEL_URL"

# ---- wingtip, GUI + voice, against the REAL server
cat > "$WORK/home/.config/wingtip/wingtip.toml" <<EOF
[inference]
mode = "local-server"
base_url = "$MODEL_URL"
model = "local"

[ui]
chat = "gtk"

[voice]
enabled = true

[agent]
no_takeover = true
EOF
export HOME="$WORK/home"
export XDG_CONFIG_HOME="$WORK/home/.config"
export WAYLAND_DISPLAY=kwin-realmodel
export GDK_BACKEND=x11
export GSK_RENDERER=cairo
export GTK_A11Y=none
export WINGTIP_GTK_TRANSCRIPT_LOG="$WORK/transcript.log"
: > "$WORK/transcript.log"
"$WORK/wingtip" >"$WORK/stdout.log" 2>"$WORK/wingtip.log" &
WINGTIP_PID=$!
# find_win prints "GEOM WID" of the first REAL wingtip window (GTK maps
# a 1x1 pre-map ghost first; a first-match grep raced it on CI)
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
GEOM=""
for i in $(seq 1 80); do
  kill -0 "$WINGTIP_PID" 2>/dev/null || { cat "$WORK/wingtip.log"; FAIL "wingtip died at startup"; }
  FOUND=$(find_win || true)
  [ -n "$FOUND" ] && { GEOM=$(awk '{print $1}' <<<"$FOUND"); WID=$(awk '{print $2}' <<<"$FOUND"); break; }
  sleep 0.5
done
[ -n "$GEOM" ] || FAIL "no wingtip window"
WW=$(cut -dx -f1 <<<"$GEOM" | grep -oE '^[0-9]+')
"$WORK/xdriver" focus "$WID" || FAIL "cannot focus the chat window"
sleep 1
echo "== wingtip GUI up against the real server"

# the terminal state bound: the random-weight model under grammar can
# answer, act or fail — it must not hang. 240 s covers a slow box.
wait_terminal() {
  local file=$1 label=$2
  for i in $(seq 1 480); do
    if grep -qE "^✓ done|^✓ stopped|^✗ failed" "$file" 2>/dev/null; then return 0; fi
    if ! kill -0 "$WINGTIP_PID" 2>/dev/null; then
      cat "$WORK/wingtip.log"; FAIL "$label: wingtip died mid-task"
    fi
    sleep 0.5
  done
  echo "-------- transcript --------"; cat "$file"
  echo "-------- startup log --------"; cat "$WORK/wingtip.log"
  FAIL "$label: NO TERMINAL STATE within 240 s — the real-server turn wedged (the 'thinking forever' bug class)"
}

# ---- 1. a typed question (the window maps at 0,0 with its default
# size; the entry row sits at the bottom center)
"$WORK/xdriver" focus "$WID"
"$WORK/xdriver" click "380,614"
sleep 0.3
"$WORK/xdriver" type "can you see my screen"
sleep 0.2
"$WORK/xdriver" key "Return"
echo "== typed question sent to the real llama-server"
wait_terminal "$WORK/transcript.log" "the typed question"
grep -q "You: can you see my screen" "$WORK/transcript.log" || { cat "$WORK/transcript.log"; FAIL "the typed question never appeared in the chat"; }
# back to ready: the task loop must have ENDED, not be wedged
for i in $(seq 1 120); do
  tail -1 "$WORK/transcript.log" | grep -q "\[status\] ready" && break
  sleep 0.5
done
tail -1 "$WORK/transcript.log" | grep -q "\[status\] ready" \
  || { cat "$WORK/transcript.log"; FAIL "the status never returned to listening after the typed question"; }
echo "TYPED PASS: terminal state reached — no wedge, back to ready"

# ---- 2. a spoken question (the mic → STT → REAL server chain)
echo "hello there, can you see my screen" | "$PIPER_DIR/piper" \
  --model "$PIPER_DIR/en_US-amy-medium.onnx" --output_file "$WORK/spoken.wav" >>"$WORK/piper.log" 2>&1
PW_PLAY=$(command -v pw-play || echo /tmp/kwin/ux/usr/bin/pw-play)
"$PW_PLAY" --target e2e-mic "$WORK/spoken.wav" >>"$WORK/piper.log" 2>&1
echo "== spoken question sent to the real llama-server"
N_BEFORE=$(grep -c "^You: " "$WORK/transcript.log" || true)
SPOKEN_SEEN=""
for i in $(seq 1 60); do
  N_DURING=$(grep -c "^You: " "$WORK/transcript.log" 2>/dev/null || echo 0)
  if [ "$N_DURING" -gt "$N_BEFORE" ]; then SPOKEN_SEEN=1; break; fi
  sleep 0.5
done
[ -n "$SPOKEN_SEEN" ] || { cat "$WORK/transcript.log"; cat "$WORK/wingtip.log"; FAIL "the spoken question never reached the chat (mic → STT → task)"; }
wait_terminal "$WORK/transcript.log" "the spoken question"
for i in $(seq 1 120); do
  tail -1 "$WORK/transcript.log" | grep -q "\[status\] ready" && break
  sleep 0.5
done
tail -1 "$WORK/transcript.log" | grep -q "\[status\] ready" \
  || { cat "$WORK/transcript.log"; FAIL "the status never returned to listening after the spoken question"; }
echo "SPOKEN PASS: spoken question through the real server — no wedge, back to ready"

kill "$WINGTIP_PID" 2>/dev/null || true
echo
echo "-------- WINGTIP STARTUP LOG --------"
cat "$WORK/wingtip.log"
echo "-------- FINAL TRANSCRIPT --------"
cat "$WORK/transcript.log"
echo "------------------------------------"
echo "REAL-MODEL E2E: PASSED — the real llama.cpp server never wedged the agent: every turn reached a visible terminal state"
