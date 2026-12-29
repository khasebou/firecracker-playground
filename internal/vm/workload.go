package vm

import (
	"context"
	"fmt"
	"sync"
)

// defaultWorkloadSlots is how many placeholder drives Boot pre-declares on
// every VM. Firecracker has no block-device hot-plug - a drive has to be
// declared before InstanceStart to exist at all - so this is a fixed
// upper bound on how many containers with their own rootfs can run on a
// VM at once, not something that can grow later. Picked to be "enough for
// a demo", not tuned for any real workload density.
const defaultWorkloadSlots = 4

// driveIDForSlot names a placeholder drive. wk0..wk{N-1}, declared at Boot
// time right after the root drive, in this exact order - which is what
// fixes the guest's /dev/vdX enumeration (see devicePathForSlot).
func driveIDForSlot(i int) string {
	return fmt.Sprintf("wk%d", i)
}

// devicePathForSlot is the one fragile assumption in the whole workload
// design: Firecracker/the guest kernel assign virtio-block device letters
// in the order drives were configured over the API, and Boot always PUTs
// "rootfs" first (-> /dev/vda) followed by wk0..wk{N-1} in ascending order
// (-> /dev/vdb, /dev/vdc, ...). There's no virtio-block "serial number" or
// other identifier exposed to the guest the way NVMe has, so this
// positional mapping - computed identically on the host when telling
// vmdaemon which device to mount - is the only thing tying a slot index to a
// guest device node. vmdaemon's /debug/blockdevices endpoint shows the
// mapping inside a running guest.
func devicePathForSlot(i int) string {
	return fmt.Sprintf("/dev/vd%c", 'b'+i)
}

// slotPool hands out workload-drive slot indices for a single VM, same
// free-list-before-growing shape as SubnetPool in network.go, just scoped
// per-VM and bounded by the fixed number of placeholder drives Boot
// declared rather than growing unbounded.
type slotPool struct {
	mu   sync.Mutex
	n    int
	next int
	free []int
}

func newSlotPool(n int) *slotPool {
	return &slotPool{n: n}
}

var errNoFreeSlots = fmt.Errorf("no free workload drive slots")

func (p *slotPool) Acquire() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if k := len(p.free); k > 0 {
		idx := p.free[k-1]
		p.free = p.free[:k-1]
		return idx, nil
	}
	if p.next >= p.n {
		return 0, errNoFreeSlots
	}
	idx := p.next
	p.next++
	return idx, nil
}

func (p *slotPool) Release(idx int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.free = append(p.free, idx)
}

// patchWorkloadDrive swaps slot i's backing file - the live "removable
// media" update Firecracker supports post-boot, used both to point a slot
// at a real workload image when starting a container and to point it back
// at the empty placeholder when stopping one.
func (m *Manager) patchWorkloadDrive(ctx context.Context, v *VM, slot int, imagePath string) error {
	client := newUnixHTTPClient(v.SocketPath)
	return patchJSON(ctx, client, "/drives/"+driveIDForSlot(slot), drivePatch{
		DriveID:    driveIDForSlot(slot),
		PathOnHost: imagePath,
	})
}
