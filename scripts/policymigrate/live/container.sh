#!/usr/bin/env bash
# container.sh: run live.sh in a throwaway podman container (the pinned golang image, --init), as a non-root user, on a copy of the
# repository. Usage: container.sh SCRATCH_DIR. The copy and the receipt are left in SCRATCH_DIR (SCRATCH_DIR/src,
# SCRATCH_DIR/receipt.md); nothing in the container touches a real host, port or mash configuration.
set -eu
S=${1:?usage: container.sh SCRATCH_DIR}
REPO=$(cd "$(dirname "$0")/../../.." && pwd)
IMAGE=docker.io/library/golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a
NAME=policymigrate-live-$$
mkdir -p "$S/src"
cp -a "$REPO/." "$S/src"
# Paths inside the container, passed in so the inner script holds no path of its own.
OUT=/out
SRC_RO=/src
WORK=${WORK:-/home/t/src} # inside the container; the user t is made by inner.sh, so its home is /home/t unless set
RECEIPT_IN=$OUT/receipt.md
cat >"$S/inner.sh" <<'INNER'
apt-get update >/dev/null 2>&1; apt-get install -y iproute2 >/dev/null 2>&1
useradd -m t
cp -a "$SRC_RO" "$WORK" && chown -R t "$WORK"
su t -c 'cd "$WORK" && RECEIPT="$RECEIPT_IN" SRC="$WORK" bash scripts/policymigrate/live/live.sh'
INNER
chmod 777 "$S"
podman run --init --rm --name "$NAME" -e IMAGE="$IMAGE" -e SRC_RO="$SRC_RO" -e WORK="$WORK" -e RECEIPT_IN="$RECEIPT_IN" \
	-v "$S:$OUT" -v "$S/src:$SRC_RO:ro" "$IMAGE" bash "$OUT/inner.sh"
