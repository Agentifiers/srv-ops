// Package srv is a client for the srv control plane (a single srv backend or
// the srv-front multi-host frontend) over ssh, and for its guests over
// Tailscale SSH.
package srv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// srv instance states (vendor/srv internal/model).
const (
	StateProvisioning    = "provisioning"
	StateReady           = "ready"
	StateStopping        = "stopping"
	StateStopped         = "stopped"
	StateFailed          = "failed"
	StateAwaitingTailnet = "awaiting-tailnet"
	StateDeleting        = "deleting"
	StateDeleted         = "deleted"
)

// ErrNotFound reports that srv has no such instance.
var ErrNotFound = errors.New("srv instance does not exist")

// CommandError is a failed external command with its stderr.
type CommandError struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *CommandError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		return fmt.Sprintf("%s: %v", strings.Join(e.Args, " "), e.Err)
	}
	return fmt.Sprintf("%s: %v: %s", strings.Join(e.Args, " "), e.Err, msg)
}

func (e *CommandError) Unwrap() error { return e.Err }

// Runner executes a command with optional stdin and returns its stdout. A
// non-zero exit must surface as *CommandError so callers can inspect stderr.
type Runner func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)

// ExecRunner runs commands via os/exec.
func ExecRunner(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &CommandError{Args: append([]string{name}, args...), Stderr: stderr.String(), Err: err}
	}
	return stdout.Bytes(), nil
}

// Instance is the subset of srv's instance JSON its clients use. It matches
// both `--json inspect` (.instance) and `--json list` (.instances[]).
// Host is the srv-front host that reported the instance; it is empty when
// the client talks to a single backend.
type Instance struct {
	Name          string `json:"name"`
	Image         string `json:"image"`
	State         string `json:"state"`
	TailscaleName string `json:"tailscale_name"`
	TailscaleIP   string `json:"tailscale_ip"`
	LastError     string `json:"last_error"`
	// UpdatedAt is when srv last changed the instance, for a stopped one the
	// time it stopped. Only inspect reports it.
	UpdatedAt time.Time `json:"updated_at"`
	Host      string    `json:"-"`
}

// Target is the name srv commands address an instance by: host/name once the
// instance's srv-front host is known, else the bare name, which a single
// backend takes as is and srv-front resolves by asking every host.
func Target(name, host string) string {
	if host == "" {
		return name
	}
	return host + "/" + name
}

// Gate admits one fan-out request: it blocks until the caller may send it and
// returns the release, or fails once ctx is done.
type Gate func(ctx context.Context) (release func(), err error)

// Limit returns a gate that admits n requests at a time within this process.
func Limit(n int) Gate {
	slots := make(chan struct{}, n)
	release := func() { <-slots }
	return func(ctx context.Context) (func(), error) {
		select {
		case slots <- struct{}{}:
			return release, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for an srv fan-out slot: %w", ctx.Err())
		}
	}
}

// Client talks to the srv control plane over ssh.
type Client struct {
	host string
	run  Runner
	gate Gate
}

// NewClient returns a client for host. A non-nil gate is held around every
// request srv-front answers by asking all hosts (list and bare-name targets).
func NewClient(host string, run Runner, gate Gate) *Client {
	return &Client{host: host, run: run, gate: gate}
}

