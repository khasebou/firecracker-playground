#!/usr/bin/env bash
# Downloads a Firecracker-CI-built x86_64 vmlinux into ./assets.
#
# Firecracker's CI publishes prebuilt kernels (and disk images) to a public
# S3 bucket, bucketed by build date. We pick the *latest* build dir, then the
# "-no-acpi" 5.10 vmlinux: Firecracker guests have no ACPI tables to parse
# (no PCI/ACPI emulation in the MMIO-only device model), so a kernel compiled
# without ACPI support skips that probing entirely and boots a little faster
# than the default build.
set -euo pipefail

BUCKET="https://s3.amazonaws.com/spec.ccfc.min"
ARCH="x86_64"
ASSETS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/assets"
mkdir -p "$ASSETS_DIR"

echo "Discovering latest firecracker-ci build..." >&2
latest=$(curl -s "${BUCKET}/?prefix=firecracker-ci/&list-type=2&delimiter=/" \
  | grep -oP '(?<=<Prefix>)firecracker-ci/[0-9a-f-]+(?=/</Prefix>)' \
  | sort -V | tail -1)

if [ -z "$latest" ]; then
  echo "error: could not discover a firecracker-ci build directory" >&2
  exit 1
fi
echo "Using build: $latest" >&2

key="${latest}/${ARCH}/vmlinux-5.10.271-no-acpi"
url="${BUCKET}/${key}"

echo "Downloading ${url}" >&2
curl -fL "$url" -o "${ASSETS_DIR}/vmlinux.bin"
curl -fsL "${url}.config" -o "${ASSETS_DIR}/vmlinux.config" || true

echo "Kernel written to ${ASSETS_DIR}/vmlinux.bin ($(du -h "${ASSETS_DIR}/vmlinux.bin" | cut -f1))" >&2
