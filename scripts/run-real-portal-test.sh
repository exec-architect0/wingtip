#!/bin/bash
# Runs wingtip's portal client against the REAL xdg-desktop-portal core
# with a stub impl backend (instant, auto-approving responses — the
# worst case for the client's request-path prediction).
#
# Local usage (the sandbox's extracted portal needs LD_LIBRARY_PATH):
#   dbus-run-session -- env PORTAL_BIN=/tmp/xdp/ux/usr/libexec/xdg-desktop-portal \
#     LD_LIBRARY_PATH=... scripts/run-real-portal-test.sh
#
# CI usage (system-installed portal):
#   dbus-run-session -- scripts/run-real-portal-test.sh
set -euo pipefail
cd "$(dirname "$0")/.."

GO=${GO:-go}
WORK=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true' EXIT

# 1. build the stub impl backend
"$GO" build -o "$WORK/stub-backend" ./internal/portal/testdata/stub-backend/

# 2. portal backend config: our stub implements RemoteDesktop+ScreenCast
mkdir -p "$WORK/portals"
cat > "$WORK/portals/wingtiptest.portal" <<'EOF'
[portal]
Name=wingtiptest
DBusName=org.freedesktop.impl.portal.desktop.wingtiptest
Interfaces=org.freedesktop.impl.portal.RemoteDesktop;org.freedesktop.impl.portal.ScreenCast;
UseIn=wingtiptest
EOF
export XDG_DESKTOP_PORTAL_DIR="$WORK/portals"
export XDG_CURRENT_DESKTOP=wingtiptest
# isolate wingtip's restore-token file from the user's real config
export XDG_CONFIG_HOME="$WORK/config"
mkdir -p "$XDG_CONFIG_HOME"

# 3. start the stub backend, then the REAL xdg-desktop-portal. The
# portal resolves its backends AT STARTUP: if the stub has not claimed
# its bus name yet, the frontend is never exported and the test times
# out — so wait for the name deterministically, never with a sleep.
"$WORK/stub-backend" "$WORK/stub.log" &
STUB_NAME=org.freedesktop.impl.portal.desktop.wingtiptest
for i in $(seq 1 100); do
  if gdbus wait --session --timeout 1 "$STUB_NAME" 2>/dev/null; then
    break
  fi
  sleep 0.2
done
PORTAL_BIN=${PORTAL_BIN:-$(command -v xdg-desktop-portal || true)}
if [ -z "$PORTAL_BIN" ]; then
  PORTAL_BIN=/usr/libexec/xdg-desktop-portal
fi
"$PORTAL_BIN" >"$WORK/xdp.log" 2>&1 &

# 4. run the gated test (it polls for the portal to claim the bus name)
export WINGTIP_TEST_REAL_PORTAL=1
"$GO" test -count=1 -timeout 180s -v -run TestRealPortalSession ./internal/portal/
