// Command orchestrator is a host-side HTTP server that boots Firecracker
// microVMs on demand and drives vmdaemon inside them to start/stop
// sandboxed workload containers.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/khasebou/firecracker-playground/internal/vm"
)

const bootTimeout = 15 * time.Second
const containerOpTimeout = 10 * time.Second

func main() {
	var (
		listen         = flag.String("listen", "127.0.0.1:8080", "address to listen on; the API has no authentication")
		firecrackerBin = flag.String("firecracker", "/usr/local/bin/firecracker", "path to the firecracker binary")
		kernelPath     = flag.String("kernel", "./assets/vmlinux.bin", "path to the guest vmlinux")
		rootfsPath     = flag.String("rootfs", "./assets/rootfs.ext4", "path to the rootfs template image")
		workloadEmpty  = flag.String("workload-empty", "./assets/workload-empty.ext4", "placeholder image for unused workload drive slots")
		workloadsDir   = flag.String("workloads-dir", "./assets/workloads", "catalog directory of <name>.ext4 workload images")
		assetsDir      = flag.String("assets", "./assets", "directory for per-vm sockets/rootfs copies/logs")
		networkdSocket = flag.String("networkd-socket", "/run/networkd.sock", "networkd's slot-API UDS (run cmd/networkd first)")
		vcpus          = flag.Int64("vcpus", 1, "vcpu count per VM")
		memMiB         = flag.Int64("mem-mib", 128, "memory (MiB) per VM")
		workloadSlots  = flag.Int("workload-slots", 0, "placeholder workload drives per VM (0 = default)")
	)
	flag.Parse()

	if os.Geteuid() != 0 {
		log.Fatal("orchestrator must run as root (entering a network namespace via \"ip netns exec\" needs CAP_SYS_ADMIN); re-run with sudo")
	}

	for _, p := range []*string{firecrackerBin, kernelPath, rootfsPath, workloadEmpty, workloadsDir} {
		abs, err := filepath.Abs(*p)
		if err != nil {
			log.Fatalf("resolve %s: %v", *p, err)
		}
		*p = abs
	}
	absAssets, err := filepath.Abs(*assetsDir)
	if err != nil {
		log.Fatalf("resolve assets dir: %v", err)
	}
	*assetsDir = absAssets

	for _, p := range []string{*firecrackerBin, *kernelPath, *rootfsPath, *workloadEmpty, *workloadsDir} {
		if _, err := os.Stat(p); err != nil {
			log.Fatalf("required file missing: %v", err)
		}
	}

	mgr, err := vm.NewManager(vm.Config{
		FirecrackerBin:     *firecrackerBin,
		KernelPath:         *kernelPath,
		RootfsTemplate:     *rootfsPath,
		WorkloadEmptyImage: *workloadEmpty,
		WorkloadsDir:       *workloadsDir,
		AssetsDir:          *assetsDir,
		NetworkdSocket:     *networkdSocket,
		VCPUCount:          *vcpus,
		MemSizeMiB:         *memMiB,
		WorkloadSlots:      *workloadSlots,
	})
	if err != nil {
		log.Fatalf("init manager: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /vms", handleCreate(mgr))
	mux.HandleFunc("GET /vms", handleList(mgr))
	mux.HandleFunc("DELETE /vms/{id}", handleDelete(mgr))
	mux.HandleFunc("POST /vms/{id}/containers", handleStartContainer(mgr))
	mux.HandleFunc("DELETE /vms/{id}/containers/{cid}", handleStopContainer(mgr))
	mux.HandleFunc("/vms/{id}/proxy/{port}/{rest...}", handleProxy(mgr))
	mux.HandleFunc("POST /vms/{id}/snapshot", handleSnapshot(mgr))
	mux.HandleFunc("GET /snapshots", handleListSnapshots(mgr))
	mux.HandleFunc("DELETE /snapshots/{id}", handleDeleteSnapshot(mgr))
	mux.HandleFunc("POST /snapshots/{id}/restore", handleRestore(mgr))

	server := &http.Server{Addr: *listen, Handler: mux}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("orchestrator listening on %s", *listen)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down: tearing down all VMs...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)

	mgr.Shutdown()
	log.Println("shutdown complete")
}

