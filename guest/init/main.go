// Tiny PID 1 for the guest rootfs. No shell, no busybox: mounts the
// filesystems a normal distro init would mount for you, then execs into
// vmdaemon, replacing itself. vmdaemon takes over PID 1 from here (reaping
// included - see guest/vmdaemon/reaper.go).
//
// Networking is NOT configured here: the kernel was built with
// CONFIG_IP_PNP=y, so it parses the "ip=" boot argument and brings up eth0
// (address, netmask, route) before userspace ever starts. CONFIG_DEVTMPFS_MOUNT=y
// means /dev is already populated too. That just leaves /proc and /sys.
package main

import (
	"log"
	"os"
	"strings"
	"syscall"
)

func mount(source, target, fstype string) {
	if err := syscall.Mount(source, target, fstype, 0, ""); err != nil {
		log.Fatalf("mount %s on %s: %v", fstype, target, err)
	}
}

func main() {
	mount("proc", "/proc", "proc")
	mount("sysfs", "/sys", "sysfs")

	// /proc/uptime is seconds since the kernel's own clock started, so this
	// line gives a boot-time breakdown: kernel+firecracker startup vs. the
	// echo server's own (near-instant) init, without needing a shared clock
	// with the host.
	if uptime, err := os.ReadFile("/proc/uptime"); err == nil {
		log.Printf("init: kernel uptime at init start = %ss", strings.Fields(string(uptime))[0])
	}

	err := syscall.Exec("/bin/vmdaemon", []string{"/bin/vmdaemon"}, []string{})
	log.Fatalf("exec /bin/vmdaemon: %v", err)
}
