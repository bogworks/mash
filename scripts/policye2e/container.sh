#!/usr/bin/env bash
# container.sh: run the end-to-end tests once in a throwaway podman container (golang:1.27, --init), as a non-root user,
# on a copy of the repository, in the one-host mode. Usage: container.sh SCRATCH_DIR. The copy, the receipt
# (SCRATCH_DIR/receipt.md) and the container id (SCRATCH_DIR/cid) are left in SCRATCH_DIR; nothing in the container
# touches a real host, port or mash configuration.
set -eu
S=${1:?usage: container.sh SCRATCH_DIR}
REPO=$(cd "$(dirname "$0")/../.." && pwd)
IMAGE=docker.io/library/golang:1.27
NAME=policye2e-$$
mkdir -p "$S/src"
cp -a "$REPO/." "$S/src"
OUT=/out
SRC_RO=/src
WORK=${WORK:-/home/t/src}
cat >"$S/inner.sh" <<'INNER'
apt-get update >/dev/null 2>&1; apt-get install -y iproute2 openssl >/dev/null 2>&1
useradd -m t
cp -a "$SRC_RO" "$WORK" && chown -R t "$WORK"
su t -c 'cd "$WORK" && E2E_RECEIPT=/out/receipt.md E2E_WORK=/home/t/e2e bash scripts/policye2e/run.sh all'
INNER
chmod 777 "$S"
podman run --init -d --name "$NAME" --cidfile "$S/cid" -e SRC_RO="$SRC_RO" -e WORK="$WORK" \
	-v "$S:$OUT" -v "$S/src:$SRC_RO:ro" "$IMAGE" bash "$OUT/inner.sh"
rc=$(podman wait "$NAME")
podman logs "$NAME" >"$S/container.log" 2>&1 || true
podman rm "$(cat "$S/cid")" >/dev/null
exit "$rc"
