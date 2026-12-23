package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

// Client calls the daemon's API over its socket.
type Client struct {
	http *http.Client
}

// NewClient returns a client for the daemon at socket.
func NewClient(socket string) *Client {
	return &Client{&http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		},
	}}}
}

// Call sends body, if not nil, and decodes the answer into result, if not nil.
func (c *Client) Call(ctx context.Context, method, path string, body, result any) error {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://srv-openbot"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("is the srv-openbot daemon running? %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var eb ErrorBody
		if err := json.NewDecoder(resp.Body).Decode(&eb); err != nil || eb.Error == "" {
			return errors.New(resp.Status)
		}
		return errors.New(eb.Error)
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return fmt.Errorf("malformed answer from the srv-openbot daemon: %w", err)
	}
	return nil
}

// Ensure returns a ready sandbox, or nil if the thread runs on this host. Any
// other answer is an error, so that a caller cannot mistake it for "local".
func (c *Client) Ensure(ctx context.Context, req EnsureRequest) (*View, error) {
	var resp Ensured
	if err := c.Call(ctx, http.MethodPost, "/v1/sandboxes/ensure", req, &resp); err != nil {
		return nil, err
	}
	switch {
	case resp.Mode == "local" && resp.Sandbox == nil:
		return nil, nil
	case resp.Mode == "vm" && resp.Sandbox != nil && sandboxIDRE.MatchString(resp.Sandbox.ID) && resp.Sandbox.VM == resp.Sandbox.ID:
		return resp.Sandbox, nil
	}
	return nil, fmt.Errorf("malformed answer from the srv-openbot daemon: mode %q", resp.Mode)
}

func leasePath(id, leaseID string) string {
	return "/v1/sandboxes/" + url.PathEscape(id) + "/leases/" + url.PathEscape(leaseID)
}

// Lease creates or renews a lease.
func (c *Client) Lease(ctx context.Context, id, leaseID string, ttl time.Duration) error {
	return c.Call(ctx, http.MethodPut, leasePath(id, leaseID), LeaseRequest{TTLSeconds: int64(ttl / time.Second)}, nil)
}

// Unlease drops a lease.
func (c *Client) Unlease(ctx context.Context, id, leaseID string) error {
	return c.Call(ctx, http.MethodDelete, leasePath(id, leaseID), nil, nil)
}
