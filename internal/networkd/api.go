package networkd

// SlotInfo is the wire representation of an acquired slot - everything
// the orchestrator needs to boot a VM into it: which netns Firecracker
// has to run inside (via "ip netns exec") to see the tap device, and the
// addresses that were already baked into that netns when the pool was
// built. HostIP/GuestIP are the same two constants on every slot
// (tapHostIP/tapGuestIP) - sent anyway so networkd stays the single
// source of truth rather than having callers hardcode them too. ProxyIP
// is the one address that's actually unique per slot, and the one a
// caller outside the slot's netns needs to dial - see the DNAT rule in
// pool.go's createSlot.
type SlotInfo struct {
	SlotID  int    `json:"slot_id"`
	Netns   string `json:"netns"`
	TapName string `json:"tap_name"`
	HostIP  string `json:"host_ip"`
	GuestIP string `json:"guest_ip"`
	ProxyIP string `json:"proxy_ip"`
}

func (s *Slot) Info() SlotInfo {
	return SlotInfo{
		SlotID:  s.ID,
		Netns:   s.Netns,
		TapName: s.TapName,
		HostIP:  s.HostIP.String(),
		GuestIP: s.GuestIP.String(),
		ProxyIP: s.ProxyIP.String(),
	}
}

// ReleaseRequest is POSTed to /slots/release.
type ReleaseRequest struct {
	SlotID int `json:"slot_id"`
}
