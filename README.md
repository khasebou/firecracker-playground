# firecracker-playground

A small Go orchestrator for experimenting with [Firecracker](https://firecracker-microvm.github.io/) microVMs. It boots VMs, runs sandboxed workloads inside them, and snapshots and restores them.

It is a learning project, **not** something to run untrusted code on.

## Layout

| Path | What it is |
| --- | --- |
| `cmd/orchestrator` | HTTP API for VMs, containers and snapshots |
| `cmd/networkd` | Daemon that keeps a pool of network namespaces, one per VM |
| `internal/vm` | Firecracker API client, VM lifecycle, vsock, snapshots |
| `internal/networkd` | Tap, veth and firewall setup |
| `guest/init` | A tiny first process for the guest |
| `guest/vmdaemon` | Guest agent: a vsock API that runs containers with [crun](https://github.com/containers/crun) |
| `guest/echo` | Sample workload |

## Requirements

* An x86_64 Linux host with `/dev/kvm`
* `firecracker` installed at `/usr/local/bin/firecracker`
* Go, `ip`, `iptables`, `curl` and `mkfs.ext4`

## Build and run

```sh
./scripts/fetch-kernel.sh
./scripts/fetch-crun.sh
sudo env "PATH=$PATH" ./scripts/build-rootfs.sh
sudo env "PATH=$PATH" ./scripts/build-workload-rootfs.sh

go build -o bin/networkd ./cmd/networkd
go build -o bin/orchestrator ./cmd/orchestrator

sudo ./bin/networkd &
sudo ./bin/orchestrator
```

## Try it

Use the IDs that each call returns.

```sh
curl -X POST localhost:8080/vms
curl -X POST localhost:8080/vms/VM_ID/containers -d '{"workload":"echo","cmd":["/bin/echo"]}'
curl -X POST localhost:8080/vms/VM_ID/proxy/8080/echo -d hello
curl -X POST localhost:8080/vms/VM_ID/snapshot
curl -X POST localhost:8080/snapshots/SNAPSHOT_ID/restore
curl -X DELETE localhost:8080/vms/VM_ID
```

## Limitations

* The API has no authentication and runs as root. It listens on localhost only; keep it that way.
* Firecracker runs directly, without the [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md).
* Guests can answer connections from the host but cannot open any, so they have no internet access.
