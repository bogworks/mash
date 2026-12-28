#!/usr/bin/env bash
# run.sh: the end-to-end tests of the 0.6.0 policy addendum (contracts/0.6.0-security-policy-e2e-addendum.md).
# Every Go file that runs them carries the build tag e2e (run_sh_test.go, which checks this script with stubs, does
# not): CI vets them on every change and runs them nightly on main only (.github/workflows/nightly.yml, ADR 0326).
#
#   run.sh build BINDIR   build mash, mashctl, mashctl-policy (mashctl built with -tags policy, turned on by
#                         MASH_FEATURES=policy), policymigrate, nats-server, nats and the test binary into BINDIR
#                         (needs go and network access; do this on a build host, then copy BINDIR to mash-a)
#   run.sh run            copy the binaries in $E2E_BIN into a new folder in $E2E_WORK, run the tests with those copies and
#                         write the receipt, which names their digests: the eight of the addendum, and
#                         the extra TestExtraApplyKilledMidRun, TestE2EApplyStaleListing, TestE2ECreateUnderPolicy (create under a policy, AT-003;
#                         E2E_CREATE_450=1 also grows the account to 450 endpoints),
#                         TestE2EDeleteUnderPolicy (delete under a policy, AT-020 and the delete half of AT-003) and
#                         TestE2EReissueUnderPolicy (reissue under a policy, the last sentence of AT-018 and AT-012)
#   run.sh all            build into $E2E_BIN, then run (one host, for container runs)
#
# Settings (environment; every one has a default; a relative path is taken from the folder run.sh is started in):
#   E2E_BIN            directory with the binaries (default $E2E_WORK/bin)
#   E2E_WORK           where each deployment keeps its files (default $HOME/policye2e-STAMP; new directories only)
#   E2E_RECEIPT        the receipt file (default $E2E_WORK/receipt.md); emptied only when the tests are about to start
#   E2E_ENDPOINT_SSH   user@host of the endpoint host (mash-b, e.g. randyb@10.77.0.2); empty runs the endpoints on this
#                      host, which is the one-host mode used in containers
#   E2E_ENDPOINT_PATH  PATH for commands on the endpoint host (default /usr/local/bin:/usr/bin:/bin)
#   E2E_ENDPOINT_DIR   a directory on the endpoint host the run may fill (default: one host, $E2E_WORK/endpoint-host; with
#                      E2E_ENDPOINT_SSH, $HOME of the endpoint host, asked over ssh, plus /policye2e-endpoint-STAMP)
#   E2E_SETUP_SCRIPT   scripts/mash-local-nats-setup.sh (default: the one next to this tree)
#   E2E_GO_BIN         a directory holding go, put on PATH when go is not already there (default /usr/local/go/bin);
#                      build, all, and run without a prebuilt $E2E_BIN/policye2e.test need go, else run.sh exits 2
#   E2E_OLD_BIN        the directory holding the released v0.6.6 mash and mashctl, of which the run makes its own copies;
#                      nothing else in it is used; the AT-008 upgrade test
#                      (TestE2EUpgradeFromRelease) FAILS a full run (E2E_RUN empty
#                      or selecting it) when it is empty, and skips only when E2E_RUN selects other tests
#   E2E_OLD_VERSION    the version the released build reports in `mash version` (default v0.6.6); the old build must
#                      report it and the build under test must not
#   E2E_RUN            a go test -run pattern, to run some tests only (default: all); one with both '|' and '/' is refused
#   E2E_TIMEOUT        the time limit of the tests, a go test -timeout value (default 75m, and 4h with E2E_CREATE_450=1)
#   E2E_COMMIT         the commit under test (default: git rev-parse HEAD of this tree)
#
# On the VMs (the Debian nats-server.service on 4222 is left alone; the setup script picks a free port):
#   mash-a (10.77.0.1) runs NATS and the test driver; mash-b (10.77.0.2) runs the endpoints, reaching NATS through an ssh
#   reverse tunnel opened from mash-a. mash-a needs passwordless ssh to mash-b.
#     on a host with go and network:  scripts/policye2e/run.sh build /tmp/e2e-bin   (then copy it, and this tree, to mash-a)
#     on mash-a:  E2E_BIN=/tmp/e2e-bin E2E_ENDPOINT_SSH=randyb@10.77.0.2 scripts/policye2e/run.sh run
# The receipt records every command and its output, seeds and JWTs scrubbed. The exit code is nonzero if any test fails.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
SRC=$(cd "$HERE/../.." && pwd)
MODE=${1:-}
# build changes to $SRC, so relative paths are made absolute first; a leading ./ goes, since fresh compares two of them.
# With E2E_ENDPOINT_SSH the endpoint directory is on another host, so it stays as given.
for v in E2E_BIN E2E_WORK E2E_RECEIPT E2E_OLD_BIN E2E_SETUP_SCRIPT E2E_GO_BIN E2E_ENDPOINT_DIR; do
	if [ "$v" = E2E_ENDPOINT_DIR ] && [ -n "${E2E_ENDPOINT_SSH:-}" ]; then continue; fi
	p=${!v:-}
	case $p in ''|/*) continue ;; esac
	while [[ $p == ./* ]]; do
		p=${p#./}
		while [[ $p == /* ]]; do p=${p#/}; done
	done
	export "$v=$PWD${p:+/$p}" # nothing left (./): the folder itself
done
if ! command -v go >/dev/null 2>&1; then export PATH=${E2E_GO_BIN:-/usr/local/go/bin}:$PATH; fi

# need_go: exit 2 when go is not found (the modes that build or compile need it).
need_go() {
	if ! command -v go >/dev/null 2>&1; then
		echo "run.sh: go not found: put it on PATH or set E2E_GO_BIN to its directory" >&2
		exit 2
	fi
}

# check_filter: exit 2 when E2E_RUN cannot be used, before anything is built or emptied.
check_filter() {
	case ${E2E_RUN:-} in
	# E2E_RUN goes into the receipt and a result line: one line, or a value could forge a PASS: line
	*$'\n'*|*$'\r'*) echo "run.sh: E2E_RUN must be one line" >&2; exit 2 ;;
	# the check that a subtest ran counts the '/' of one test name, so it cannot judge a choice of several
	*'|'*/*|*/*'|'*) echo "run.sh: E2E_RUN=$E2E_RUN has both '|' and '/': run each subtest pattern on its own" >&2; exit 2 ;;
	esac
}

# digests BINDIR: one "binary sha256:" line for each file the run executes, all of them in BINDIR, in the form
# scripts/releasecheck/scenarioreport reads. Prints nothing and fails unless every file can be hashed.
digests() {
	local n f d out=
	for n in policye2e.test mash mashctl mashctl-policy nats-server nats policymigrate; do
		f=$1/$n
		# -x too: the tests find these on PATH, which would pass over a file that cannot be executed
		# shasum: for a host without GNU coreutils (macOS)
		if ! { [ -f "$f" ] && [ -x "$f" ] && d=$(sha256sum <"$f" 2>/dev/null || shasum -a 256 <"$f"); }; then
			echo "run.sh: no digest of $f: it must be a readable, executable file" >&2
			return 1
		fi
		out+="binary sha256: ${d%% *}  $n"$'\n'
	done
	printf '%s' "$out"
}

# fresh DIR [strict]: refuse (exit 2) a work directory that holds anything but the directory with the binaries: bin, or the
# first directory of E2E_BIN below it when E2E_BIN is inside it. With strict, DIR must be completely empty or absent.
fresh() {
	local keep=bin rel
	case ${E2E_BIN:-} in "$1"/*) rel=${E2E_BIN#"$1"/}; keep=${rel%%/*} ;; esac
	if [ "${2:-}" = strict ]; then keep=; fi
	if [ -n "$(find "$1" -mindepth 1 -maxdepth 1 ! -name "${keep:-.}" 2>/dev/null)" ]; then
		echo "run.sh: $1 already holds files; give a new E2E_WORK" >&2
		exit 2
	fi
}

build() {
	local bin
	mkdir -p "$1" && bin=$(cd "$1" && pwd) || exit 1
	cd "$SRC" || exit 1
	GOBIN=$bin go install github.com/nats-io/natscli/nats@v0.5.2 &&
		go build -o "$bin/nats-server" github.com/nats-io/nats-server/v2 &&
		go build -o "$bin/mashctl" ./cmd/mashctl &&
		go build -tags policy -o "$bin/mashctl-policy" ./cmd/mashctl &&
		go build -o "$bin/mash" ./cmd/mash &&
		go build -o "$bin/policymigrate" ./scripts/policymigrate &&
		go test -c -tags e2e -o "$bin/policye2e.test" ./scripts/policye2e
}

run() {
	W=${E2E_WORK:-$HOME/policye2e-$(date +%s)}
	fresh "$W" # a new work directory only (a prebuilt $W/bin is allowed)
	local bin=${E2E_BIN:-$W/bin}
	export E2E_WORK=$W
	export E2E_OLD_BIN=${E2E_OLD_BIN:-}
	export E2E_RECEIPT=${E2E_RECEIPT:-$W/receipt.md}
	export E2E_SETUP_SCRIPT=${E2E_SETUP_SCRIPT:-$SRC/scripts/mash-local-nats-setup.sh}
	export E2E_COMMIT=${E2E_COMMIT:-$(git -C "$SRC" rev-parse HEAD 2>/dev/null || echo unknown)}
	mkdir -p "$W"
	chmod 700 "$W"
	unset MASH_ENDPOINT MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION
	# a receipt folder made here is private (0700); one that already exists keeps its mode
	(umask 077 && mkdir -p "$(dirname "$E2E_RECEIPT")") || return
	# the 450 endpoints of E2E_CREATE_450 take most of an hour more
	local limit=75m
	if [ "${E2E_CREATE_450:-}" = 1 ]; then limit=4h; fi
	limit=${E2E_TIMEOUT:-$limit}
	# the run hashes and executes its own copies, in a new folder, so a rebuild of $bin meanwhile changes nothing. A prebuilt
	# test binary in $bin is used; else one is compiled into the new folder, so that a later run never picks up a stale one.
	local copies n
	copies=$(mktemp -d "$W/run-bin.XXXXXX") || return
	for n in mash mashctl mashctl-policy nats-server nats policymigrate; do cp "$bin/$n" "$copies/$n" || return; done
	if [ -x "$bin/policye2e.test" ]; then
		cp "$bin/policye2e.test" "$copies/policye2e.test" || return
	else
		(cd "$SRC" && go test -c -tags e2e -o "$copies/policye2e.test" ./scripts/policye2e) || return
	fi
	export E2E_BIN=$copies # where the tests find them, and what they put first on PATH
	# of the released build only these two: the upgrade test puts the folder first on PATH, where a nats-server or nats in it
	# would hide the one the receipt names
	if [ -n "$E2E_OLD_BIN" ]; then
		local old
		old=$(mktemp -d "$W/run-old-bin.XXXXXX") && cp "$E2E_OLD_BIN/mash" "$E2E_OLD_BIN/mashctl" "$old" || return
		E2E_OLD_BIN=$old
	fi
	local rc sums
	sums=$(digests "$copies") || return
	# only now is an earlier receipt emptied: a run that cannot start leaves it as it was, or leaves none
	printf '%s\n' "$sums" >"$E2E_RECEIPT" || return
	# a filtered run says so in the receipt before the tests start, so that an interrupted run cannot look like a full one;
	# the scrub gate below reads the whole receipt, this line too
	if [ -n "${E2E_RUN:-}" ]; then printf 'PARTIAL RUN: E2E_RUN=%s, not the full suite\n' "$E2E_RUN" >>"$E2E_RECEIPT" || return; fi
	echo >>"$E2E_RECEIPT" || return
	"$copies/policye2e.test" -test.v -test.timeout "$limit" ${E2E_RUN:+-test.run "$E2E_RUN"} 2>&1 | tee "$W/test.log"
	rc=${PIPESTATUS[0]}
	# the receipt must hold no seed and no JWT
	if grep -Eq 'S[OANUCX][A-Z2-7]{20,}|eyJ[A-Za-z0-9_.=-]{20,}' "$E2E_RECEIPT"; then
		echo "FAIL: the receipt holds a seed or a JWT" >&2
		rc=1
	fi
	echo "receipt: $E2E_RECEIPT"
	grep -E '^(PASS|FAIL|SKIP)( \(extra\))?:' "$E2E_RECEIPT" || true
	# a filtered run that selected no test is a failure, not a pass; a filtered run that passed says it is partial
	if [ -n "${E2E_RUN:-}" ] && [ "$rc" = 0 ] && ! grep -Eq '^(PASS|FAIL|SKIP)( \(extra\))?:' "$E2E_RECEIPT"; then
		echo "run.sh: E2E_RUN=$E2E_RUN selected no test" >&2
		rc=1
	fi
	# E2E_RUN with a '/' names subtests: the parent running is not enough, a "=== RUN" line must reach that depth
	if [ -n "${E2E_RUN:-}" ] && [ "$rc" = 0 ] && [[ "$E2E_RUN" == */* ]]; then
		slashes=${E2E_RUN//[^\/]/}
		if ! awk -v n="${#slashes}" '/^=== RUN   / { s = $0; sub(/^=== RUN   /, "", s); if (gsub(/\//, "/", s) >= n) f = 1 } END { exit !f }' "$W/test.log"; then
			echo "run.sh: E2E_RUN=$E2E_RUN selected no test" >&2
			rc=1
		fi
	fi
	if [ "$rc" != 0 ]; then
		echo "RESULT: FAIL (exit $rc)"
	elif [ -n "${E2E_RUN:-}" ]; then
		echo "RESULT: PASS (partial run: E2E_RUN=$E2E_RUN, not the full suite)"
	else
		echo "RESULT: PASS"
	fi
	return "$rc"
}

case $MODE in
build) need_go; build "${2:?usage: run.sh build BINDIR}" ;;
run)
	check_filter
	if [ ! -x "${E2E_BIN:-${E2E_WORK:-.}/bin}/policye2e.test" ]; then need_go; fi
	run
	;;
all)
	check_filter
	W=${E2E_WORK:-$HOME/policye2e-$(date +%s)}
	export E2E_WORK=$W E2E_BIN=${E2E_BIN:-$W/bin}
	need_go
	# before the build, so nothing earlier is overwritten: the work directory and a given E2E_BIN must be empty or absent
	fresh "$W" strict
	if [ -n "$(find "$E2E_BIN" -mindepth 0 -maxdepth 1 ! -type d 2>/dev/null)" ] || [ -n "$(find "$E2E_BIN" -mindepth 1 -maxdepth 1 2>/dev/null)" ]; then
		echo "run.sh: $E2E_BIN already holds files; give a new or empty E2E_BIN" >&2
		exit 2
	fi
	build "$E2E_BIN" || { echo "build failed" >&2; exit 1; }
	run
	;;
*)
	echo "usage: run.sh build BINDIR | run | all" >&2
	exit 2
	;;
esac
