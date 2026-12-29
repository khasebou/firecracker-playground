// Package networkd pre-provisions a fixed pool of fully-wired per-VM
// network slots - a dedicated netns holding a tap device, plus a veth
// pair out to the host's root namespace - so that acquiring one on a VM
// boot is just flipping a free-list entry, not running a dozen ip/
// iptables commands on the hot path.
package networkd

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"sync"
)

// tapHostIP and tapGuestIP are fixed and *identical in every slot* -
// deliberately, so a VM's frozen network state (set once at boot by the
// kernel parsing the "ip=" argument, and never re-negotiable after that,
// snapshot/restore included) is valid no matter which slot a VM - or a
// future snapshot restored as a new VM - ends up in. Assigned as a true
// point-to-point /32 pair (an explicit peer, not a shared /30 subnet),
// the standard Firecracker pattern for a guest-host tap link: no wasted
// addresses, and no ambiguity from treating it as a subnet at all.
var (
	tapHostIP  = net.ParseIP("169.254.0.1")
	tapGuestIP = net.ParseIP("169.254.0.2")
)

// transitSubnetBase is sliced into per-slot /30s for the veth pair that
// connects a slot's netns back to the root namespace - the one thing
// that's still unique per slot, since the root namespace needs it to
// tell slots apart now that every guest IP is the same (see ProxyIP on
// Slot). 100.64.0.0/16 is from the shared address space of RFC 6598.
var transitSubnetBase = binary.BigEndian.Uint32(net.ParseIP("100.64.0.0").To4())

// Slot is one pre-wired network slot, handed out verbatim by Acquire -
// nothing about its wiring changes between VMs that use it. HostIP and
// GuestIP are the same two constants on every slot (see tapHostIP/
// tapGuestIP) - included here mainly for log/debug clarity, not because
// they vary. ProxyIP is what actually varies per slot and what callers
// outside the slot's netns dial to reach this VM - see the DNAT rule in
// createSlot.
type Slot struct {
	ID      int
	Netns   string
	TapName string
	HostIP  net.IP
	GuestIP net.IP
	ProxyIP net.IP
}

func subnetFor(base uint32, idx int) (a, b net.IP, mask net.IPMask) {
	network := base + uint32(idx)*4
	ai := make(net.IP, 4)
	binary.BigEndian.PutUint32(ai, network+1)
	bi := make(net.IP, 4)
	binary.BigEndian.PutUint32(bi, network+2)
	return ai, bi, net.CIDRMask(30, 32)
}

func netnsName(i int) string    { return fmt.Sprintf("celld-net-%d", i) }
func tapName(i int) string      { return fmt.Sprintf("fctap%d", i) }
func vethRootName(i int) string { return fmt.Sprintf("vethr%d", i) }
func vethSlotName(i int) string { return fmt.Sprintf("veths%d", i) }

// Pool owns a fixed-size set of slots, free-list-before-growing the same
// shape as internal/vm/network.go's old SubnetPool - except here nothing
// is created or destroyed on Acquire/Release, only on pool construction
// and Close.
type Pool struct {
	mu    sync.Mutex
	slots []*Slot
	free  []int
}

// New wires up n slots from scratch. Any stale celld-net-* namespaces from
// a previous run are torn down first (same "stale leftover safety" reasoning
// as the orchestrator removing a leftover socket file before Boot).
func New(ctx context.Context, n int) (*Pool, error) {
	if err := cleanupStale(ctx); err != nil {
		return nil, fmt.Errorf("cleanup stale slots: %w", err)
	}

	p := &Pool{}
	for i := 0; i < n; i++ {
		slot, err := createSlot(ctx, i)
		if err != nil {
			p.Close(context.Background())
			return nil, fmt.Errorf("create slot %d: %w", i, err)
		}
		p.slots = append(p.slots, slot)
		p.free = append(p.free, i)
	}
	return p, nil
}

func (p *Pool) Acquire() (*Slot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.free) == 0 {
		return nil, fmt.Errorf("no free network slots (pool size %d)", len(p.slots))
	}
	idx := p.free[len(p.free)-1]
	p.free = p.free[:len(p.free)-1]
	return p.slots[idx], nil
}

func (p *Pool) Release(id int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id < 0 || id >= len(p.slots) {
		return fmt.Errorf("invalid slot id %d", id)
	}
	for _, f := range p.free {
		if f == id {
			return fmt.Errorf("slot %d already free", id)
		}
	}
	p.free = append(p.free, id)
	return nil
}

// Close tears down every slot's namespace (and everything inside it - the
// tap and veth-slot-side go with it) plus the veth's root-side half and
// its route. Best-effort, same spirit as Manager.teardown on the orchestrator
// side: run to completion, report failures, don't abort on the first one.
func (p *Pool) Close(ctx context.Context) error {
	var errs []error
	for _, s := range p.slots {
		if err := destroySlot(ctx, s); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("close pool: %v", errs)
	}
	return nil
}

