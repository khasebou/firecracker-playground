#!/usr/bin/env bash
# Builds a minimal ext4 rootfs for the guest microVM.
#
# Contents: /init (tiny PID 1, see guest/init), /bin/vmdaemon (the root
# container agent, see guest/vmdaemon), and /bin/crun (the OCI runtime vmdaemon
# shells out to for sandboxing - see scripts/fetch-crun.sh). No shell, no
# libc beyond what's statically linked into these three binaries, no
# package manager. /proc, /sys, /dev and /run exist only as empty
# mountpoints: /proc and /sys get mounted by our init at boot, /dev is
# auto-populated by the kernel's devtmpfs (CONFIG_DEVTMPFS_MOUNT=y) as it
# switches from the initial ramfs root to this image, and /run gets a
# tmpfs mounted by vmdaemon itself (bundle/crun state - see
# guest/vmdaemon/server.go's mountRuntimeDirs). Workload rootfs images (e.g.
# the old echo server) are built separately by build-workload-rootfs.sh.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ASSETS_DIR="$ROOT_DIR/assets"
IMG="$ASSETS_DIR/rootfs.ext4"
SIZE_MB=32
CRUN_BIN="$ASSETS_DIR/crun"

if [ "$(id -u)" -ne 0 ]; then
  echo "error: build-rootfs.sh needs root (loopback mount). Re-run with sudo." >&2
  exit 1
fi

if [ ! -x "$CRUN_BIN" ]; then
  echo "error: $CRUN_BIN missing - run scripts/fetch-crun.sh first." >&2
  exit 1
fi

mkdir -p "$ASSETS_DIR"

echo "Building guest binaries..." >&2
build_dir="$(mktemp -d)"
trap 'rm -rf "$build_dir"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o "$build_dir/vmdaemon" "$ROOT_DIR/guest/vmdaemon"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o "$build_dir/init" "$ROOT_DIR/guest/init"

echo "Creating ${SIZE_MB}MB ext4 image at $IMG..." >&2
rm -f "$IMG"
dd if=/dev/zero of="$IMG" bs=1M count="$SIZE_MB" status=none
mkfs.ext4 -q -F -O ^has_journal -L rootfs "$IMG"

mnt="$(mktemp -d)"
trap 'umount "$mnt" 2>/dev/null || true; rmdir "$mnt" 2>/dev/null || true; rm -rf "$build_dir"' EXIT
mount -o loop "$IMG" "$mnt"

mkdir -p "$mnt"/{proc,sys,dev,bin,run}
install -m 0755 "$build_dir/init" "$mnt/init"
install -m 0755 "$build_dir/vmdaemon" "$mnt/bin/vmdaemon"
install -m 0755 "$CRUN_BIN" "$mnt/bin/crun"

umount "$mnt"
rmdir "$mnt"

echo "Rootfs written to $IMG ($(du -h "$IMG" | cut -f1) allocated, $(du -sh --apparent-size "$IMG" | cut -f1) sparse)" >&2
