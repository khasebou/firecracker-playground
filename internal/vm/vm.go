// Package vm boots and tears down Firecracker microVMs on demand.
package vm

import (
	"errors"
	"net"
	"os/exec"
	"sync"
	"time"
)

// ErrNotFound is returned when a VM id does not exist in the registry.
var ErrNotFound = errors.New("vm not found")

// ErrContainerNotFound is returned when a container id does not exist on
// the given VM.
var ErrContainerNotFound = errors.New("container not found")

// ErrUnknownWorkload is returned when StartContainer is asked for a
// workload name with no matching catalog image.
var ErrUnknownWorkload = errors.New("unknown workload")

// ErrSnapshotNotFound is returned when a snapshot id does not exist.
var ErrSnapshotNotFound = errors.New("snapshot not found")

// VM is a running (or torn-down) microVM and the host-side resources it owns.
type VM struct {
	ID            string
	NetworkSlotID int    // networkd slot this VM's tap/netns lives in; see networkdclient.go
	Netns         string // network namespace Firecracker has to run inside to see its tap
	TapName       string
	HostIP        net.IP
	GuestIP       net.IP // same constant on every VM now; see internal/networkd's tapGuestIP
	ProxyIP       net.IP // unique per VM - what Info()/the reverse proxy actually dial
	SocketPath    string
	VsockPath     string // host-side UDS for Firecracker's vsock device; see vsock.go
	RootfsPath    string // always the shared template now, never a per-VM copy
	MemPath       string // per-VM memory-file copy, Restore-created VMs only; see snapshot.go
	LogPath       string
	BootMs        int64
	CreatedAt     time.Time

	slots *slotPool // workload drive-slot allocator; see workload.go

	containersMu sync.Mutex
	containers   map[string]int // container id -> workload drive slot index

	cmd    *exec.Cmd
	exited chan struct{}
}

// Info is the JSON-safe view of a VM returned by the HTTP API.
type Info struct {
	ID     string `json:"id"`
	IP     string `json:"ip"`
	BootMs int64  `json:"boot_ms"`
}

func (v *VM) Info() Info {
	return Info{
		ID:     v.ID,
		IP:     v.ProxyIP.String(),
		BootMs: v.BootMs,
	}
}
