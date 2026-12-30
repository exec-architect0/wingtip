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
# scripts/run-full-stack-e2e.sh compact  — the AUTO-COMPACTION run:
# phase B runs with a small context_window (1500 tokens; each
# screenshot estimates ~1200) so the agent's context really fills up
# mid-task. The compaction pass must fire (a free-text summarize
# request to the model), the four-label summary must replace the
# history, and the task must run to completion on the compacted
# transcript — asserted from the agent's log, the model's request
# log, and the terminal transcript.
#
# scripts/run-full-stack-e2e.sh voice  — the VOICE end-to-end run:
# phase B is driven entirely through the MICROPHONE. A null-audio-sink
# in the real pipewire graph is the virtual speaker+mic: the harness
# synthesizes real speech (piper, the same engine wingtip speaks with)
# and plays it into the sink; wingtip's real pw-record captures the
# sink's monitor; the real VAD/AEC/barge-in chain runs; the real
# sherpa-onnx STT engine transcribes it; the transcript becomes the
# task; the agent executes it on the real stack; the model's replies
# are spoken back through the real audio graph (landing on the same
# monitor — so the AEC must cancel wingtip's own voice or the run
# self-interrupts). Voice models must be laid out first — see
# scripts/fetch-voice-models.sh.
#
# CI (all components from apt):
#   dbus-run-session -- scripts/run-full-stack-e2e.sh
# Local (extracted Plasma stack in the sandbox): same command — the
# script auto-detects the extraction under /tmp/kwin.
set -euo pipefail
cd "$(dirname "$0")/.."
MODE=${1:-fullstack}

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
           /tmp/kwin/ux/usr/libexec/xdg-desktop-portal \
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

# ---- voice mode: the virtual microphone + the real voice engines
# The null-audio-sink is a REAL pipewire graph object: whatever plays
# into it appears on its monitor, and pw-record (wingtip's production
# recorder) captures that monitor as the default source. The agent's
# own TTS also plays into it (the default sink), so the mic genuinely
# hears wingtip's voice — the AEC path runs for real.
if [ "$MODE" = voice ]; then
  VOICE_MODELS=${VOICE_MODELS:-/tmp/voicemodels}
  PIPER_DIR="$VOICE_MODELS/piper"
  STT_DIR="$VOICE_MODELS/sherpa-parakeet"
  STT_BIN_DIR=$(dirname "$(command -v sherpa-onnx-offline || echo "$VOICE_MODELS/sherpa-cli-bin/sherpa-onnx-offline")")
  for f in "$STT_DIR/encoder.int8.onnx" "$STT_DIR/decoder.int8.onnx" \
           "$STT_DIR/joiner.int8.onnx" "$STT_DIR/tokens.txt" \
           "$PIPER_DIR/piper" "$PIPER_DIR/en_US-amy-medium.onnx" \
           "$PIPER_DIR/en_US-amy-medium.onnx.json" "$STT_BIN_DIR/sherpa-onnx-offline"; do
    [ -e "$f" ] || FAIL "voice model missing: $f (scripts/fetch-voice-models.sh)"
  done
  # the cache layout internal/voice expects: UserCacheDir()/wingtip/voice
  VOICE_CACHE="$WORK/voice-cache"
  mkdir -p "$VOICE_CACHE/wingtip/voice"
  ln -sfn "$STT_DIR" "$VOICE_CACHE/wingtip/voice/sherpa-parakeet"
  ln -sfn "$PIPER_DIR" "$VOICE_CACHE/wingtip/voice/piper"
  export XDG_CACHE_HOME="$VOICE_CACHE"
  export LD_LIBRARY_PATH="$PIPER_DIR${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
  # shims log wingtip's real audio subprocesses, then exec the real
  # tools — wire-level proof the mic opened and the TTS played
  SHIM_DIR="$WORK/shim"; mkdir -p "$SHIM_DIR"
  export WINGTIP_SHIM_LOG="$WORK/voiceshim.log"
  : > "$WINGTIP_SHIM_LOG"
  REAL_PW_PLAY=$(command -v pw-play || echo /tmp/kwin/ux/usr/bin/pw-play)
  REAL_PW_REC=$(command -v pw-record || echo /tmp/kwin/ux/usr/bin/pw-record)
  cat > "$SHIM_DIR/pw-play" <<EOF
