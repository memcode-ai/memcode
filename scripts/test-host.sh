#!/bin/sh
# Run memcode's test suite on the HOST, where memcode's OS sandbox can start,
# so sandbox integration tests execute instead of being environment-blocked.
#
#   scripts/test-host.sh                  # go test ./... (any go test args work)
#   scripts/test-host.sh -race ./...
#   MEMCODE_TEST_REQUIRE_SANDBOX=1 scripts/test-host.sh   # an unavailable sandbox FAILS
#
# Inside memcode, run it with bash outside_sandbox: true (the user approves;
# the authorization judge is told the run leaves the sandbox). An approved
# outside run executes directly, not inside another sandbox. Under memcode's
# own sandbox (Seatbelt cannot nest) the same tests skip as
# ENVIRONMENT-BLOCKED, never as passes or failures.
set -eu
cd "$(dirname "$0")/.."
if [ -n "${MEMCODE_SANDBOX_ACTIVE:-}" ]; then
	echo "note: inside memcode's sandbox (MEMCODE_SANDBOX_ACTIVE=$MEMCODE_SANDBOX_ACTIVE); sandbox tests will be environment-blocked. Re-run with bash outside_sandbox: true." >&2
fi
[ $# -eq 0 ] && set -- ./...
go build -o "${TMPDIR:-/tmp}/memcode-testreport" ./tools/testreport
go test -json "$@" | "${TMPDIR:-/tmp}/memcode-testreport"
