#!/bin/bash
# Reproduces and pins the kwin-6.3.6 screencast contract against wingtip's
# real capture client — the test that would have caught the v0.2.11
# "capture failed 3 times: pipewire: stream failed" bug class on
# real-GPU Plasma desktops.
#
# It runs a real pipewire daemon + wireplumber, then the kwin-faithful
# mock source (internal/pipewire/testdata/kwinmock-src) in BOTH
# negotiation branches:
#   memfd  — kwin's no-GPU branch (the only branch any pre-v0.2.12 test
#            ever exercised)
#   dmabuf — kwin's GPU branch: DmaBuf-only buffers, fd-carried frames
#            (what every real desktop gets — and what broke wingtip)
# and drives the production capture client against each, verifying the
# SMPTE bars arrive with the correct byte order.
#
# Usage: dbus-run-session -- scripts/run-kwinmock-test.sh
# (a session bus is required by the daemon's modules)
set -euo pipefail
cd "$(dirname "$0")/.."

GO=${GO:-go}
WORK=$(mktemp -d)
FAIL() { echo "KWINMOCK TEST: FAILED — $1" >&2; exit 1; }
cleanup() {
  pkill -x kwinmock-src 2>/dev/null || true
  pkill -x wireplumber 2>/dev/null || true
  pkill -x pipewire 2>/dev/null || true
}
trap cleanup EXIT

# ---- environment: the extracted Plasma stack, or system pipewire
if [ -d /tmp/kwin/ux ]; then
  export SPA_PLUGIN_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/spa-0.2
  export PIPEWIRE_MODULE_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/pipewire-0.3
  export LD_LIBRARY_PATH="/tmp/kwin/ux/usr/lib/x86_64-linux-gnu${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
  export WIREPLUMBER_MODULE_DIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/wireplumber-0.5
  export WIREPLUMBER_DATA_DIR=/tmp/kwin/ux/usr/share/wireplumber
  PW_BIN=${PW_BIN:-/tmp/kwin/ux/usr/bin/pipewire}
  WP_BIN=${WP_BIN:-/tmp/kwin/ux/usr/bin/wireplumber}
  PWCLI_BIN=${PWCLI_BIN:-/tmp/kwin/ux/usr/bin/pw-cli}
  WP_ARGS="-c /tmp/kwin/ux/usr/share/wireplumber/wireplumber.conf"
  CGO_INCS="-I/tmp/kwin/ux/usr/include/pipewire-0.3 -I/tmp/kwin/ux/usr/include/spa-0.2"
  CGO_LIBDIR="-L/tmp/kwin/ux/usr/lib/x86_64-linux-gnu"
  PKGDIR=/tmp/kwin/ux/usr/lib/x86_64-linux-gnu/pkgconfig
else
  PW_BIN=${PW_BIN:-$(command -v pipewire)}
  WP_BIN=${WP_BIN:-$(command -v wireplumber)}
  PWCLI_BIN=${PWCLI_BIN:-$(command -v pw-cli)}
  WP_ARGS=""
  CGO_INCS=""; CGO_LIBDIR=""; PKGDIR=""
fi
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/tmp/xdg-run}
mkdir -p "$XDG_RUNTIME_DIR" && chmod 700 "$XDG_RUNTIME_DIR"

echo "== building the kwin-faithful mock source + the desktop tests"
PKG_CONFIG_PATH="$PKGDIR" CGO_CFLAGS="$CGO_INCS" CGO_LDFLAGS="$CGO_LIBDIR" \
  CGO_CFLAGS_ALLOW=".*" CGO_LDFLAGS_ALLOW=".*" \
  "$GO" build -tags desktop -o "$WORK/kwinmock-src" \
  ./internal/pipewire/testdata/kwinmock-src/ || FAIL "mock build"

mkdir -p "$WORK/pw/pipewire.conf.d"
PW_SHARE=$(dirname "$(dirname "$PW_BIN")")/share/pipewire
cp "$PW_SHARE"/*.conf "$WORK/pw/" 2>/dev/null || true
export PIPEWIRE_CONFIG_DIR="$WORK/pw"

pkill -x pipewire 2>/dev/null || true
pkill -x wireplumber 2>/dev/null || true
sleep 0.5
rm -f "$XDG_RUNTIME_DIR"/pipewire-0*
"$PW_BIN" >"$WORK/pw.log" 2>&1 &
for i in $(seq 1 50); do if [ -S "$XDG_RUNTIME_DIR/pipewire-0" ]; then break; fi; sleep 0.2; done
[ -S "$XDG_RUNTIME_DIR/pipewire-0" ] || { cat "$WORK/pw.log"; FAIL "pipewire daemon never came up"; }
"$WP_BIN" $WP_ARGS >"$WORK/wp.log" 2>&1 &
WP_PID=$!
sleep 2
if ! kill -0 "$WP_PID" 2>/dev/null; then
  cat "$WORK/wp.log"
  FAIL "wireplumber (session manager) died at startup"
fi
echo "== pipewire + wireplumber up"

for MODE in memfd dmabuf; do
  echo "== mode: $MODE"
  WINGTIP_KWINMOCK_MODE=$MODE WINGTIP_KWINMOCK_SIZE=640x480 \
    "$WORK/kwinmock-src" >"$WORK/mock-$MODE.out" 2>&1 &
  MOCK_PID=$!
  NODE=""
  for i in $(seq 1 50); do
    if grep -q KWINMOCK_NODE "$WORK/mock-$MODE.out" 2>/dev/null; then break; fi
    if ! kill -0 "$MOCK_PID" 2>/dev/null; then
      cat "$WORK/mock-$MODE.out"
      FAIL "kwinmock-src ($MODE) died"
    fi
    sleep 0.2
  done
  NODE=$(grep -oE 'KWINMOCK_NODE=[0-9]+' "$WORK/mock-$MODE.out" | head -1 | cut -d= -f2)
  [ -n "$NODE" ] || { cat "$WORK/mock-$MODE.out"; FAIL "mock ($MODE) never bound a node"; }
  echo "== mock ($MODE) node: $NODE"

  if WINGTIP_KWINMOCK_NODE="$NODE" WINGTIP_KWINMOCK_MODE="$MODE" \
     PKG_CONFIG_PATH="$PKGDIR" CGO_CFLAGS="$CGO_INCS" CGO_LDFLAGS="$CGO_LIBDIR" \
     CGO_CFLAGS_ALLOW=".*" CGO_LDFLAGS_ALLOW=".*" \
     "$GO" test -tags desktop -count=1 -v -timeout 60s \
       -run TestKwinMockCapture ./internal/pipewire/; then
    echo "== $MODE branch: PASSED"
  else
    FAIL "$MODE branch: the capture client failed against the kwin-faithful source"
  fi
  pkill -x kwinmock-src 2>/dev/null || true
  sleep 0.3
done
echo "KWINMOCK TEST: PASSED — the production capture client survives kwin 6.3.6's negotiation in BOTH branches (memfd + dmabuf), SMPTE-verified"
