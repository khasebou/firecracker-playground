package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"syscall"

	"github.com/mdlayher/vsock"

	"github.com/khasebou/firecracker-playground/internal/vmdaemonproto"
)

// serve is vmdaemon's PID-1 entrypoint: mount what guest/init used to mount
// for echo plus what crun-managed containers additionally need (a writable
// /run for bundles/crun state, cgroup2 for crun's cgroup manager), start
// reaping children, and serve the control API over vsock rather than the
// tap network - so it stays reachable from the host regardless of
// whatever a container does to the guest's IP networking, and stays
// unreachable *from* containers via the seccomp profile in ocibundle.go.
func serve() error {
	if err := mountRuntimeDirs(); err != nil {
		return err
	}
	go reapChildren()

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+vmdaemonproto.HealthPath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /debug/blockdevices", handleDebugBlockDevices)
	mux.HandleFunc("POST /containers", handleStartContainer)
	mux.HandleFunc("DELETE /containers/{id}", handleStopContainer)
	mux.HandleFunc("GET /containers/{id}/logs", handleContainerLogs)

	ln, err := vsock.Listen(vmdaemonproto.VsockPort, nil)
	if err != nil {
		return err
	}

	if uptime, err := os.ReadFile("/proc/uptime"); err == nil {
		log.Printf("vmdaemon: kernel uptime at listen = %ss", strings.Fields(string(uptime))[0])
	}
	log.Printf("vmdaemon: listening on vsock port %d", vmdaemonproto.VsockPort)
	return http.Serve(ln, mux)
}

// mountRuntimeDirs sets up the two filesystems crun needs that guest/init
// doesn't already mount: a writable tmpfs at /run (bundles, crun's own
// state directory - nothing here needs to survive a reboot) and cgroup2
// at /sys/fs/cgroup (crun's cgroupfs manager creates containers' cgroups under
// whatever cgroupsPath each bundle specifies, see ocibundle.go).
func mountRuntimeDirs() error {
	if err := syscall.Mount("tmpfs", "/run", "tmpfs", 0, "mode=755"); err != nil {
		return err
	}
	if err := os.MkdirAll(crunRoot, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(containersDir, 0o755); err != nil {
		return err
	}
	return syscall.Mount("cgroup2", "/sys/fs/cgroup", "cgroup2", 0, "")
}

func handleStartContainer(w http.ResponseWriter, r *http.Request) {
	var spec vmdaemonproto.ContainerSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	info, err := sandboxes.Start(spec)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(info)
}

func handleStopContainer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := sandboxes.Stop(id); err != nil {
		status := http.StatusInternalServerError
		if err == errContainerNotFound {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, ok := sandboxes.Get(id)
	if !ok {
		http.Error(w, errContainerNotFound.Error(), http.StatusNotFound)
		return
	}
	w.Write(c.logs.Bytes())
}
