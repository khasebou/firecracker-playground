package main

import "sync"

// logBuffer captures a container's stdout/stderr, capped so a noisy or
// malicious workload can't exhaust vmdaemon's memory. It's the only way to
// see what happened inside a container: the guest's serial console
// doesn't reach the host (Firecracker only forwards it to a real TTY, and
// the orchestrator redirects Firecracker's stdout/stderr to a plain log
// file), so this is deliberately readable over
// the vsock API instead (GET /containers/{id}/logs).
type logBuffer struct {
	mu  sync.Mutex
	cap int
	buf []byte
}

func newLogBuffer(cap int) *logBuffer {
	return &logBuffer{cap: cap}
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	if over := len(l.buf) - l.cap; over > 0 {
		l.buf = l.buf[over:]
	}
	return len(p), nil
}

func (l *logBuffer) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]byte, len(l.buf))
	copy(out, l.buf)
	return out
}
