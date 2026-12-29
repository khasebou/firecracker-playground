package main

import (
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// reapChildren runs for the life of the process. As PID 1, vmdaemon inherits
// any descendant that gets orphaned (its original parent exited), and the
// kernel never reclaims a zombie until something calls wait() on it - so
// without this loop, every finished container's crun process would sit around
// as a zombie forever. guest/init's old target, guest/echo, never needed
// this because it never had children.
//
// This is the *only* thing that ever calls wait4 in vmdaemon. sandbox.go
// deliberately does not call cmd.Wait() after cmd.Start(): wait4(-1, ...)
// is indiscriminate, so a container's exit would race between this loop and an
// exec.Cmd's own Wait() both trying to reap the same pid, and whichever
// loses gets ECHILD. Centralizing reaping here and having sandbox.go
// register (pid -> *container) before the container can possibly exit means
// there's exactly one reaper, the way a real PID 1 has to work.
var (
	trackedMu sync.Mutex
	tracked   = map[int]*container{}
)

func trackPid(pid int, c *container) {
	trackedMu.Lock()
	tracked[pid] = c
	trackedMu.Unlock()
}

func reapChildren() {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGCHLD)
	reapAvailable()
	for range sigs {
		reapAvailable()
	}
}

func reapAvailable() {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if pid <= 0 || err != nil {
			return
		}
		trackedMu.Lock()
		c := tracked[pid]
		delete(tracked, pid)
		trackedMu.Unlock()
		if c != nil {
			c.markExited(status)
		}
		log.Printf("vmdaemon: reaped pid %d (status %v, tracked=%v)", pid, status, c != nil)
	}
}
