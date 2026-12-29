// Package celldproto defines the wire constants shared between the host
// orchestrator (internal/vm) and the guest agent (guest/celld), so the two
// sides of the vsock control channel can't silently drift apart.
package celldproto

// VsockPort is the AF_VSOCK port celld listens on inside the guest. Fixed
// and the same for every VM: each VM gets its own Firecracker vsock device
// (and therefore its own host-side UDS), so there's no need for per-VM port
// allocation the way there is for the tap-network /30s.
const VsockPort uint32 = 5252

// GuestCID is the context ID Firecracker assigns to each VM's vsock device
// (PUT /vsock {guest_cid: ...}). CIDs 0-2 are reserved by the vsock spec
// (0/1 unused, 2 is always the host), so 3 is the first usable value. Every
// VM can reuse the same CID: Firecracker's vsock device is a userspace
// implementation multiplexed over a per-VM UDS file, not a shared host
// AF_VSOCK namespace, so CIDs don't need to be unique host-wide the way
// real AF_VSOCK addresses would.
const GuestCID uint32 = 3

// HealthPath is polled by the host after boot to confirm celld is up and
// serving over vsock, mirroring the guest's old /healthz IP endpoint.
const HealthPath = "/healthz"

// ContainerSpec describes a cell (celld's term for a sandboxed workload
// container) to start. Device is a guest device path (e.g. "/dev/vdb") -
// the host computes this from the workload drive slot it PATCHed (see
// devicePathForSlot in internal/vm), celld just mounts whatever path it's
// given. There's no network/port field: cells share celld's own network
// namespace and the VM's single guest IP (see guest/celld/ocibundle.go) -
// a workload's listening port is just whatever it binds, same as it would
// be for any process on that IP.
type ContainerSpec struct {
	ID             string   `json:"id,omitempty"`
	Device         string   `json:"device"`
	Cmd            []string `json:"cmd"`
	Env            []string `json:"env,omitempty"`
	MemoryMaxBytes int64    `json:"memory_max_bytes,omitempty"`
	PidsMax        int64    `json:"pids_max,omitempty"`
}

// ContainerInfo is celld's response describing a started cell.
type ContainerInfo struct {
	ID  string `json:"id"`
	Pid int    `json:"pid"`
}
