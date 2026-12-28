#!/bin/bash
# Runs wingtip's portal client against the REAL xdg-desktop-portal core
# through every scenario a real desktop can produce — not just the happy
# path. A stub that only answers instantly can never expose: consent
# dialogs that take seconds (slow), users who refuse (deny), portal
# backends that crash mid-Start (crash — the real-world "Remote peer
# disconnected"), source selection that fails (failsel), and portals
# without ScreenCast at all (nosc).
#
# Local usage (extracted portal in the sandbox):
#   dbus-run-session -- env PORTAL_BIN=/tmp/xdp/ux/usr/libexec/xdg-desktop-portal \
#     LD_LIBRARY_PATH=... scripts/run-real-portal-test.sh
#
# CI usage (system portal): dbus-run-session -- scripts/run-real-portal-test.sh
#
# A single scenario: scripts/run-real-portal-test.sh slow
set -euo pipefail
cd "$(dirname "$0")/.."

GO=${GO:-go}
MODES=${1:-"full slow deny crash failsel nosc corekill"}
PORTAL_BIN=${PORTAL_BIN:-$(command -v xdg-desktop-portal || true)}
if [ -z "$PORTAL_BIN" ]; then
  PORTAL_BIN=/usr/libexec/xdg-desktop-portal
fi

WORK=$(mktemp -d)
PORTAL_PID=""
STUB_PIDS=""
cleanup() {
  [ -n "$PORTAL_PID" ] && kill "$PORTAL_PID" 2>/dev/null || true
  for pid in $STUB_PIDS; do kill "$pid" 2>/dev/null || true; done
  pkill -x stub-backend 2>/dev/null || true
}
trap cleanup EXIT

"$GO" build -o "$WORK/stub-backend" ./internal/portal/testdata/stub-backend/

mkdir -p "$WORK/portals" "$WORK/config"
export XDG_DESKTOP_PORTAL_DIR="$WORK/portals"
export XDG_CURRENT_DESKTOP=wingtiptest
export XDG_CONFIG_HOME="$WORK/config"

run_scenario() {
  local mode=$1
  echo "=== scenario: $mode"
  rm -f "$WORK/stub.log" "$WORK/crash.marker"
  # the .portal file must TELL THE TRUTH about what the stub exports:
  # declaring an interface the backend does not implement makes the
  # core export a frontend whose backend calls fail — a real 1.21
  # core segfaults on that path (CI caught it; the older local core
  # only logged). nosc = a genuinely RemoteDesktop-only portal.
  INTERFACES="org.freedesktop.impl.portal.RemoteDesktop;"
  if [ "$mode" != nosc ]; then
    INTERFACES="org.freedesktop.impl.portal.RemoteDesktop;org.freedesktop.impl.portal.ScreenCast;"
  fi
  cat > "$WORK/portals/wingtiptest.portal" <<EOF
[portal]
Name=wingtiptest
DBusName=org.freedesktop.impl.portal.desktop.wingtiptest
Interfaces=$INTERFACES
UseIn=wingtiptest
EOF
  # the STUB reads WINGTIP_STUB_MODE/STATE from ITS environment — set
  # them before the stub process is ever started
  export WINGTIP_STUB_MODE="$mode"
  export WINGTIP_STUB_STATE="$WORK/crash.marker"

  # the stub: crash mode gets a babysitter that restarts it after the
  # mid-Start crash (a real backend is bus-activated and comes back)
  if [ "$mode" = crash ]; then
    (
      while [ ! -f "$WORK/crash.marker" ]; do
        "$WORK/stub-backend" "$WORK/stub.log" || true
        sleep 0.2
      done
      "$WORK/stub-backend" "$WORK/stub.log" &
      echo $! > "$WORK/stub.pid"
    ) &
  else
    "$WORK/stub-backend" "$WORK/stub.log" &
    echo $! > "$WORK/stub.pid"
  fi

  # corekill: kill the CORE the instant it forwards Start — the
  # client's pending call then fails with a transport error, exactly
  # the "Remote peer disconnected" real desktops produce
  if [ "$mode" = corekill ]; then
    (
      # the subshell forks before the portal exists — read the PID from
      # the file run_scenario writes after starting it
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
  for i in $(seq 1 100); do
    if gdbus wait --session --timeout 1 org.freedesktop.impl.portal.desktop.wingtiptest 2>/dev/null; then
      break
    fi
    sleep 0.2
  done
  "$PORTAL_BIN" >"$WORK/xdp.log" 2>&1 &
  PORTAL_PID=$!
  echo "$PORTAL_PID" > "$WORK/portal.pid"

  WINGTIP_TEST_REAL_PORTAL=1 WINGTIP_TEST_STUB_MODE="$mode" \
    "$GO" test -count=1 -timeout 120s -run TestRealPortalSession ./internal/portal/

  [ -n "$PORTAL_PID" ] && kill "$PORTAL_PID" 2>/dev/null || true
  [ -f "$WORK/stub.pid" ] && kill "$(cat "$WORK/stub.pid")" 2>/dev/null || true
  pkill -x stub-backend 2>/dev/null || true
  wait 2>/dev/null || true
  # the NEXT scenario's gdbus wait must not see THIS scenario's dying
  # stub still owning the bus name — the portal would bind its backend
  # proxy to a process that is about to vanish, and every frontend call
  # fails in milliseconds (exactly the "Remote peer disconnected" the
  # slow scenario caught). Wait until the name is REALLY gone.
  for i in $(seq 1 100); do
    if ! gdbus call --session --dest org.freedesktop.DBus \
        --method org.freedesktop.DBus.GetNameOwner \
        org.freedesktop.impl.portal.desktop.wingtiptest >/dev/null 2>&1; then
      break
    fi
    sleep 0.05
  done
  rm -f "$WORK/portal.pid" "$WORK/stub.pid"
}

for m in $MODES; do
  run_scenario "$m"
done
echo "=== all scenarios passed"