#!/bin/sh
echo "pw-play \$*" >> "\$WINGTIP_SHIM_LOG"
exec "$REAL_PW_PLAY" "\$@"
EOF
  cat > "$SHIM_DIR/pw-record" <<EOF
#!/bin/sh
echo "pw-record \$*" >> "\$WINGTIP_SHIM_LOG"
exec "$REAL_PW_REC" "\$@"
EOF
  chmod +x "$SHIM_DIR/pw-play" "$SHIM_DIR/pw-record"
  export PATH="$SHIM_DIR:$STT_BIN_DIR:$PIPER_DIR:$PATH"
  cat > "$WORK/pw/pipewire.conf.d/20-e2e-mic.conf" <<'EOF'
# the virtual microphone, the sanctioned pipewire pattern: the loopback
# module turns a virtual SINK into a virtual SOURCE. The harness plays
# speech into the sink; wingtip's pw-record captures the source.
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
fi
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
WP_ARGS=""
if [ -d /tmp/kwin/ux ]; then
  export WIREPLUMBER_MODULE_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/wireplumber-0.5
  export WIREPLUMBER_DATA_DIR=/tmp/kwin/ux/usr/share/wireplumber
  # the extracted binary's built-in conf/script paths point at /usr/share,
  # which does not exist here — without the explicit -c (and DATA_DIR)
  # wireplumber dies instantly and the audio graph never gets its links.
  # (Video capture survives without a session manager — the node-id
  # target links directly — but audio stream linking needs one.)
  WP_ARGS="-c /tmp/kwin/ux/usr/share/wireplumber/wireplumber.conf"
fi
"$WP_BIN" $WP_ARGS >"$WORK/wp.log" 2>&1 &
WP_PID=$!
sleep 4
# wireplumber exits instantly on config/module errors — a dead session
# manager must fail the run, not silently degrade it
if ! kill -0 "$WP_PID" 2>/dev/null; then
  cat "$WORK/wp.log"
  FAIL "wireplumber (session manager) died at startup"
fi
sleep 2
NODE=""
for i in $(seq 1 50); do
  NODE=$("$PWCLI_BIN" ls Node 2>/dev/null | awk '$1=="id"{id=$2} /e2e-video-src/{print id}' | head -1 | tr -d ',')
  if [ -n "$NODE" ]; then break; fi
  sleep 0.2
done
[ -n "$NODE" ] || { echo "PWCLI sees:"; "$PWCLI_BIN" ls Node 2>&1 | head; echo "processes:"; ps aux | grep pipewire | grep -v grep; echo "runtime dir: $XDG_RUNTIME_DIR"; ls -la "$XDG_RUNTIME_DIR" | head; FAIL "no e2e-video-src node in the real daemon"; }
echo "== pipewire: real daemon up, video node id $NODE"

# voice mode: the loopback's source must be the default source (wingtip's
# pw-record captures the default) and its sink the default target
# (wingtip's TTS plays to the default sink — deliberately feeding the
# same loopback, so the AEC has real work: the mic genuinely hears
# wingtip's own voice).
if [ "$MODE" = voice ]; then
  WPCTL=${WPCTL:-$(command -v wpctl || echo /tmp/kwin/ux/usr/bin/wpctl)}
  PWDUMP=${PWDUMP:-$(command -v pw-dump || echo /tmp/kwin/ux/usr/bin/pw-dump)}
  SINK_ID=""; SRC_ID=""
  for i in $(seq 1 60); do
    # resolve node ids by node.name (wpctl status shows only display
    # descriptions, which drift)
    IDS=$(python3 - "$PWDUMP" <<'PYEOF' 2>/dev/null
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
  [ -n "$SINK_ID" ] && [ -n "$SRC_ID" ] \
    || { "$WPCTL" status 2>&1 || true; FAIL "virtual mic nodes (e2e-mic / e2e-mic-source) never appeared in the real graph"; }
  "$WPCTL" set-default "$SINK_ID" || FAIL "wpctl set-default sink"
  "$WPCTL" set-default "$SRC_ID" || FAIL "wpctl set-default source"
  echo "== voice: virtual speaker+mic up (sink $SINK_ID, source $SRC_ID)"
fi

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
case "$MODE" in
  voice)   export WINGTIP_MOCK_SCENARIO=voice ;;
  compact) export WINGTIP_MOCK_SCENARIO=compact ;;
