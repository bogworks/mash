#!/usr/bin/env bash
# container.sh: run the end-to-end tests once in a throwaway podman container (golang:1.27, --init), as a non-root user,
# on a copy of the repository, in the one-host mode. Usage: container.sh SCRATCH_DIR (a new or empty folder). The copy,
# the receipt (SCRATCH_DIR/out/receipt.md), the log and the container id (SCRATCH_DIR/cid) are left in SCRATCH_DIR;
# nothing in the container touches a real host, port or mash configuration. Settings: WORK (the copy's place in the
# container, default /home/t/src) and E2E_WORK_IN (the run's work folder in the container, default /home/t/e2e).
set -eu
S=${1:?usage: container.sh SCRATCH_DIR}
mkdir -p "$S"
S=$(cd "$S" && pwd)
if [ -n "$(ls -A "$S")" ]; then
	echo "container.sh: $S is not empty; give a new or empty folder" >&2
	exit 2
fi
chmod 700 "$S"
REPO=$(cd "$(dirname "$0")/../.." && pwd)
IMAGE=docker.io/library/golang:1.27
NAME=policye2e-$$
OUT=/out
SRC_RO=/src
CTL=/ctl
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
su t -c 'cd "$WORK" && E2E_RECEIPT=/out/receipt.md E2E_WORK="$E2E_WORK_IN" bash scripts/policye2e/run.sh all'
INNER
chmod 755 "$S" "$S/ctl"
chmod 1777 "$S/out"
cleanup() {
	if [ -s "$S/cid" ]; then podman rm -f "$(cat "$S/cid")" >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT
podman run --init -d --name "$NAME" --cidfile "$S/cid" -e SRC_RO="$SRC_RO" -e WORK="$WORK" -e E2E_WORK_IN="$E2E_WORK_IN" \
	-v "$S/out:$OUT" -v "$S/ctl:$CTL:ro" -v "$S/src:$SRC_RO:ro" "$IMAGE" bash "$CTL/inner.sh"
rc=0
rc=$(podman wait "$NAME") || rc=$?
podman logs "$NAME" >"$S/container.log" 2>&1 || true
exit "$rc"
