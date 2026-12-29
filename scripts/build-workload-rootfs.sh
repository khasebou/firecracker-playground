#!/usr/bin/env bash
# Builds workload-facing images: the empty placeholder every unused
# workload drive slot points at, and the sample "echo" workload rootfs
# (the old guest/echo server, now something vmdaemon starts on demand rather
# than the one fixed thing the VM runs).
#
# Separate from build-rootfs.sh because these aren't part of what boots the
# VM - they're catalog images vmdaemon mounts read-only into a container's
# pivot_root once a workload is started.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ASSETS_DIR="$ROOT_DIR/assets"
WORKLOADS_DIR="$ASSETS_DIR/workloads"
EMPTY_IMG="$ASSETS_DIR/workload-empty.ext4"
EMPTY_SIZE_MB=1
ECHO_IMG="$WORKLOADS_DIR/echo.ext4"
ECHO_SIZE_MB=16

if [ "$(id -u)" -ne 0 ]; then
  echo "error: build-workload-rootfs.sh needs root (loopback mount). Re-run with sudo." >&2
  exit 1
fi

mkdir -p "$WORKLOADS_DIR"

echo "Building ${EMPTY_SIZE_MB}MB empty placeholder image at $EMPTY_IMG..." >&2
rm -f "$EMPTY_IMG"
dd if=/dev/zero of="$EMPTY_IMG" bs=1M count="$EMPTY_SIZE_MB" status=none
mkfs.ext4 -q -F -O ^has_journal -L workload-empty "$EMPTY_IMG"

echo "Building echo workload binary..." >&2
build_dir="$(mktemp -d)"
trap 'rm -rf "$build_dir"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 /usr/local/go/bin/go build -ldflags="-s -w" -o "$build_dir/echo" "$ROOT_DIR/guest/echo"

echo "Creating ${ECHO_SIZE_MB}MB ext4 image at $ECHO_IMG..." >&2
rm -f "$ECHO_IMG"
dd if=/dev/zero of="$ECHO_IMG" bs=1M count="$ECHO_SIZE_MB" status=none
mkfs.ext4 -q -F -O ^has_journal -L workload-echo "$ECHO_IMG"

mnt="$(mktemp -d)"
trap 'umount "$mnt" 2>/dev/null || true; rmdir "$mnt" 2>/dev/null || true; rm -rf "$build_dir"' EXIT
mount -o loop "$ECHO_IMG" "$mnt"
mkdir -p "$mnt"/{proc,sys,dev,bin}
install -m 0755 "$build_dir/echo" "$mnt/bin/echo"
umount "$mnt"
rmdir "$mnt"

echo "Workload images written: $EMPTY_IMG, $ECHO_IMG" >&2