esac
if [ "$MODE" != fullstack ]; then
  export WINGTIP_MOCK_LOG="$WORK/mock-requests.log"
  : > "$WORK/mock-requests.log"
fi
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
echo "== PHASE B: the wingtip binary, start to finish ($( [ "$MODE" = voice ] && echo 'driven by the microphone' || echo 'terminal chat' ))"
# compact mode: a small context window so the auto-compaction pass fires
# for real mid-task (images estimate ~1200 tokens, so turn 1 already
# crosses 80% of 1500) — exactly the "context coming close to full"
# condition on a small local VLM, compressed.
CTX_LINE=""
[ "$MODE" = compact ] && CTX_LINE="context_window = 1500"
cat > "$WORK/home/.config/wingtip/wingtip.toml" <<EOF
[inference]
mode = "local-server"
base_url = "$MOCK_URL"
model = "mock-vision"
$CTX_LINE

[ui]
chat = "tui"

[agent]
no_takeover = true
EOF
if [ "$MODE" = voice ]; then
  cat >> "$WORK/home/.config/wingtip/wingtip.toml" <<'EOF'

[voice]
enabled = true
EOF
fi
export HOME="$WORK/home"
export XDG_CONFIG_HOME="$WORK/home/.config"
# fresh stub log for phase B: restart the backend (the portal re-resolves
# it by name; the old instance dies with the portal's proxy)
pkill -x stub-backend 2>/dev/null || true
rm -f "$WORK/stub.log"
"$WORK/stub-backend" "$WORK/stub.log" &
for i in $(seq 1 50); do if gdbus wait --session --timeout 1 "$STUB_NAME" 2>/dev/null; then break; fi; sleep 0.2; done

# voice mode: the SPOKEN TASK. piper — the same engine wingtip itself
# speaks with — synthesizes it; pw-play plays it into the default sink,
# whose monitor wingtip's pw-record is capturing. The spoken words are
# the ONLY input: nothing is ever typed.
if [ "$MODE" = voice ]; then
  (
    for i in $(seq 1 200); do
      if grep -q "chat: opening the front end" "$WORK/wingtip.err" 2>/dev/null; then
        break
      fi
      sleep 0.5
    done
    sleep 3   # let pw-record open the monitor first
    echo "click the square" | "$PIPER_DIR/piper" \
      --model "$PIPER_DIR/en_US-amy-medium.onnx" --output_file "$WORK/task.wav" \
      >>"$WORK/piper-synth.log" 2>&1
    "$SHIM_DIR/pw-play" --target e2e-mic "$WORK/task.wav" >>"$WORK/piper-synth.log" 2>&1
    echo "voice: spoke the task into the virtual mic" >> "$WORK/piper-synth.log"
  ) &
  SPEAKER_PID=$!
fi

set +e
if [ "$MODE" = voice ]; then
  ( sleep 400 ) | timeout 300 "$WORK/wingtip" >"$WORK/transcript.out" 2>"$WORK/wingtip.err"
else
  ( echo "click the square, then type hello, then finish"; sleep 50 ) | \
    timeout 65 "$WORK/wingtip" >"$WORK/transcript.out" 2>"$WORK/wingtip.err"
fi
RC=$?
set -e
[ -n "${SPEAKER_PID:-}" ] && kill "$SPEAKER_PID" 2>/dev/null || true
echo "---- wingtip exit: $RC"
echo "-------- STARTUP LOG (stderr) --------"
cat "$WORK/wingtip.err"
echo "-------- TRANSCRIPT (stdout) --------"
cat "$WORK/transcript.out"
echo "-------- STUB BACKEND WIRE LOG --------"
cat "$WORK/stub.log" 2>/dev/null || echo "(empty)"
if [ "$MODE" = voice ]; then
  echo "-------- VOICE SHIM LOG (real subprocess calls) --------"
  cat "$WORK/voiceshim.log" 2>/dev/null || echo "(empty)"
  echo "-------- PIPER/PLAYBACK LOG --------"
  cat "$WORK/piper-synth.log" 2>/dev/null || echo "(empty)"
