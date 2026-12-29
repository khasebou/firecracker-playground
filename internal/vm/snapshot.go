package vm

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// snapshot is a paused-then-resumed VM's frozen state: a memory file and
// a Firecracker state file, plus which VM it came from. Both files are
// shared read-only across every future Restore - only the memory file
// needs a per-restore copy (see copyFile in manager.go and the comment
// on Restore below), the state file is only ever read during
// /snapshot/load, never written during a VM's ongoing life.
type snapshot struct {
	ID           string
	SourceVMID   string
	CreatedAt    time.Time
	MemPath      string
	SnapshotPath string
}

// SnapshotInfo is the JSON-safe view of a snapshot returned by the HTTP API.
type SnapshotInfo struct {
	ID         string    `json:"id"`
	SourceVMID string    `json:"source_vm_id"`
	CreatedAt  time.Time `json:"created_at"`
}

func (s *snapshot) Info() SnapshotInfo {
	return SnapshotInfo{ID: s.ID, SourceVMID: s.SourceVMID, CreatedAt: s.CreatedAt}
}

// snapshotRegistry is a mutex-protected map of snapshots, keyed by ID -
// same shape as Registry for VMs.
type snapshotRegistry struct {
	mu        sync.Mutex
	snapshots map[string]*snapshot
}

func newSnapshotRegistry() *snapshotRegistry {
	return &snapshotRegistry{snapshots: make(map[string]*snapshot)}
}

func (r *snapshotRegistry) Add(s *snapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snapshots[s.ID] = s
}

func (r *snapshotRegistry) Get(id string) (*snapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.snapshots[id]
	return s, ok
}

func (r *snapshotRegistry) Remove(id string) (*snapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.snapshots[id]
	if ok {
		delete(r.snapshots, id)
	}
	return s, ok
}

func (r *snapshotRegistry) List() []*snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*snapshot, 0, len(r.snapshots))
	for _, s := range r.snapshots {
		out = append(out, s)
	}
	return out
}

func (m *Manager) ListSnapshots() []SnapshotInfo {
	snaps := m.snapshots.List()
	out := make([]SnapshotInfo, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, s.Info())
	}
	return out
}

// DeleteSnapshot removes a snapshot's files. It does not touch the VM it
// was taken from, if that VM still exists.
func (m *Manager) DeleteSnapshot(snapshotID string) error {
	s, ok := m.snapshots.Remove(snapshotID)
	if !ok {
		return ErrSnapshotNotFound
	}
	return os.RemoveAll(filepath.Dir(s.SnapshotPath))
}

// Snapshot pauses vmID, takes a full Firecracker snapshot, then resumes
// it - non-destructive by design, so taking a snapshot never costs the
// caller their source VM. The caller can separately Delete it afterward
// if they don't want it kept running.
func (m *Manager) Snapshot(ctx context.Context, vmID string) (SnapshotInfo, error) {
	v, ok := m.registry.Get(vmID)
	if !ok {
		return SnapshotInfo{}, ErrNotFound
	}
	client := newUnixHTTPClient(v.SocketPath)

	if err := patchJSON(ctx, client, "/vm", vmState{State: "Paused"}); err != nil {
		return SnapshotInfo{}, fmt.Errorf("pause vm: %w", err)
	}

	id := newID()
	dir := filepath.Join(m.cfg.AssetsDir, "snapshots", id)
	memPath := filepath.Join(dir, "mem.bin")
	snapPath := filepath.Join(dir, "snapshot.bin")

	createErr := func() error {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create snapshot dir: %w", err)
		}
		return putJSON(ctx, client, "/snapshot/create", snapshotCreateParams{
			MemFilePath:  memPath,
			SnapshotPath: snapPath,
		})
	}()

	// Always try to resume regardless of whether /snapshot/create
	// succeeded - Snapshot must not strand its source VM paused.
	if err := patchJSON(ctx, client, "/vm", vmState{State: "Resumed"}); err != nil {
		log.Printf("resume vm %s after snapshot attempt: %v", vmID, err)
	}

	if createErr != nil {
		_ = os.RemoveAll(dir)
		return SnapshotInfo{}, fmt.Errorf("create snapshot: %w", createErr)
	}

	s := &snapshot{ID: id, SourceVMID: vmID, CreatedAt: time.Now(), MemPath: memPath, SnapshotPath: snapPath}
	m.snapshots.Add(s)
	return s.Info(), nil
}

// Restore spawns a fresh Firecracker process into a newly acquired
// network slot and loads a snapshot into it - skipping everything a cold
// Boot does (machine-config, boot-source, drives, vsock, network
// interfaces, InstanceStart) in favor of the one pre-boot-only
// /snapshot/load call, which restores all of that from frozen state.
// network_overrides and vsock_override point the restored device config
// at this slot's own tap device and a fresh vsock UDS - without them,
// the restored VM would try to reuse the *source* VM's tap name and
// socket path, both long gone. Drive paths have no such override (see
// manager.go's comment on the rootfs drive), which is why they're never
// per-VM copies to begin with - nothing needs overriding because nothing
// ever changes.
func (m *Manager) Restore(ctx context.Context, snapshotID string) (*VM, error) {
	t0 := time.Now()
	snap, ok := m.snapshots.Get(snapshotID)
	if !ok {
		return nil, ErrSnapshotNotFound
	}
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

	// The memory file is the one thing that does need a per-VM copy: a
	// running restored VM writes into it, so replicas can't share one the
	// way they share the (never-written) rootfs.
	memPath := filepath.Join(vmDir, id+"-mem.bin")
	if err := copyFile(ctx, snap.MemPath, memPath); err != nil {
		return nil, fmt.Errorf("copy memory file: %w", err)
	}
	rb.add(func() { _ = os.Remove(memPath) })
	logPhase(id, t0, "host-prep-done") // network slot acquired, mem file copied

	socketPath := filepath.Join(vmDir, id+".sock")
	_ = os.Remove(socketPath)

	logPath := filepath.Join(vmDir, id+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, fmt.Errorf("create log file: %w", err)
	}
	rb.add(func() { _ = logFile.Close() })

	// Same exec shape as Boot: outlive the request context, run inside
	// the slot's netns so it can see that slot's tap device.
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

	vsockPath := filepath.Join(vmDir, id+".vsock")
	_ = os.Remove(vsockPath)

	client := newUnixHTTPClient(socketPath)
	if err := putJSON(ctx, client, "/snapshot/load", snapshotLoadParams{
		SnapshotPath: snap.SnapshotPath,
		MemBackend:   memoryBackend{BackendType: "File", BackendPath: memPath},
		ResumeVM:     true,
		NetworkOverrides: []networkOverride{
			{IfaceID: "eth0", HostDevName: slot.TapName},
		},
		VsockOverride: &vsockOverride{UdsPath: vsockPath},
	}); err != nil {
		return nil, fmt.Errorf("load snapshot: %w", err)
	}
	rb.add(func() { _ = os.Remove(vsockPath) })
	logPhase(id, t0, "snapshot-loaded") // vCPUs resumed from frozen state, not booted

	if err := waitVMDaemonHealthy(ctx, vsockPath); err != nil {
		return nil, fmt.Errorf("restored guest did not become healthy: %w", err)
	}
	logPhase(id, t0, "guest-healthy")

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
		MemPath:       memPath,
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
