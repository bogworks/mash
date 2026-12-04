#!/usr/bin/env bash
# container.sh: run live.sh in a throwaway podman container (golang:1.27, --init), as a non-root user, on a copy of the
# repository. Usage: container.sh SCRATCH_DIR. The copy and the receipt are left in SCRATCH_DIR (SCRATCH_DIR/src,
# SCRATCH_DIR/receipt.md); nothing in the container touches a real host, port or mash configuration.
set -eu
S=${1:?usage: container.sh SCRATCH_DIR}
REPO=$(cd "$(dirname "$0")/../../.." && pwd)
IMAGE=docker.io/library/golang:1.27
NAME=policymigrate-live-$$
mkdir -p "$S/src"
cp -a "$REPO/." "$S/src"
cat >"$S/inner.sh" <<'INNER'
apt-get update >/dev/null 2>&1; apt-get install -y iproute2 >/dev/null 2>&1
useradd -m t
cp -a /src /home/t/src && chown -R t /home/t/src
su t -c 'cd /home/t/src && RECEIPT=/out/receipt.md SRC=/home/t/src bash scripts/policymigrate/live/live.sh'
INNER
chmod 777 "$S"
podman run --init --rm --name "$NAME" -e IMAGE="$IMAGE" -v "$S:/out" -v "$S/src:/src:ro" "$IMAGE" bash /out/inner.sh
