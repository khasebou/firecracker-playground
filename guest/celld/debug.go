package main

import (
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
)

// blockDevice is what /debug/blockdevices reports for one virtio-block
// device, read straight from sysfs - no mounting involved, so this works
// whether or not anything has actually used the device yet. SizeSectors
// is in 512-byte units (the kernel's own convention for sysfs "size"
// files), which is enough to tell "still the empty placeholder" apart
// from "patched to a real workload image" without mounting anything.
type blockDevice struct {
	Name        string `json:"name"`
	SizeSectors int64  `json:"size_sectors"`
}

// handleDebugBlockDevices exists to verify, from outside, the one fragile
// assumption the workload-drive-slot design rests on: that Firecracker/the
// guest kernel enumerate virtio-block devices in the exact order they were
// configured over the API (vda=root, vdb=wk0, vdc=wk1, ...). See
// devicePathForSlot's doc comment on the host side.
func handleDebugBlockDevices(w http.ResponseWriter, r *http.Request) {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var devices []blockDevice
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "vd") {
			continue
		}
		sizeRaw, err := os.ReadFile("/sys/block/" + name + "/size")
		if err != nil {
			continue
		}
		size, _ := strconv.ParseInt(strings.TrimSpace(string(sizeRaw)), 10, 64)
		devices = append(devices, blockDevice{Name: name, SizeSectors: size})
	}
	sort.Slice(devices, func(i, j int) bool { return devices[i].Name < devices[j].Name })

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(devices)
}
