#!/usr/bin/env bash
# run.sh: E2E-001 of contracts/interactive-mail-mode.md (and the AT-001 check) on this host: builds mash, mashctl, mash-mail,
# nats-server and nats into a new E2E_BIN, then runs the test. Never run in CI: the Go file carries the build tag e2e.
# For a throwaway container use container.sh. Settings: E2E_WORK (new or absent folder, default $HOME/mailmodee2e-STAMP),
# E2E_BIN (default $E2E_WORK/bin), E2E_RECEIPT (default $E2E_WORK/receipt.md), E2E_GO_BIN (a directory holding go).
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
SRC=$(cd "$HERE/../.." && pwd)
if ! command -v go >/dev/null 2>&1; then export PATH=${E2E_GO_BIN:-/usr/local/go/bin}:$PATH; fi
command -v go >/dev/null 2>&1 || { echo "run.sh: go not found: put it on PATH or set E2E_GO_BIN" >&2; exit 2; }
W=${E2E_WORK:-$HOME/mailmodee2e-$(date +%s)}
if [ -n "$(find "$W" -mindepth 1 -maxdepth 1 2>/dev/null)" ]; then echo "run.sh: $W already holds files; give a new E2E_WORK" >&2; exit 2; fi
mkdir -p "$W" && chmod 700 "$W" || exit 1
BIN=${E2E_BIN:-$W/bin}
mkdir -p "$BIN"
if [ -n "$(find "$BIN" -mindepth 1 -maxdepth 1 2>/dev/null)" ]; then echo "run.sh: $BIN already holds files" >&2; exit 2; fi
BIN=$(cd "$BIN" && pwd)
cd "$SRC" || exit 1
GOBIN=$BIN go install github.com/nats-io/natscli/nats@v0.5.2 &&
	go build -o "$BIN/nats-server" github.com/nats-io/nats-server/v2 &&
	go build -o "$BIN/mashctl" ./cmd/mashctl &&
	go build -o "$BIN/mash" ./cmd/mash &&
	go build -o "$BIN/mash-mail" ./cmd/mash-mail || { echo "build failed" >&2; exit 1; }
export E2E_BIN=$BIN E2E_WORK=$W/run E2E_RECEIPT=${E2E_RECEIPT:-$W/receipt.md}
export E2E_SETUP_SCRIPT=${E2E_SETUP_SCRIPT:-$SRC/scripts/mash-local-nats-setup.sh}
export E2E_COMMIT=${E2E_COMMIT:-$(git -C "$SRC" rev-parse HEAD 2>/dev/null || echo unknown)}
unset MASH_ENDPOINT MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION
mkdir -p "$E2E_WORK" && chmod 700 "$E2E_WORK"
: >"$E2E_RECEIPT"
(set -o pipefail; go test -tags e2e -count=1 -v -timeout 10m -run 'TestE2E001' ./scripts/mailmodee2e 2>&1 | tee "$W/test.log")
rc=$?
if grep -Eq 'S[OANUCX][A-Z2-7]{20,}|eyJ[A-Za-z0-9_.=-]{20,}' "$E2E_RECEIPT"; then echo "FAIL: the receipt holds a seed or a JWT" >&2; rc=1; fi
echo "receipt: $E2E_RECEIPT"
if [ "$rc" = 0 ] && grep -q -- '--- PASS: TestE2E001' "$W/test.log"; then
	echo "RESULT: PASS"
else
	echo "RESULT: FAIL (exit $rc)"
	[ "$rc" != 0 ] || rc=1
fi
exit "$rc"
