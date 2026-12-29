package vm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/khasebou/firecracker-playground/internal/vmdaemonproto"
)

// Config holds the paths and defaults the Manager needs to boot VMs.
type Config struct {
	FirecrackerBin     string
	KernelPath         string
	RootfsTemplate     string
	WorkloadEmptyImage string // placeholder image for unused workload drive slots
	WorkloadsDir       string // catalog dir of <name>.ext4 workload images; see StartContainer
	AssetsDir          string // base dir for per-vm sockets/rootfs copies/logs
	NetworkdSocket     string // networkd's slot-API UDS; see networkdclient.go
	VCPUCount          int64
	MemSizeMiB         int64
	WorkloadSlots      int // placeholder drives pre-declared per VM; see workload.go
}

// Manager boots and tears down Firecracker microVMs, tracking them in a
// mutex-protected registry.
type Manager struct {
	cfg       Config
	registry  *Registry
	snapshots *snapshotRegistry
	network   *networkdClient
}

func NewManager(cfg Config) (*Manager, error) {
	if cfg.VCPUCount == 0 {
		cfg.VCPUCount = 1
	}
	if cfg.MemSizeMiB == 0 {
		cfg.MemSizeMiB = 128
	}
	if cfg.WorkloadSlots == 0 {
		cfg.WorkloadSlots = defaultWorkloadSlots
	}
	if err := os.MkdirAll(filepath.Join(cfg.AssetsDir, "vms"), 0o755); err != nil {
		return nil, fmt.Errorf("create vm asset dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.AssetsDir, "snapshots"), 0o755); err != nil {
		return nil, fmt.Errorf("create snapshots asset dir: %w", err)
	}
	return &Manager{
		cfg:       cfg,
		registry:  NewRegistry(),
		snapshots: newSnapshotRegistry(),
		network:   newNetworkdClient(cfg.NetworkdSocket),
	}, nil
}

func (m *Manager) List() []*VM               { return m.registry.List() }
func (m *Manager) Get(id string) (*VM, bool) { return m.registry.Get(id) }

// logPhase marks a boot milestone with elapsed time since the request
// started, so `boot_ms` isn't just a single opaque number - operators can
// see where it went (host setup vs. firecracker startup vs. guest boot).
func logPhase(id string, t0 time.Time, phase string) {
	log.Printf("[%s] %s (+%dms)", id, phase, time.Since(t0).Milliseconds())
}

func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// rollback runs cleanup functions in reverse order, used to unwind
// partially-created VM resources when a later boot step fails.
type rollback struct{ fns []func() }

func (r *rollback) add(fn func()) { r.fns = append(r.fns, fn) }

func (r *rollback) run() {
	for i := len(r.fns) - 1; i >= 0; i-- {
		r.fns[i]()
	}
}

// Boot acquires a pre-wired network slot from networkd, spawns Firecracker
// inside that slot's network namespace pointed at the shared read-only
// rootfs template, configures it over its API socket, starts the
// instance, and waits for vmdaemon to come up over vsock. Every resource
// created along the way is registered with rb so any failure unwinds
// cleanly - no leaked slots or sockets.
func (m *Manager) Boot(ctx context.Context) (*VM, error) {
	t0 := time.Now()
	id := newID()

	slot, err := m.network.AcquireSlot(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire network slot: %w", err)
	}
	hostIP := net.ParseIP(slot.HostIP)
	guestIP := net.ParseIP(slot.GuestIP)
	proxyIP := net.ParseIP(slot.ProxyIP)

	var rb rollback
	succeeded := false
	defer func() {
		if !succeeded {
			rb.run()
		}
	}()
	rb.add(func() {
		if err := m.network.ReleaseSlot(context.Background(), slot.SlotID); err != nil {
			log.Printf("release network slot %d: %v", slot.SlotID, err)
		}
	})

	vmDir := filepath.Join(m.cfg.AssetsDir, "vms")
	logPhase(id, t0, "host-prep-done") // network slot acquired, nothing else to do host-side

	socketPath := filepath.Join(vmDir, id+".sock")
	_ = os.Remove(socketPath) // stale leftover safety, firecracker refuses to bind otherwise

	logPath := filepath.Join(vmDir, id+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, fmt.Errorf("create log file: %w", err)
	}
	rb.add(func() { _ = logFile.Close() })

	// Deliberately exec.Command, not exec.CommandContext: this process
	// must outlive the request context that boots it. Run inside the
	// slot's network namespace via "ip netns exec" - that's where its tap
	// device lives, and a process can only see a tap device that's in its
	// own netns.
	cmd := exec.Command("ip", "netns", "exec", slot.Netns, m.cfg.FirecrackerBin, "--api-sock", socketPath, "--id", id)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start firecracker: %w", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	rb.add(func() { killAndReap(cmd, exited) })
	logPhase(id, t0, "firecracker-process-spawned")

	if err := waitForSocket(ctx, socketPath); err != nil {
		return nil, fmt.Errorf("wait for api socket: %w", err)
	}
	logPhase(id, t0, "api-socket-ready")

	client := newUnixHTTPClient(socketPath)

	if err := putJSON(ctx, client, "/machine-config", machineConfig{
		VcpuCount:  m.cfg.VCPUCount,
		MemSizeMib: m.cfg.MemSizeMiB,
	}); err != nil {
		return nil, fmt.Errorf("configure machine: %w", err)
	}

	if err := putJSON(ctx, client, "/boot-source", bootSource{
		KernelImagePath: m.cfg.KernelPath,
		BootArgs:        bootArgs(guestIP, hostIP),
	}); err != nil {
		return nil, fmt.Errorf("configure boot source: %w", err)
	}

	// Shared, read-only, never copied per VM: vmdaemon never writes to its
	// own root filesystem at runtime (/run is a tmpfs it mounts itself,
	// crun's state lives under that same tmpfs, cgroup2 is a pseudo-fs),
	// so there's nothing a writable per-VM copy was ever buying. Sharing
	// one file is also what makes this path usable by Restore later -
	// Firecracker's snapshot/load has no mechanism to override a drive's
	// path_on_host, so every VM a snapshot is ever restored into has to
	// resolve the exact same path for its root drive, forever. Making
	// that trivially true (one shared path, always) is simpler than
	// working around the alternative.
	if err := putJSON(ctx, client, "/drives/rootfs", drive{
		DriveID:      "rootfs",
		PathOnHost:   m.cfg.RootfsTemplate,
		IsRootDevice: true,
		IsReadOnly:   true,
	}); err != nil {
		return nil, fmt.Errorf("configure rootfs drive: %w", err)
	}

	// Placeholder drives for workload containers' rootfs images. Firecracker
	// can't hot-plug a new block device after InstanceStart, only PATCH an
	// already-declared one's path_on_host - so every slot a container might
	// ever use has to be declared now, pointing at a shared empty image,
	// and PATCHed to the real workload image when StartContainer uses it
	// (see workload.go). Declared in a fixed ascending order right after
	// the root drive: that order is what fixes /dev/vda=root, /dev/vdb=wk0,
	// /dev/vdc=wk1, ... in the guest.
	for i := 0; i < m.cfg.WorkloadSlots; i++ {
		driveID := driveIDForSlot(i)
		if err := putJSON(ctx, client, "/drives/"+driveID, drive{
			DriveID:      driveID,
			PathOnHost:   m.cfg.WorkloadEmptyImage,
			IsRootDevice: false,
			IsReadOnly:   true,
		}); err != nil {
			return nil, fmt.Errorf("configure workload drive %s: %w", driveID, err)
		}
	}

	vsockPath := filepath.Join(vmDir, id+".vsock")
	_ = os.Remove(vsockPath) // stale leftover safety, same reasoning as the api socket above
	if err := putJSON(ctx, client, "/vsock", vsockDevice{
		GuestCID: vmdaemonproto.GuestCID,
		UdsPath:  vsockPath,
	}); err != nil {
		return nil, fmt.Errorf("configure vsock device: %w", err)
	}
	rb.add(func() { _ = os.Remove(vsockPath) })

	if err := putJSON(ctx, client, "/network-interfaces/eth0", networkInterface{
		IfaceID:     "eth0",
		HostDevName: slot.TapName,
	}); err != nil {
		return nil, fmt.Errorf("configure network interface: %w", err)
	}

	if err := putJSON(ctx, client, "/actions", action{ActionType: "InstanceStart"}); err != nil {
		return nil, fmt.Errorf("start instance: %w", err)
	}
	logPhase(id, t0, "instance-start-acked") // vCPUs kicked off; guest kernel now running

	if err := waitVMDaemonHealthy(ctx, vsockPath); err != nil {
		return nil, fmt.Errorf("guest did not become healthy: %w", err)
	}
	logPhase(id, t0, "guest-healthy") // kernel boot + init + vmdaemon's vsock listener, all done

	v := &VM{
		ID:            id,
		NetworkSlotID: slot.SlotID,
		Netns:         slot.Netns,
		TapName:       slot.TapName,
		HostIP:        hostIP,
		GuestIP:       guestIP,
		ProxyIP:       proxyIP,
		SocketPath:    socketPath,
		VsockPath:     vsockPath,
		RootfsPath:    m.cfg.RootfsTemplate,
		LogPath:       logPath,
		BootMs:        time.Since(t0).Milliseconds(),
		CreatedAt:     t0,
		slots:         newSlotPool(m.cfg.WorkloadSlots),
		containers:    make(map[string]int),
		cmd:           cmd,
		exited:        exited,
	}
	m.registry.Add(v)
	succeeded = true
	return v, nil
}

// Delete tears down a VM: kill the process, remove its socket/log/mem-file
// copy (if any), and release its network slot back to networkd.
// Best-effort - it runs to completion even if the caller's context is
// already cancelled (e.g. during orchestrator shutdown), reporting each
// sub-failure but not aborting on the first one.
func (m *Manager) Delete(ctx context.Context, id string) error {
	v, ok := m.registry.Remove(id)
	if !ok {
		return ErrNotFound
	}
	return m.teardown(v)
}

func (m *Manager) teardown(v *VM) error {
	var errs []error

	if v.cmd != nil && v.cmd.Process != nil {
		killAndReap(v.cmd, v.exited)
	}
	if err := os.Remove(v.SocketPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove socket: %w", err))
	}
	if err := os.Remove(v.VsockPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove vsock socket: %w", err))
	}
	// No RootfsPath removal: it's the shared template (assets/rootfs.ext4),
	// never a per-VM copy - see the comment on the rootfs drive in Boot.
	if v.MemPath != "" { // only set on VMs created by Restore
		if err := os.Remove(v.MemPath); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove mem file copy: %w", err))
		}
	}
	if err := os.Remove(v.LogPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove log: %w", err))
	}
	releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.network.ReleaseSlot(releaseCtx, v.NetworkSlotID); err != nil {
		errs = append(errs, fmt.Errorf("release network slot: %w", err))
	}

	if len(errs) > 0 {
		return fmt.Errorf("teardown %s: %v", v.ID, errs)
	}
	return nil
}

// killAndReap sends SIGTERM and waits briefly, escalating to SIGKILL if the
// process doesn't exit in time. Safe to call once per VM: the exited
// channel is closed exactly once by the goroutine started in Boot.
func killAndReap(cmd *exec.Cmd, exited chan struct{}) {
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
		return
	case <-time.After(2 * time.Second):
	}
	_ = cmd.Process.Kill()
	<-exited
}

// Shutdown tears down every tracked VM, used on orchestrator SIGINT/SIGTERM.
func (m *Manager) Shutdown() {
	for _, v := range m.registry.List() {
		if _, ok := m.registry.Remove(v.ID); !ok {
			continue
		}
		if err := m.teardown(v); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}
}

// copyFile is an efficient (copy-on-write where the filesystem supports
// it) file copy - used by Restore for a snapshot's memory file, which
// unlike drive files *is* mutated by a running VM and so can't be shared
// across replicas the way the root drive now is.
func copyFile(ctx context.Context, src, dst string) error {
	cmd := exec.CommandContext(ctx, "cp", "--reflink=auto", src, dst)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("cp %s -> %s: %w: %s", src, dst, err, out)
	}
	return nil
}
