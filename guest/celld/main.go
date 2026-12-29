// celld is the guest-side root agent: PID 1 of the microVM, and the thing
// the host drives over vsock to start/stop sandboxed workload containers
// ("cells"). Sandboxing itself (namespaces, cgroups, pivot_root, seccomp)
// is crun's job (see sandbox.go, ocibundle.go) - celld's own job is PID 1
// duties (reaper.go), the vsock control API (server.go), and plumbing OCI
// bundles together for crun to run.
package main

import "log"

func main() {
	if err := serve(); err != nil {
		log.Fatalf("celld: %v", err)
	}
}