func handleCreate(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), bootTimeout)
		defer cancel()

		v, err := mgr.Boot(ctx)
		if err != nil {
			log.Printf("boot failed: %v", err)
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, v.Info())
	}
}

func handleList(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vms := mgr.List()
		out := make([]vm.Info, 0, len(vms))
		for _, v := range vms {
			out = append(out, v.Info())
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func handleDelete(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		if err := mgr.Delete(ctx, id); err != nil {
			if errors.Is(err, vm.ErrNotFound) {
				writeError(w, http.StatusNotFound, err)
				return
			}
			log.Printf("delete %s: %v", id, err)
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleStartContainer(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req vm.StartContainerRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), containerOpTimeout)
		defer cancel()

		info, err := mgr.StartContainer(ctx, id, req)
		if err != nil {
			if errors.Is(err, vm.ErrNotFound) {
				writeError(w, http.StatusNotFound, err)
				return
			}
			if errors.Is(err, vm.ErrUnknownWorkload) {
				writeError(w, http.StatusBadRequest, err)
				return
			}
			log.Printf("start container on %s: %v", id, err)
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	}
}

func handleStopContainer(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		cid := r.PathValue("cid")
		ctx, cancel := context.WithTimeout(r.Context(), containerOpTimeout)
		defer cancel()

		if err := mgr.StopContainer(ctx, id, cid); err != nil {
			if errors.Is(err, vm.ErrNotFound) || errors.Is(err, vm.ErrContainerNotFound) {
				writeError(w, http.StatusNotFound, err)
				return
			}
			log.Printf("stop container %s on %s: %v", cid, id, err)
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleSnapshot(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		ctx, cancel := context.WithTimeout(r.Context(), containerOpTimeout)
		defer cancel()

		info, err := mgr.Snapshot(ctx, id)
		if err != nil {
			if errors.Is(err, vm.ErrNotFound) {
				writeError(w, http.StatusNotFound, err)
				return
			}
			log.Printf("snapshot %s: %v", id, err)
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	}
}

func handleListSnapshots(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, mgr.ListSnapshots())
	}
}

func handleDeleteSnapshot(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := mgr.DeleteSnapshot(id); err != nil {
			if errors.Is(err, vm.ErrSnapshotNotFound) {
				writeError(w, http.StatusNotFound, err)
				return
			}
			log.Printf("delete snapshot %s: %v", id, err)
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleRestore spawns a fresh VM from a snapshot - same response shape
// as handleCreate, since a restored VM is just a VM from here on.
func handleRestore(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		ctx, cancel := context.WithTimeout(r.Context(), bootTimeout)
		defer cancel()

		v, err := mgr.Restore(ctx, id)
		if err != nil {
			if errors.Is(err, vm.ErrSnapshotNotFound) {
				writeError(w, http.StatusNotFound, err)
				return
			}
			log.Printf("restore %s: %v", id, err)
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, v.Info())
	}
}

// handleProxy reverse-proxies to any port on a VM's guest IP - how a
// customer's published container port gets reached from outside. There is no
// single fixed guest port once vmdaemon can run arbitrary containers.
func handleProxy(mgr *vm.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		port := r.PathValue("port")
		rest := r.PathValue("rest")

		v, ok := mgr.Get(id)
		if !ok {
			writeError(w, http.StatusNotFound, vm.ErrNotFound)
			return
		}

		proxy := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL.Scheme = "http"
				// v.ProxyIP, not v.GuestIP: every VM's guest IP is now the
				// same fixed address (see internal/networkd), so it can't
				// tell VMs apart from here - ProxyIP is the per-slot veth
				// address a DNAT rule inside that slot's netns bridges to
				// the guest.
				pr.Out.URL.Host = fmt.Sprintf("%s:%s", v.ProxyIP, port)
				pr.Out.URL.Path = "/" + rest
				pr.Out.Host = pr.Out.URL.Host
			},
		}
		proxy.ServeHTTP(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