fi
if [ "$MODE" != fullstack ]; then
  echo "-------- MOCK MODEL REQUEST LOG --------"
  cat "$WORK/mock-requests.log" 2>/dev/null || echo "(empty)"
fi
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

if [ "$MODE" = voice ]; then
  # 1. the real STT chain heard the spoken task (mic> prints on stdout)
  grep -qi "mic> .*squar" "$WORK/transcript.out" \
    || FAIL "the spoken task never became a mic> transcript (VAD/STT chain)"
  # 2. the transcript became THE task objective sent to the model
  python3 - "$WORK/mock-requests.log" <<'PYEOF' \
    || FAIL "the spoken transcript never reached the model as the task objective"
import json, sys
msgs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
ok = any(m.get("role") == "user" and "TASK OBJECTIVE:" in m.get("text", "")
         and "squar" in m.get("text", "").lower()
         for req in msgs for m in req)
sys.exit(0 if ok else 1)
PYEOF
  # 3. the agent ran the task to completion on the real stack
  grep -q "^You: " "$WORK/transcript.out" || FAIL "no task ever started from the spoken input"
  grep -q "^wingtip: " "$WORK/transcript.out" || FAIL "the model's speech reply never appeared in the chat"
  grep -q "· /C 250 250" "$WORK/transcript.out" || FAIL "the /C action never executed"
  grep -q '· /I "hello e2e"' "$WORK/transcript.out" || FAIL "the /I typing action never executed"
  grep -q "✓ done" "$WORK/transcript.out" || FAIL "the spoken task never completed"
  # 4. the mic really opened and the replies really played
  grep -q "pw-record" "$WORK/voiceshim.log" || FAIL "wingtip never opened the microphone (pw-record)"
  grep -q "pw-play --rate" "$WORK/voiceshim.log" || FAIL "wingtip never spoke (pw-play)"
  # 5. AEC: every task must trace back to a human mic> line — wingtip's
  # own spoken replies land on the same virtual mic, and a task that
  # appears without a transcript means the agent heard itself
  N_TASKS=$(grep -c "^You: " "$WORK/transcript.out")
  N_MIC=$(grep -c "^mic> " "$WORK/transcript.out")
  [ "$N_TASKS" -le "$N_MIC" ] || FAIL "$N_TASKS tasks from $N_MIC spoken utterances (AEC/barge-in self-hear)"
  echo "FULL-STACK VOICE E2E: PASSED — spoken task → real STT → agent → real stack → spoken replies, no self-interrupt"
elif [ "$MODE" = compact ]; then
  # 1. the auto-compaction pass fired for real (the agent logs it)
  grep -q "compacted transcript" "$WORK/wingtip.err" \
    || FAIL "compaction never fired (context_window=1500, threshold 1200 tokens)"
  # 2. the compaction request really went to the model (free text, no
  #    grammar), and the compacted history really served later turns
  python3 - "$WORK/mock-requests.log" <<'PYEOF' \
    || FAIL "the compaction pass never reached the model / never replaced the history"
import json, sys
reqs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
texts = [m.get("text", "") for r in reqs for m in r]
saw_compress = any("Compress the task history" in t for t in texts)
saw_summary = any("[CONTEXT SUMMARY]" in t for t in texts)
sys.exit(0 if (saw_compress and saw_summary) else 1)
PYEOF
  # 3. the task ran to completion ON the compacted transcript
  grep -q "· /C 250 250" "$WORK/transcript.out" || FAIL "the /C action never executed"
  grep -q '· /I "hello e2e"' "$WORK/transcript.out" || FAIL "the /I typing action never executed after compaction"
  grep -q "✓ done" "$WORK/transcript.out" || FAIL "the task never completed on the compacted history"
  echo "FULL-STACK COMPACT E2E: PASSED — context filled → compaction fired → summary served the rest of the task → completion"
else
  grep -q "full stack" "$WORK/transcript.out" || FAIL "task never produced output"
  grep -q '· /I "hello e2e"' "$WORK/transcript.out" || FAIL "the /I typing action never executed"
  echo "FULL-STACK E2E: PASSED — real kwin, real pipewire frames, real portal, real binary"
fi
