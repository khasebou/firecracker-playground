package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"

	"github.com/khasebou/firecracker-playground/internal/networkd"
)

// networkdClient talks to networkd's slot API over its Unix socket - same
// "plain HTTP over a UDS" shape as the Firecracker API client in
// firecracker.go, just a different socket.
type networkdClient struct {
	httpClient *http.Client
}

func newNetworkdClient(socketPath string) *networkdClient {
	return &networkdClient{
		httpClient: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
				},
			},
		},
	}
}

func (c *networkdClient) AcquireSlot(ctx context.Context) (networkd.SlotInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://networkd/slots/acquire", nil)
	if err != nil {
		return networkd.SlotInfo{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return networkd.SlotInfo{}, fmt.Errorf("acquire network slot: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return networkd.SlotInfo{}, fmt.Errorf("acquire network slot: status %d", resp.StatusCode)
	}
	var info networkd.SlotInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return networkd.SlotInfo{}, fmt.Errorf("decode slot info: %w", err)
	}
	return info, nil
}

func (c *networkdClient) ReleaseSlot(ctx context.Context, slotID int) error {
	body, _ := json.Marshal(networkd.ReleaseRequest{SlotID: slotID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://networkd/slots/release", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("release network slot %d: %w", slotID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("release network slot %d: status %d", slotID, resp.StatusCode)
	}
	return nil
}
