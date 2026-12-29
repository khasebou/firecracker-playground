#!/usr/bin/env bash
# Downloads a static crun binary into ./assets, the OCI runtime vmdaemon
# shells out to for sandboxing containers (namespaces, cgroups,
# pivot_root, seccomp) rather than hand-rolling any of that in Go.
#
# Uses the "-disable-systemd" release asset specifically: the default
# build dynamically links against libsystemd for cgroup-notify
# integration, which doesn't exist (and shouldn't need to) in this
# minimal, no-systemd guest rootfs. The disable-systemd build is fully
# static instead - confirmed with `file`/`ldd` before relying on it.
set -euo pipefail

ASSETS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/assets"
mkdir -p "$ASSETS_DIR"

echo "Discovering latest crun release..." >&2
tag=$(curl -s https://api.github.com/repos/containers/crun/releases/latest \
  | grep -oP '(?<="tag_name": ")[^"]+')
if [ -z "$tag" ]; then
  echo "error: could not discover latest crun release tag" >&2
  exit 1
fi
echo "Using crun $tag" >&2

url="https://github.com/containers/crun/releases/download/${tag}/crun-${tag}-linux-amd64-disable-systemd"
echo "Downloading ${url}" >&2
curl -fL "$url" -o "${ASSETS_DIR}/crun"
chmod +x "${ASSETS_DIR}/crun"

echo "crun written to ${ASSETS_DIR}/crun ($("${ASSETS_DIR}/crun" --version | head -1))" >&2