func createSlot(ctx context.Context, i int) (*Slot, error) {
	ns := netnsName(i)
	tap := tapName(i)
	vr := vethRootName(i)
	vs := vethSlotName(i)
	transitSlotIP, transitRootIP, transitMask := subnetFor(transitSubnetBase, i)
	transitOnes, _ := transitMask.Size()

	steps := [][]string{
		{"netns", "add", ns},
		{"link", "add", vr, "type", "veth", "peer", "name", vs},
		{"link", "set", vs, "netns", ns},
		{"addr", "add", fmt.Sprintf("%s/%d", transitRootIP, transitOnes), "dev", vr},
		{"link", "set", vr, "up"},
		{"netns", "exec", ns, "ip", "link", "set", "lo", "up"},
		{"netns", "exec", ns, "ip", "addr", "add", fmt.Sprintf("%s/%d", transitSlotIP, transitOnes), "dev", vs},
		{"netns", "exec", ns, "ip", "link", "set", vs, "up"},
		{"netns", "exec", ns, "ip", "tuntap", "add", "dev", tap, "mode", "tap"},
		// /32 peer, not a /30 subnet: a true point-to-point link, and
		// identical on every slot (tapHostIP/tapGuestIP are constants) -
		// see the var block above for why that matters.
		{"netns", "exec", ns, "ip", "addr", "add", tapHostIP.String() + "/32", "peer", tapGuestIP.String() + "/32", "dev", tap},
		{"netns", "exec", ns, "ip", "link", "set", tap, "up"},
	}
	for _, args := range steps {
		if err := runIP(ctx, args...); err != nil {
			_ = destroySlot(context.Background(), &Slot{ID: i, Netns: ns, TapName: tap})
			return nil, err
		}
	}

	if err := runNetnsExec(ctx, ns, "sysctl", "-w", "net.ipv4.ip_forward=1"); err != nil {
		_ = destroySlot(context.Background(), &Slot{ID: i, Netns: ns, TapName: tap})
		return nil, err
	}

	// DNAT bridges the gap created by every slot sharing the same guest
	// IP: there's no way for the root namespace to route to "169.254.0.2"
	// and land in *this* slot specifically, so instead callers dial this
	// slot's own unique transitSlotIP, and this rule rewrites the
	// destination to the (slot-local, always-the-same) guest IP before
	// routing continues out the tap. No port specified - this is a
	// static 1:1 address translation, not per-port forwarding, so it
	// works for whatever port a workload happens to bind, same
	// flexibility a real unique guest IP would have had.
	natRule := []string{"-t", "nat", "-A", "PREROUTING", "-d", transitSlotIP.String(), "-j", "DNAT", "--to-destination", tapGuestIP.String()}
	if err := runNetnsExec(ctx, ns, "iptables", natRule...); err != nil {
		_ = destroySlot(context.Background(), &Slot{ID: i, Netns: ns, TapName: tap})
		return nil, err
	}

	// A guest may only answer connections that were opened to it. It can't
	// start any: not to the host, another VM, a private network, the cloud
	// metadata service or the internet.
	rules := [][]string{
		{"-A", "FORWARD", "-i", tap, "!", "-s", tapGuestIP.String(), "-j", "DROP"},
		{"-A", "FORWARD", "-i", tap, "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT"},
		{"-A", "FORWARD", "-i", tap, "-j", "DROP"},
	}
	for _, args := range rules {
		if err := runNetnsExec(ctx, ns, "iptables", args...); err != nil {
			_ = destroySlot(context.Background(), &Slot{ID: i, Netns: ns, TapName: tap})
			return nil, err
		}
	}

	return &Slot{ID: i, Netns: ns, TapName: tap, HostIP: tapHostIP, GuestIP: tapGuestIP, ProxyIP: transitSlotIP}, nil
}

func destroySlot(ctx context.Context, s *Slot) error {
	// Deleting the netns takes the tap, the slot-side veth half, and the
	// DNAT/FORWARD rules with it; only the root-side veth half lives
	// outside the netns being deleted and needs separate cleanup. No
	// route to delete here anymore - the old per-slot tap-subnet route
	// doesn't exist now that every slot shares the same guest IP.
	if err := runIP(ctx, "link", "delete", vethRootName(s.ID)); err != nil {
		return fmt.Errorf("destroy slot %d: %w", s.ID, err)
	}
	if err := runIP(ctx, "netns", "delete", s.Netns); err != nil {
		return fmt.Errorf("destroy slot %d: %w", s.ID, err)
	}
	return nil
}

// cleanupStale removes any celld-net-* namespace left over from a
// previous networkd run (e.g. it was killed rather than shut down
// cleanly) before building a fresh pool.
func cleanupStale(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "ip", "netns", "list").CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip netns list: %w: %s", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.Fields(line)
		if len(name) == 0 || !strings.HasPrefix(name[0], "celld-net-") {
			continue
		}
		_ = runIP(ctx, "netns", "delete", name[0])
	}
	return nil
}

func runIP(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "ip", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runNetnsExec(ctx context.Context, ns, bin string, args ...string) error {
	full := append([]string{"netns", "exec", ns, bin}, args...)
	return runIP(ctx, full...)
}
