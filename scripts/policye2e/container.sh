#!/usr/bin/env bash
# container.sh: run the end-to-end tests once in a throwaway podman container (the pinned golang image, --init), as a non-root user,
# on a copy of the repository, in the one-host mode. Usage: container.sh SCRATCH_DIR (a new or empty folder). The copy,
# the receipt (SCRATCH_DIR/out/receipt.md), the log and the container id (SCRATCH_DIR/cid) are left in SCRATCH_DIR;
# nothing in the container touches a real host, port or mash configuration. Settings: WORK (the copy's place in the
# container, default /home/t/src) E2E_WORK_IN (the run's work folder in the container, default /home/t/e2e), E2E_RUN (a test filter) and E2E_CREATE_450 (both passed on to run.sh).
# E2E_OLD_BIN: a folder with the released v0.6.4 linux binaries, named mash and mashctl, for the upgrade test. A full run
# (E2E_RUN empty) needs it; it is mounted read-only.
set -eu
S=${1:?usage: container.sh SCRATCH_DIR}
OLD=${E2E_OLD_BIN:-}
if [ -n "$OLD" ]; then
	OLD=$(cd "$OLD" 2>/dev/null && pwd) || { echo "container.sh: E2E_OLD_BIN=$E2E_OLD_BIN is not a folder that can be opened" >&2; exit 2; }
fi
if [ -z "${E2E_RUN:-}" ] && ! { [ -n "$OLD" ] && [ -x "$OLD/mash" ] && [ -x "$OLD/mashctl" ]; }; then
	echo "container.sh: a full run needs E2E_OLD_BIN, a folder with the released v0.6.4 linux binaries as executable files mash and mashctl; or set E2E_RUN to run other tests" >&2
	exit 2
fi
mkdir -p "$S"
S=$(cd "$S" && pwd)
if [ -n "$(ls -A "$S")" ]; then
	echo "container.sh: $S is not empty; give a new or empty folder" >&2
	exit 2
fi
chmod 700 "$S"
REPO=$(cd "$(dirname "$0")/../.." && pwd)
# E2E_GO_IMAGE: the golang image the container runs (default is the pinned one below).
IMAGE=${E2E_GO_IMAGE:-docker.io/library/golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a}
# E2E_DEADLINE: overall limit for the container run, pull and start included (a timeout(1) duration); keep it above the tests'
# go timeout in run.sh (40m, or 4h with E2E_CREATE_450=1).
if [ "${E2E_CREATE_450:-}" = 1 ]; then DEFAULT_DEADLINE=250m; else DEFAULT_DEADLINE=50m; fi
DEADLINE=${E2E_DEADLINE:-$DEFAULT_DEADLINE}
NAME=policye2e-$$
OUT=/out
SRC_RO=/src
CTL=/ctl
OLD_RO=/old-bin
WORK=${WORK:-/home/t/src}
E2E_WORK_IN=${E2E_WORK_IN:-/home/t/e2e}
mkdir "$S/src" "$S/ctl" "$S/out"
cp -a "$REPO/." "$S/src"
# The script the container runs as root is in ctl, which only this user can write; the container's user writes only out.
cat >"$S/ctl/inner.sh" <<'INNER'
set -eu
apt-get update >/dev/null
apt-get install -y iproute2 openssl >/dev/null
useradd -m t
cp -a "$SRC_RO" "$WORK" && chown -R t "$WORK"
# a copy too, in a new folder: the user t may not be able to read the mounted one. Only these two: the upgrade test puts the
# folder first on PATH, where a nats-server or nats would hide the one the receipt names.
if [ -n "$E2E_OLD_BIN" ]; then
	old=$(mktemp -d)
	cp "$E2E_OLD_BIN/mash" "$E2E_OLD_BIN/mashctl" "$old"
	chown -R t "$old"
	export E2E_OLD_BIN=$old
fi
su t -c 'cd "$WORK" && E2E_RECEIPT=/out/receipt.md E2E_WORK="$E2E_WORK_IN" E2E_RUN="${E2E_RUN:-}" E2E_CREATE_450="${E2E_CREATE_450:-}" bash scripts/policye2e/run.sh all'
INNER
# $S stays 700 (set above): the bind mounts are resolved by podman as this user, so the container's user needs no access
# to $S itself. ctl and src (and old-bin) are read-only mounts. out is 1777 because the container user "t" is created inside the
# container with a uid not known here, and the rootless uid mapping (--userns=keep-id) was not verified; out holds
# only the receipt.
chmod 755 "$S/ctl"
chmod 1777 "$S/out"
# NAME is unique to this run: remove by the recorded cid, or by NAME when the cid file is empty (the container may exist
# although podman did not get to write it, e.g. an interrupted start).
cleanup() {
	if [ -s "$S/cid" ]; then podman rm -f "$(cat "$S/cid")" >/dev/null 2>&1 || true
	else podman rm -f "$NAME" >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT
# One attached command under the deadline, so a hung image pull or container start is covered too; on expiry timeout
# gives 124 and the trap's cleanup still removes the container.
rc=0
timeout "$DEADLINE" podman run --init --name "$NAME" --cidfile "$S/cid" -e SRC_RO="$SRC_RO" -e WORK="$WORK" -e E2E_WORK_IN="$E2E_WORK_IN" -e E2E_RUN="${E2E_RUN:-}" -e E2E_CREATE_450="${E2E_CREATE_450:-}" \
	-e E2E_OLD_BIN="${OLD:+$OLD_RO}" ${OLD:+-v "$OLD:$OLD_RO:ro"} \
	-v "$S/out:$OUT" -v "$S/ctl:$CTL:ro" -v "$S/src:$SRC_RO:ro" "$IMAGE" bash "$CTL/inner.sh" >"$S/container.log" 2>&1 || rc=$?
if [ "$rc" = 124 ]; then
	echo "container.sh: the run did not finish within E2E_DEADLINE ($DEADLINE); the container is removed" >&2
fi
exit "$rc"
