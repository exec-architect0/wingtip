#!/bin/bash
# Runs wingtip's portal client against the REAL xdg-desktop-portal core
# through every scenario a real desktop can produce — not just the happy
# path. A stub that only answers instantly can never expose: consent
# dialogs that take seconds (slow), users who refuse (deny), portal
# backends that crash mid-Start (crash — the real-world "Remote peer
# disconnected"), source selection that fails (failsel), portals without
# ScreenCast at all (nosc), and the core process dying mid-flow
# (corekill).
#
# Local usage (extracted portal in the sandbox):
#   dbus-run-session -- env PORTAL_BIN=/tmp/xdp/ux/usr/libexec/xdg-desktop-portal \
#     LD_LIBRARY_PATH=... scripts/run-real-portal-test.sh
#
# CI usage (system portal): dbus-run-session -- scripts/run-real-portal-test.sh
#
# A single scenario: scripts/run-real-portal-test.sh slow
#
# Scenario exit codes: 0 pass, 1 client failure (ours), 2 the CORE
# itself died (upstream crash — the caller retries exactly once).
set -euo pipefail
cd "$(dirname "$0")/.."

GO=${GO:-go}
MODES=${1:-"full slow deny crash failsel nosc corekill partial selerr"}
PORTAL_BIN=${PORTAL_BIN:-$(command -v xdg-desktop-portal || true)}
if [ -z "$PORTAL_BIN" ]; then
  PORTAL_BIN=/usr/libexec/xdg-desktop-portal
fi
STUB_NAME=org.freedesktop.impl.portal.desktop.wingtiptest

WORK=$(mktemp -d)
PORTAL_PID=""
BABYSITTER_PID=""
cleanup() {
  [ -n "$PORTAL_PID" ] && kill "$PORTAL_PID" 2>/dev/null || true
  [ -n "$BABYSITTER_PID" ] && kill "$BABYSITTER_PID" 2>/dev/null || true
  pkill -x stub-backend 2>/dev/null || true
}
trap cleanup EXIT

"$GO" build -o "$WORK/stub-backend" ./internal/portal/testdata/stub-backend/
mkdir -p "$WORK/portals" "$WORK/config"
export XDG_DESKTOP_PORTAL_DIR="$WORK/portals"
export XDG_CURRENT_DESKTOP=wingtiptest
export XDG_CONFIG_HOME="$WORK/config"

# release_scenario: kill this scenario's processes and WAIT until the
# stub bus name is really gone — the next scenario's gdbus wait must not
# see a dying owner (the portal would bind its backend proxy to a ghost
# and every frontend call fails in milliseconds).
release_scenario() {
  [ -n "$PORTAL_PID" ] && kill "$PORTAL_PID" 2>/dev/null || true
  [ -n "$BABYSITTER_PID" ] && kill "$BABYSITTER_PID" 2>/dev/null || true
  BABYSITTER_PID=""
  pkill -x stub-backend 2>/dev/null || true
  # a core that crashed under systemd user units hits the crash-loop
  # rate limit — bus activation then refuses to bring it back, which
  # starved the upstream-crash retry for its whole 30 s wait
  systemctl --user reset-failed 2>/dev/null || true
  for i in $(seq 1 100); do
    if ! gdbus call --session --dest org.freedesktop.DBus \
        --method org.freedesktop.DBus.GetNameOwner "$STUB_NAME" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.05
  done
  return 0
}

run_scenario() {
  local mode=$1
  local rc=0
  echo "=== scenario: $mode"
  rm -f "$WORK/stub.log" "$WORK/crash.marker" "$WORK/portal.pid" "$WORK/stub.pid"

  # the STUB reads WINGTIP_STUB_MODE/STATE from ITS environment — set
  # them before the stub process is ever started
  export WINGTIP_STUB_MODE="$mode"
  export WINGTIP_STUB_STATE="$WORK/crash.marker"

  # the .portal file must TELL THE TRUTH about what the stub exports:
  # declaring an interface the backend does not implement makes the
  # core export a frontend whose backend calls fail — a real 1.21
  # core segfaults on that path (CI caught it). nosc = a genuinely
  # RemoteDesktop-only portal.
  local INTERFACES="org.freedesktop.impl.portal.RemoteDesktop;"
  if [ "$mode" != nosc ]; then
    INTERFACES="org.freedesktop.impl.portal.RemoteDesktop;org.freedesktop.impl.portal.ScreenCast;"
  fi
  cat > "$WORK/portals/wingtiptest.portal" <<EOF
[portal]
Name=wingtiptest
DBusName=$STUB_NAME
Interfaces=$INTERFACES
UseIn=wingtiptest
EOF

  # the crash scenario's babysitter restarts the stub after its
  # mid-Start death (a real backend is bus-activated and comes back);
  # bounded so an early harness exit can never orphan a respawner
  if [ "$mode" = crash ]; then
    (
      n=0
      while [ ! -f "$WORK/crash.marker" ] && [ "$n" -lt 100 ]; do
        "$WORK/stub-backend" "$WORK/stub.log" || true
        sleep 0.2
        n=$((n+1))
      done
      "$WORK/stub-backend" "$WORK/stub.log" &
    ) &
    BABYSITTER_PID=$!
  else
    "$WORK/stub-backend" "$WORK/stub.log" &
    echo $! > "$WORK/stub.pid"
  fi

  # corekill: kill the CORE the instant it forwards SelectDevices (the
  # stub holds its answer 500 ms) — the client's pending call then
  # fails with a transport error, exactly the "Remote peer
  # disconnected" real desktops produce
  if [ "$mode" = corekill ]; then
    (
      for i in $(seq 1 600); do
        if grep -q rd_select_devices "$WORK/stub.log" 2>/dev/null &&
           [ -s "$WORK/portal.pid" ]; then
          kill "$(cat "$WORK/portal.pid")" 2>/dev/null || true
          break
        fi
        sleep 0.01
      done
    ) &
  fi

  # the portal resolves backends AT STARTUP: wait for the stub's name
  # deterministically, never with a sleep
  local seen=""
  for i in $(seq 1 100); do
    if gdbus wait --session --timeout 1 "$STUB_NAME" 2>/dev/null; then
      seen=1
      break
    fi
    sleep 0.2
  done
  if [ -z "$seen" ]; then
    echo "stub backend never claimed its name"
    release_scenario
    return 1
  fi
  "$PORTAL_BIN" >"$WORK/xdp.log" 2>&1 &
  PORTAL_PID=$!
  echo "$PORTAL_PID" > "$WORK/portal.pid"

  if WINGTIP_TEST_REAL_PORTAL=1 WINGTIP_TEST_STUB_MODE="$mode" \
    "$GO" test -count=1 -timeout 120s -run TestRealPortalSession ./internal/portal/; then
    release_scenario
    return 0
  fi
  # OUR failure — unless the core process itself died (Ubuntu's
  # optimized portal build segfaults occasionally; the identical deb
  # runs clean locally, unreproducible)
  if [ -n "$PORTAL_PID" ] && ! kill -0 "$PORTAL_PID" 2>/dev/null; then
    echo "=== the portal CORE died mid-scenario (upstream crash)"
    release_scenario
    return 2
  fi
  release_scenario
  return 1
}

for m in $MODES; do
  rc=0
  run_scenario "$m" || rc=$?
  if [ "$rc" -eq 2 ]; then
    echo "=== retrying $m once (upstream core crash)"
    run_scenario "$m" || exit 1
  elif [ "$rc" -ne 0 ]; then
    exit 1
  fi
done
echo "=== all scenarios passed"