func (c *Client) cmd(ctx context.Context, args ...string) ([]byte, error) {
	sshArgs := append([]string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", c.host, "--"}, args...)
	return c.run(ctx, nil, "ssh", sshArgs...)
}

// fanoutCmd runs a request srv-front answers by running a full `list` on
// every backend. Ungated, many concurrent fan-outs pile onto the slowest
// backend until every request times out and is retried.
func (c *Client) fanoutCmd(ctx context.Context, args ...string) ([]byte, error) {
	if c.gate != nil {
		release, err := c.gate(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	return c.cmd(ctx, args...)
}

// targetCmd runs a request addressed to target: host/name goes straight to
// that host, a bare name is a fan-out.
func (c *Client) targetCmd(ctx context.Context, target string, args ...string) ([]byte, error) {
	if strings.Contains(target, "/") {
		return c.cmd(ctx, args...)
	}
	return c.fanoutCmd(ctx, args...)
}

// notFound maps a definite absence to ErrNotFound: a backend's "instance
// ... does not exist" (also when relayed by srv-front for host/name), or
// srv-front's "resolves to 0 hosts", which it reports only after every host
// answered. An unreachable host is an error, never absence.
func notFound(err error) error {
	var ce *CommandError
	if errors.As(err, &ce) && (strings.Contains(ce.Stderr, "does not exist") || strings.Contains(ce.Stderr, "resolves to 0 hosts")) {
		return fmt.Errorf("%w: %s", ErrNotFound, strings.TrimSpace(ce.Stderr))
	}
	return err
}

// Inspect returns ErrNotFound if srv does not know the instance. target is a
// name or host/name (see Target).
func (c *Client) Inspect(ctx context.Context, target string) (Instance, error) {
	out, err := c.targetCmd(ctx, target, "--json", "inspect", target)
	if err != nil {
		return Instance{}, notFound(err)
	}
	var resp struct {
		Instance Instance `json:"instance"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return Instance{}, fmt.Errorf("decoding srv inspect %s: %w", target, err)
	}
	return resp.Instance, nil
}

// List returns all non-deleted instances visible to us. The client's host may
// be a single backend ({"instances":[...]}) or srv-front ({"hosts":[{"host",
// "data":{"instances":[...]},"error"}]}); with srv-front every host must
// answer, because a missing host's instances would otherwise look deleted.
func (c *Client) List(ctx context.Context) ([]Instance, error) {
	out, err := c.fanoutCmd(ctx, "--json", "list")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Instances *[]Instance `json:"instances"`
		Hosts     []struct {
			Host  string `json:"host"`
			Error string `json:"error"`
			Data  struct {
				Instances *[]Instance `json:"instances"`
			} `json:"data"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("decoding srv list: %w", err)
	}
	switch {
	case resp.Instances != nil:
		return *resp.Instances, nil
	case len(resp.Hosts) > 0:
		var all []Instance
		for _, h := range resp.Hosts {
			if h.Error != "" || h.Host == "" || h.Data.Instances == nil {
				return nil, fmt.Errorf("srv list: incomplete inventory from host %q: %s", h.Host, h.Error)
			}
			for _, inst := range *h.Data.Instances {
				inst.Host = h.Host
				all = append(all, inst)
			}
		}
		return all, nil
	default:
		return nil, errors.New("srv list: response has neither instances nor hosts")
	}
}

// Locate returns the srv-front host holding name, or "" when the client talks
// to a single backend or name is not listed (yet).
func (c *Client) Locate(ctx context.Context, name string) (string, error) {
	insts, err := c.List(ctx)
	if err != nil {
		return "", err
	}
	for _, inst := range insts {
		if inst.Name == name {
			return inst.Host, nil
		}
	}
	return "", nil
}

// New creates and boots an instance. size holds the sizing arguments of
// `srv new` (--cpus, --ram, --rootfs-size).
func (c *Client) New(ctx context.Context, name, image string, size ...string) error {
	args := append([]string{"new", name, "--image", image}, size...)
	_, err := c.cmd(ctx, args...)
	return err
}

// Delete returns ErrNotFound if the instance does not exist.
func (c *Client) Delete(ctx context.Context, target string) error {
	_, err := c.targetCmd(ctx, target, "delete", target)
	return notFound(err)
}

func (c *Client) Start(ctx context.Context, target string) error {
	_, err := c.targetCmd(ctx, target, "start", target)
	return notFound(err)
}

func (c *Client) Stop(ctx context.Context, target string) error {
	_, err := c.targetCmd(ctx, target, "stop", target)
	return notFound(err)
}
