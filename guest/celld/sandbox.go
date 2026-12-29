package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/khasebou/firecracker-playground/internal/celldproto"
)

// crunBin/crunRoot/cellsDir are where celld keeps crun's own state and
// each cell's OCI bundle. Both live under /run (a tmpfs mounted in
// serve() - see server.go) since nothing here needs to survive a reboot.
const (
	crunBin  = "/bin/crun"
	crunRoot = "/run/celld/crun"
	cellsDir = "/run/celld/cells"

	defaultMemoryMaxBytes = 64 * 1024 * 1024 // 64MiB
	defaultPidsMax        = 32
)

var errContainerNotFound = errors.New("container not found")
var errContainerExists = errors.New("container already exists")

// container is celld's record of one running cell. pid is crun's own
// "run" process, not the workload's pid inside the container - crun run
// blocks for the container's whole lifetime and exits when it does, so
// tracking crun's pid is equivalent to tracking the cell itself, and
// it's what reaper.go needs to know which *container to mark exited.
type container struct {
	id        string
	bundleDir string
	rootfsDir string
	pid       int
	logs      *logBuffer
	done      chan struct{}

	mu       sync.Mutex
	exited   bool
	exitStat syscall.WaitStatus
}

func (c *container) markExited(status syscall.WaitStatus) {
	c.mu.Lock()
	c.exited = true
	c.exitStat = status
	c.mu.Unlock()
	close(c.done)
}

type sandboxManager struct {
	mu         sync.Mutex
	containers map[string]*container
}

var sandboxes = &sandboxManager{containers: make(map[string]*container)}

func (s *sandboxManager) Get(id string) (*container, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.containers[id]
	return c, ok
}

// Start mounts the cell's workload device read-only, writes an OCI bundle
// for it (see ocibundle.go), and execs crun as the tracked child - see
// reaper.go for why this is the *only* thing that calls wait() on it.
// crun itself handles namespaces, cgroup placement, pivot_root, and the
// seccomp profile; celld's job here is just plumbing the bundle together.
func (s *sandboxManager) Start(spec celldproto.ContainerSpec) (celldproto.ContainerInfo, error) {
	if spec.ID == "" {
		spec.ID = newContainerID()
	}
	if len(spec.Cmd) == 0 {
		return celldproto.ContainerInfo{}, errors.New("cmd is required")
	}
	if spec.Device == "" {
		return celldproto.ContainerInfo{}, errors.New("device is required")
	}

	s.mu.Lock()
	if _, exists := s.containers[spec.ID]; exists {
		s.mu.Unlock()
		return celldproto.ContainerInfo{}, errContainerExists
	}
	s.mu.Unlock()

	bundleDir := filepath.Join(cellsDir, spec.ID)
	rootfsDir := filepath.Join(bundleDir, "rootfs")
	if err := os.MkdirAll(rootfsDir, 0o755); err != nil {
		return celldproto.ContainerInfo{}, fmt.Errorf("create bundle dir: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(bundleDir)
		}
	}()

	if err := syscall.Mount(spec.Device, rootfsDir, "ext4", syscall.MS_RDONLY, ""); err != nil {
		return celldproto.ContainerInfo{}, fmt.Errorf("mount %s: %w", spec.Device, err)
	}
	defer func() {
		if !ok {
			_ = syscall.Unmount(rootfsDir, 0)
		}
	}()

	if err := buildBundle(bundleDir, rootfsDir, spec); err != nil {
		return celldproto.ContainerInfo{}, fmt.Errorf("write OCI bundle: %w", err)
	}

	logs := newLogBuffer(64 * 1024)
	cmd := exec.Command(crunBin, "--root", crunRoot, "run", "--bundle", bundleDir, spec.ID)
	cmd.Stdout = logs
	cmd.Stderr = logs

	c := &container{id: spec.ID, bundleDir: bundleDir, rootfsDir: rootfsDir, logs: logs, done: make(chan struct{})}

	if err := cmd.Start(); err != nil {
		return celldproto.ContainerInfo{}, fmt.Errorf("start crun: %w", err)
	}
	c.pid = cmd.Process.Pid
	trackPid(c.pid, c) // before any possible exit - see reaper.go

	s.mu.Lock()
	s.containers[spec.ID] = c
	s.mu.Unlock()

	ok = true
	return celldproto.ContainerInfo{ID: spec.ID, Pid: c.pid}, nil
}

// Stop asks crun to kill the actual container process (not celld's
// tracked crun-run pid directly - crun run's own foreground loop needs to
// observe the container exit to do its normal cleanup), waits briefly for
// the reaper to mark it exited, then force-deletes crun's state and tears
// down the mount/bundle. Mirrors Manager.teardown's "best-effort, run to
// completion" shape on the host side.
func (s *sandboxManager) Stop(id string) error {
	s.mu.Lock()
	c, ok := s.containers[id]
	if ok {
		delete(s.containers, id)
	}
	s.mu.Unlock()
	if !ok {
		return errContainerNotFound
	}

	_ = exec.Command(crunBin, "--root", crunRoot, "kill", id, "KILL").Run()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
	_ = exec.Command(crunBin, "--root", crunRoot, "delete", "--force", id).Run()
	_ = syscall.Unmount(c.rootfsDir, 0)
	return os.RemoveAll(c.bundleDir)
}

func newContainerID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
