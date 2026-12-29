package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

// newUnixHTTPClient talks to the Firecracker API over its control socket.
func newUnixHTTPClient(socketPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", socketPath)
			},
		},
	}
}

func putJSON(ctx context.Context, client *http.Client, path string, body any) error {
	return doJSON(ctx, client, http.MethodPut, path, body)
}

// patchJSON is putJSON's PATCH sibling - Firecracker uses PATCH for
// updating a handful of fields on an already-configured device (the one
// that matters here: PATCH /drives/{id} {path_on_host: ...} swaps a
// drive's backing file live, Firecracker's documented "removable media"
// pattern, since full block-device hot-plug isn't supported).
func patchJSON(ctx context.Context, client *http.Client, path string, body any) error {
	return doJSON(ctx, client, http.MethodPatch, path, body)
}

func doJSON(ctx context.Context, client *http.Client, method, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("build request %s: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s %s: status %d: %s", method, path, resp.StatusCode, bytes.TrimSpace(data))
	}
	return nil
}

// waitForSocket polls until Firecracker has created its API socket file.
func waitForSocket(ctx context.Context, path string) error {
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func bootArgs(guestIP, hostIP net.IP) string {
	// pci=off: Firecracker exposes no PCI bus, only MMIO virtio devices -
	// skip the probe entirely. 8250.nr_uarts=0 and i8042.noaux/nomux skip
	// probing serial UARTs and the PS/2 controller that don't exist here
	// either. reboot=k panic=1 make the guest reboot/halt instantly on
	// panic instead of waiting, useful since there's no one to look at a
	// crashed microVM's console. Netmask is 255.255.255.255 (/32), not a
	// shared subnet: guestIP/hostIP are now fixed point-to-point peer
	// addresses, identical on every VM regardless of which networkd slot
	// it's in - see internal/networkd's tapHostIP/tapGuestIP for why.
	return fmt.Sprintf(
		"console=ttyS0 reboot=k panic=1 pci=off quiet 8250.nr_uarts=0 i8042.noaux i8042.nomux "+
			"ip=%s::%s:255.255.255.255::eth0:off init=/init",
		guestIP, hostIP,
	)
}

type machineConfig struct {
	VcpuCount  int64 `json:"vcpu_count"`
	MemSizeMib int64 `json:"mem_size_mib"`
}

type bootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

type drive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

// drivePatch is the PATCH-time subset of drive: path_on_host is the only
// field Firecracker allows changing on an already-configured, non-root
// drive post-boot.
type drivePatch struct {
	DriveID    string `json:"drive_id"`
	PathOnHost string `json:"path_on_host"`
}

type networkInterface struct {
	IfaceID     string `json:"iface_id"`
	HostDevName string `json:"host_dev_name"`
}

type action struct {
	ActionType string `json:"action_type"`
}

// vsockDevice configures Firecracker's vsock device: a Unix socket on the
// host (udsPath) that proxies to an AF_VSOCK socket inside the guest
// identified by (guestCID, port). See dialVsock in vsock.go for the
// handshake used to actually open a connection through it. (vsock_id used
// to be required too, but Firecracker only supports one vsock device per
// VM now and deprecated the field.)
type vsockDevice struct {
	GuestCID uint32 `json:"guest_cid"`
	UdsPath  string `json:"uds_path"`
}

// vmState is PATCHed to /vm to pause or resume a VM - required before
// /snapshot/create (the VM must be Paused) and used again afterward to
// resume it, since Manager.Snapshot is non-destructive by design.
type vmState struct {
	State string `json:"state"` // "Paused" or "Resumed"
}

// snapshotCreateParams is PUT to /snapshot/create on a Paused VM.
type snapshotCreateParams struct {
	MemFilePath  string `json:"mem_file_path"`
	SnapshotPath string `json:"snapshot_path"`
}

// snapshotLoadParams is PUT to /snapshot/load - pre-boot only, on a
// freshly spawned Firecracker process that hasn't been configured with
// anything else yet. Confirmed against the real v1.18.0 API spec before
// relying on any of this: NetworkOverride/VsockOverride exist and work
// as documented; there is no equivalent for drive paths, which is why
// Boot shares one read-only rootfs path across every VM instead of
// copying it per VM (see the comment on the rootfs drive in manager.go).
type snapshotLoadParams struct {
	SnapshotPath     string            `json:"snapshot_path"`
	MemBackend       memoryBackend     `json:"mem_backend"`
	ResumeVM         bool              `json:"resume_vm"`
	NetworkOverrides []networkOverride `json:"network_overrides,omitempty"`
	VsockOverride    *vsockOverride    `json:"vsock_override,omitempty"`
}

type memoryBackend struct {
	BackendType string `json:"backend_type"` // "File" or "Uffd"
	BackendPath string `json:"backend_path"`
}

type networkOverride struct {
	IfaceID     string `json:"iface_id"`
	HostDevName string `json:"host_dev_name"`
}

type vsockOverride struct {
	UdsPath string `json:"uds_path"`
}
