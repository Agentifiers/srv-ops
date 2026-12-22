// Package srvtest provides an in-memory srv control plane for tests.
package srvtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/Agentifiers/srv-ops/pkg/srv"
)

// Host is the ssh destination the fake answers control-plane commands on.
const Host = "srv"

// Fake emulates `ssh srv ...` and guest Tailscale SSH. Its Run method is an
// srv.Runner. Set the fields before the first command, or through Do.
type Fake struct {
	mu        sync.Mutex
	Instances map[string]srv.Instance
	Calls     [][]string
	// NewState is the state an instance has right after `srv new`.
	NewState string
	// FailNew makes `srv new` create a failed VM and exit non-zero.
	FailNew bool
	// GuestDown makes guest ssh fail.
	GuestDown bool
	// Front makes the fake answer like srv-front with one backend "a" in
	// front of Instances; HostDown adds a second, unreachable backend "b".
	Front    bool
	HostDown bool
	// Guest answers guest commands other than "true". It runs without the
	// fake's lock held, so it may block.
	Guest func(ctx context.Context, name string, stdin []byte, command string) ([]byte, error)
	// Before runs ahead of each control-plane command, without the fake's
	// lock held; an error replaces the command's result.
	Before func(ctx context.Context, args []string) error
}

// New returns a fake whose new instances are ready at once.
func New() *Fake {
	return &Fake{Instances: map[string]srv.Instance{}, NewState: srv.StateReady}
}

// Do runs f while no command is reading or changing the fake.
func (f *Fake) Do(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// CommandError is the error of a command that exited 1 with stderr.
func CommandError(args []string, stderr string) error {
	return &srv.CommandError{Args: args, Stderr: stderr, Err: errors.New("exit status 1")}
}

// Run is an srv.Runner.
func (f *Fake) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, append([]string{name}, args...))
	f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name != "ssh" {
		return nil, fmt.Errorf("unexpected binary %s", name)
	}
	if i := slices.Index(args, "--"); i > 0 && args[i-1] == Host {
		if f.Before != nil {
			if err := f.Before(ctx, args[i+1:]); err != nil {
				return nil, err
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.srvCmd(args[i+1:])
	}
	guest := strings.TrimPrefix(args[len(args)-2], "root@")
	f.mu.Lock()
	inst, ok := f.Instances[guest]
	down := f.GuestDown
	f.mu.Unlock()
	if down {
		return nil, CommandError(args, "connection refused")
	}
	if !ok {
		return nil, CommandError(args, "no such host")
	}
	if inst.State != srv.StateReady {
		return nil, CommandError(args, "connection timed out")
	}
	command := args[len(args)-1]
	if command == "true" {
		return nil, nil
	}
	if f.Guest == nil {
		return nil, fmt.Errorf("unexpected guest command %q", command)
	}
	return f.Guest(ctx, guest, stdin, command)
}

// srvCmd answers like srv-front when f.Front, else like a single backend.
func (f *Fake) srvCmd(args []string) ([]byte, error) {
	if !f.Front {
		return f.backendCmd(args)
	}
	if len(args) == 2 && args[0] == "--json" && args[1] == "list" {
		data, err := f.backendCmd(args)
		if err != nil {
			return nil, err
		}
		hosts := []string{fmt.Sprintf(`{"host":"a","data":%s}`, data)}
		if f.HostDown {
			hosts = append(hosts, `{"host":"b","error":"dial tcp 100.64.0.2:22: connection refused"}`)
		}
		return []byte(`{"hosts":[` + strings.Join(hosts, ",") + `]}`), nil
	}
	i := -1
	switch {
	case len(args) == 3 && args[0] == "--json" && args[1] == "inspect":
		i = 2
	case len(args) == 2 && (args[0] == "delete" || args[0] == "start" || args[0] == "stop"):
		i = 1
	}
	if i >= 0 {
		name, err := f.resolve(args[i])
		if err != nil {
			return nil, CommandError(args, err.Error())
		}
		args = slices.Clone(args)
		args[i] = name
	}
	return f.backendCmd(args)
}

// resolve mirrors srv-front: host/name goes to that host; a bare name needs
// every host to answer and exactly one match.
func (f *Fake) resolve(target string) (string, error) {
	if host, name, ok := strings.Cut(target, "/"); ok {
		if host != "a" {
			return "", fmt.Errorf("unknown host %q", host)
		}
		return name, nil
	}
	if f.HostDown {
		return "", fmt.Errorf("cannot resolve %s: host b: dial tcp 100.64.0.2:22: connection refused", target)
	}
	if _, ok := f.Instances[target]; !ok {
		return "", fmt.Errorf("name %q resolves to 0 hosts; use host/name", target)
	}
	return target, nil
}

func (f *Fake) backendCmd(args []string) ([]byte, error) {
	missing := func(cmd, name string) error {
		return CommandError(args, fmt.Sprintf("%s %s: instance %q does not exist\n", cmd, name, name))
	}
	switch {
	case len(args) == 2 && args[0] == "--json" && args[1] == "list":
		var parts []string
		for _, inst := range f.Instances {
			parts = append(parts, fmt.Sprintf(`{"name":%q,"state":%q,"tailscale_ip":%q}`, inst.Name, inst.State, inst.TailscaleIP))
		}
		return []byte(`{"instances":[` + strings.Join(parts, ",") + `]}`), nil
	case len(args) == 3 && args[0] == "--json" && args[1] == "inspect":
		inst, ok := f.Instances[args[2]]
		if !ok {
			return nil, missing("inspect", args[2])
		}
		return fmt.Appendf(nil, `{"instance":{"name":%q,"image":%q,"state":%q,"tailscale_ip":%q,"last_error":%q},"events":[]}`,
			inst.Name, inst.Image, inst.State, inst.TailscaleIP, inst.LastError), nil
	case args[0] == "new":
		name := args[1]
		if _, ok := f.Instances[name]; ok {
			return nil, CommandError(args, "already exists")
		}
		inst := srv.Instance{Name: name, Image: args[3], State: f.NewState, TailscaleIP: "100.64.0.9"}
		if f.FailNew {
			inst.State, inst.LastError = srv.StateFailed, "boom"
			f.Instances[name] = inst
			return nil, CommandError(args, "new failed")
		}
		f.Instances[name] = inst
		return nil, nil
	case len(args) == 2 && args[0] == "delete":
		if _, ok := f.Instances[args[1]]; !ok {
			return nil, missing("delete", args[1])
		}
		delete(f.Instances, args[1])
		return nil, nil
	case len(args) == 2 && (args[0] == "start" || args[0] == "stop"):
		inst, ok := f.Instances[args[1]]
		if !ok {
			return nil, missing(args[0], args[1])
		}
		want := map[string]string{"start": srv.StateReady, "stop": srv.StateStopped}[args[0]]
		if inst.State == want {
			return nil, CommandError(args, fmt.Sprintf("%s %s: instance %q is already %s\n", args[0], inst.Name, inst.Name, want))
		}
		inst.State = want
		f.Instances[args[1]] = inst
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected srv command %v", args)
}

// Count returns how many control-plane commands started with prefix.
func (f *Fake) Count(prefix ...string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.Calls {
		if i := slices.Index(c, "--"); i >= 0 && len(c[i+1:]) >= len(prefix) && slices.Equal(c[i+1:i+1+len(prefix)], prefix) {
			n++
		}
	}
	return n
}

// Called reports whether a control-plane command started with prefix.
func (f *Fake) Called(prefix ...string) bool { return f.Count(prefix...) > 0 }
