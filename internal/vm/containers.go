package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"github.com/khasebou/firecracker-playground/internal/celldproto"
)

// StartContainerRequest is what callers of Manager.StartContainer send -
// a catalog workload name rather than a raw device path, since which
// drive slot (and therefore which /dev/vdX) a workload ends up on is an
// internal detail this method resolves, not something a caller should
// need to know.
type StartContainerRequest struct {
	ID             string   `json:"id,omitempty"`
	Workload       string   `json:"workload"`
	Cmd            []string `json:"cmd"`
	Env            []string `json:"env,omitempty"`
	MemoryMaxBytes int64    `json:"memory_max_bytes,omitempty"`
	PidsMax        int64    `json:"pids_max,omitempty"`
}

// StartContainer acquires a free workload drive slot on vmID, PATCHes it
// to the named catalog image (see internal/vm/workload.go - this is the
// live "removable media" swap, no copy needed since the image is
// read-only and can be shared across slots/VMs), then asks celld over
// vsock to start it. Any failure after acquiring the slot releases it
// back, same rollback-on-failure shape as Boot.
func (m *Manager) StartContainer(ctx context.Context, vmID string, req StartContainerRequest) (celldproto.ContainerInfo, error) {
	v, ok := m.registry.Get(vmID)
	if !ok {
		return celldproto.ContainerInfo{}, ErrNotFound
	}

	slotIdx, err := v.slots.Acquire()
	if err != nil {
		return celldproto.ContainerInfo{}, fmt.Errorf("acquire workload drive slot: %w", err)
	}
	released := false
	release := func() {
		if !released {
			v.slots.Release(slotIdx)
			released = true
		}
	}
	defer release()

	imagePath := filepath.Join(m.cfg.WorkloadsDir, req.Workload+".ext4")
	if _, err := os.Stat(imagePath); err != nil {
		return celldproto.ContainerInfo{}, fmt.Errorf("%w: %q", ErrUnknownWorkload, req.Workload)
	}
	if err := m.patchWorkloadDrive(ctx, v, slotIdx, imagePath); err != nil {
		return celldproto.ContainerInfo{}, fmt.Errorf("patch workload drive: %w", err)
	}

	spec := celldproto.ContainerSpec{
		ID:             req.ID,
		Device:         devicePathForSlot(slotIdx),
		Cmd:            req.Cmd,
		Env:            req.Env,
		MemoryMaxBytes: req.MemoryMaxBytes,
		PidsMax:        req.PidsMax,
	}
	info, err := celldStartContainer(ctx, v.VsockPath, spec)
	if err != nil {
		_ = m.patchWorkloadDrive(context.Background(), v, slotIdx, m.cfg.WorkloadEmptyImage)
		return celldproto.ContainerInfo{}, fmt.Errorf("celld start container: %w", err)
	}

	v.containersMu.Lock()
	v.containers[info.ID] = slotIdx
	v.containersMu.Unlock()
	released = true // slot is now owned by the running container, not this call

	return info, nil
}

// StopContainer asks celld to stop the container, then PATCHes its drive
// slot back to the empty placeholder and releases it for reuse - whether
// or not celld's stop call succeeded, so a misbehaving container can't
// permanently pin a slot.
func (m *Manager) StopContainer(ctx context.Context, vmID, containerID string) error {
	v, ok := m.registry.Get(vmID)
	if !ok {
		return ErrNotFound
	}

	v.containersMu.Lock()
	slotIdx, ok := v.containers[containerID]
	if ok {
		delete(v.containers, containerID)
	}
	v.containersMu.Unlock()
	if !ok {
		return ErrContainerNotFound
	}

	stopErr := celldStopContainer(ctx, v.VsockPath, containerID)
	if err := m.patchWorkloadDrive(ctx, v, slotIdx, m.cfg.WorkloadEmptyImage); err != nil {
		log.Printf("reset workload drive slot %d after stopping %s: %v", slotIdx, containerID, err)
	}
	v.slots.Release(slotIdx)

	if stopErr != nil {
		return fmt.Errorf("celld stop container: %w", stopErr)
	}
	return nil
}

func celldStartContainer(ctx context.Context, vsockPath string, spec celldproto.ContainerSpec) (celldproto.ContainerInfo, error) {
	body, err := json.Marshal(spec)
	if err != nil {
		return celldproto.ContainerInfo{}, err
	}
	client := newCelldHTTPClient(vsockPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://celld/containers", bytes.NewReader(body))
	if err != nil {
		return celldproto.ContainerInfo{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return celldproto.ContainerInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return celldproto.ContainerInfo{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	var info celldproto.ContainerInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return celldproto.ContainerInfo{}, err
	}
	return info, nil
}

func celldStopContainer(ctx context.Context, vsockPath, id string) error {
	client := newCelldHTTPClient(vsockPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "http://celld/containers/"+id, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}
