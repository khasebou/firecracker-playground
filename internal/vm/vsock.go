package vm

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/khasebou/firecracker-playground/internal/vmdaemonproto"
)

// dialVsock reaches vmdaemon inside a VM. Firecracker's vsock device is a
// userspace proxy: the "real" socket is a Unix socket on the host
// (configured via PUT /vsock {uds_path}), and the host side of a
// guest-ward connection is opened by connecting to that UDS and sending an
// ASCII handshake - "CONNECT <port>\n" - naming the AF_VSOCK port inside
// the guest to connect to. Firecracker replies "OK <host-side-port>\n" and
// from then on the connection is a raw byte stream proxied straight to
// whatever vmdaemon's vsock listener on that port does with it. This never
// touches the tap network, so it stays reachable even if a VM's IP
// networking is firewalled off or misconfigured.
func dialVsock(ctx context.Context, udsPath string, port uint32) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", udsPath)
	if err != nil {
		return nil, fmt.Errorf("dial vsock uds %s: %w", udsPath, err)
	}

	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
		conn.Close()
		return nil, fmt.Errorf("send vsock CONNECT: %w", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("read vsock CONNECT ack: %w", err)
	}
	if !strings.HasPrefix(line, "OK ") {
		conn.Close()
		return nil, fmt.Errorf("vsock CONNECT to port %d refused: %s", port, strings.TrimSpace(line))
	}
	return conn, nil
}

// newVMDaemonHTTPClient builds an http.Client that speaks to vmdaemon's HTTP
// server over the vsock UDS, the same trick newUnixHTTPClient uses for the
// Firecracker API socket in network.go.
func newVMDaemonHTTPClient(udsPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialVsock(ctx, udsPath, vmdaemonproto.VsockPort)
			},
		},
	}
}

// waitVMDaemonHealthy polls vmdaemon's /healthz over vsock until it answers 200
// OK, the vsock equivalent of waitHealthy in network.go. vmdaemon's listener
// only exists once the guest kernel has brought up the vmw_vsock/
// virtio_transport modules and vmdaemon has called vsock.Listen, so this has
// the same "poll past the gap between InstanceStart and guest userspace
// being ready" job the IP health check had.
func waitVMDaemonHealthy(ctx context.Context, udsPath string) error {
	client := newVMDaemonHTTPClient(udsPath)
	client.Timeout = 300 * time.Millisecond
	url := "http://vmdaemon" + vmdaemonproto.HealthPath
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
