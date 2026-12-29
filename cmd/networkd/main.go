// Command networkd pre-provisions a pool of per-VM network slots (netns +
// tap + veth, wired once at startup) and hands them out to the
// orchestrator over a Unix socket, so VM boot doesn't pay for any
// ip/iptables setup itself - just an acquire/release of an
// already-wired slot.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/khasebou/firecracker-playground/internal/networkd"
)

func main() {
	var (
		socketPath = flag.String("socket", "/run/networkd.sock", "UDS to serve the slot API on")
		poolSize   = flag.Int("slots", 8, "number of network slots to pre-provision")
	)
	flag.Parse()

	if os.Geteuid() != 0 {
		log.Fatal("networkd must run as root (netns/tap/veth creation needs CAP_NET_ADMIN); re-run with sudo")
	}

	absSocket, err := filepath.Abs(*socketPath)
	if err != nil {
		log.Fatalf("resolve socket path: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Printf("provisioning %d network slots...", *poolSize)
	pool, err := networkd.New(ctx, *poolSize)
	if err != nil {
		log.Fatalf("provision pool: %v", err)
	}
	log.Printf("pool ready")

	errCh := make(chan error, 1)
	go func() {
		errCh <- networkd.Serve(absSocket, pool)
	}()

	select {
	case err := <-errCh:
		log.Fatalf("serve: %v", err)
	case <-ctx.Done():
	}

	log.Println("shutting down: tearing down all network slots...")
	if err := pool.Close(context.Background()); err != nil {
		log.Printf("shutdown: %v", err)
	}
	log.Println("shutdown complete")
}
