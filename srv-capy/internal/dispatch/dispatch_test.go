package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
	"github.com/Agentifiers/srv-ops/pkg/srv/srvtest"
)

const sandbox = "sbx_Test-1"

type dock struct {
	t    *testing.T
	fake *srvtest.Fake
	d    *Dispatcher
	// guest is what the VMs' disks hold: whether each has a container.
	guest map[string]bool
	stdin string
}

func newDock(t *testing.T) *dock {
	k := &dock{t: t, fake: srvtest.New(), guest: map[string]bool{}}
	k.fake.Front = true
	k.fake.Guest = func(_ context.Context, addr string, stdin []byte, command string) ([]byte, error) {
		if command != guestCommand {
			return nil, fmt.Errorf("unexpected guest command %q", command)
		}
		k.stdin = string(stdin)
		if k.guest[addr] {
			return []byte("existing\n"), nil
		}
		k.guest[addr] = true
		return []byte("created\n"), nil
	}
	// Guests are reached by address, which the fake keys by name.
	run := func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
		for i, a := range args {
			if a == "root@100.64.0.9" {
				args = slices.Clone(args)
				args[i] = "root@" + vmName(sandbox)
			}
		}
		return k.fake.Run(ctx, stdin, name, args...)
	}
	k.d = New(Config{Host: srvtest.Host, Image: "capy-dock", Disk: "60G", StateDir: t.TempDir(), Poll: time.Millisecond}, run)
	return k
}

func (k *dock) op(operation string, vars ...string) (string, error) {
	k.t.Helper()
	env := map[string]string{
		"CAPY_DOCK_OPERATION": operation, "CAPY_DOCK_ID": "dock1", "CAPY_SANDBOX_ID": sandbox,
		"CAPY_DOCK_IMAGE": "img", "CAPY_GATEWAY": "https://gw/sandbox", "CAPY_SANDBOX_TOKEN": "secret-token",
		"CAPY_DOCK_DOCKER": "off",
	}
	for _, v := range vars {
		name, value, _ := strings.Cut(v, "=")
		env[name] = value
	}
	out, err := k.d.Run(context.Background(), RequestFromEnv(func(n string) string { return env[n] }))
	if out == nil {
		return "", err
	}
	data, jerr := json.Marshal(out)
	if jerr != nil {
		k.t.Fatal(jerr)
	}
	return string(data), err
}

func (k *dock) want(wantOut, operation string, vars ...string) {
	k.t.Helper()
	if out, err := k.op(operation, vars...); err != nil || out != wantOut {
		k.t.Fatalf("%s = %s, %v; want %s", operation, out, err, wantOut)
	}
}

func (k *dock) setState(state string) {
	k.fake.Do(func() {
		inst := k.fake.Instances[vmName(sandbox)]
		inst.State = state
		k.fake.Instances[vmName(sandbox)] = inst
	})
}

const (
	created  = `{"exists":true,"running":true,"created":true,"isolated":true}`
	existing = `{"exists":true,"running":true,"created":false,"isolated":true}`
	gone     = `{"exists":false,"running":false}`
)

func TestLifecycle(t *testing.T) {
	k := newDock(t)
	k.want(created, "spawn", "CAPY_DOCK_CPUS=1.5", "CAPY_DOCK_MEMORY_MB=8192")
	if !k.fake.Called("new", vmName(sandbox), "--image", "capy-dock", "--cpus", "2", "--ram", "8704MiB", "--rootfs-size", "60G") {
		t.Fatalf("new: %v", k.fake.Calls)
	}
	k.want(`{"sandboxes":[{"sandbox":"sbx_Test-1","exists":true,"running":true,"isolated":true}]}`, "list")
	k.want(`{"sandboxes":[]}`, "list", "CAPY_DOCK_ID=other")
	k.want(`{"exists":true,"running":false,"isolated":true}`, "pause")
	k.want(`{"exists":true,"running":false,"isolated":true}`, "pause")
	out, err := k.op("status")
	var st Status
	if err != nil || json.Unmarshal([]byte(out), &st) != nil || !st.Exists || st.Running || st.FinishedAt == nil {
		t.Fatalf("status of a stopped sandbox = %s, %v", out, err)
	}
	k.want(existing, "spawn", "CAPY_SANDBOX_TOKEN=second-token")
	if !strings.Contains(k.stdin, "CAPY_SANDBOX_TOKEN=second-token\n") {
		t.Fatalf("a wake kept the old credentials: %s", k.stdin)
	}
	if n := k.fake.Count("new"); n != 1 {
		t.Fatalf("%d VMs created for one sandbox", n)
	}
	k.want(gone, "delete")
	k.want(gone, "delete")
	if out, err := k.op("status"); !errors.Is(err, ErrAbsent) || out != gone {
		t.Fatalf("status after delete = %s, %v", out, err)
	}
	k.want(`{"sandboxes":[]}`, "list")
}

func TestCredentialsStayOffCommandLines(t *testing.T) {
	k := newDock(t)
	k.want(created, "spawn")
	for _, c := range k.fake.Calls {
		if strings.Contains(strings.Join(c, " "), "secret-token") {
			t.Fatalf("token in %v", c)
		}
	}
	if _, err := k.op("spawn", "CAPY_SANDBOX_TOKEN=a\nCAPY_DOCK_IMAGE=evil"); err == nil {
		t.Fatal("a value with a line break reached the guest")
	}
}

// An unreachable host must never look like a missing sandbox: Capy would
// replace the sandbox with an empty one.
func TestUnreachableHostIsNotAbsence(t *testing.T) {
	k := newDock(t)
	k.fake.HostDown = true
	for _, op := range []string{"spawn", "status", "delete", "pause", "list"} {
		if out, err := k.op(op); err == nil || errors.Is(err, ErrAbsent) {
			t.Errorf("%s with a host down = %s, %v", op, out, err)
		}
	}
	if k.fake.Called("new") {
		t.Fatal("created a VM although a host with it may be down")
	}

	// A sandbox on a reachable host is not affected.
	k.fake.HostDown = false
	k.want(created, "spawn")
	k.fake.HostDown = true
	k.want(`{"exists":true,"running":false,"isolated":true}`, "pause")
	k.want(existing, "spawn")
	k.want(gone, "delete")
}

func TestLostRecordFindsTheVM(t *testing.T) {
	k := newDock(t)
	k.want(created, "spawn")
	k.d.store = store{t.TempDir()}
	k.want(existing, "spawn")
	if n := k.fake.Count("new"); n != 1 {
		t.Fatalf("%d VMs created", n)
	}
}

// The VM powers itself off when the agent exits, so a wake can arrive while it
// is going down.
func TestWakeDuringPoweroff(t *testing.T) {
	k := newDock(t)
	k.want(created, "spawn")
	guest := k.fake.Guest
	calls := 0
	k.fake.Guest = func(ctx context.Context, addr string, stdin []byte, command string) ([]byte, error) {
		if calls++; calls == 1 {
			k.setState(srv.StateStopped)
			return nil, exitError(t, guestStopping)
		}
		return guest(ctx, addr, stdin, command)
	}
	k.want(existing, "spawn")
	if calls != 2 || !k.fake.Called("start") {
		t.Fatalf("guest calls = %d, started = %v", calls, k.fake.Called("start"))
	}
}

func TestSpawnFailures(t *testing.T) {
	t.Run("guest", func(t *testing.T) {
		k := newDock(t)
		k.fake.Guest = func(context.Context, string, []byte, string) ([]byte, error) { return nil, exitError(t, 1) }
		if out, err := k.op("spawn"); err == nil {
			t.Fatalf("spawn = %s", out)
		}
	})
	t.Run("failed create is cleaned up and can be retried", func(t *testing.T) {
		k := newDock(t)
		k.fake.FailNew = true
		if out, err := k.op("spawn"); err == nil {
			t.Fatalf("spawn = %s", out)
		}
		if len(k.fake.Instances) != 0 {
			t.Fatalf("left %v", k.fake.Instances)
		}
		k.fake.FailNew = false
		k.want(created, "spawn")
	})
	t.Run("no memory for a wake", func(t *testing.T) {
		k := newDock(t)
		k.want(created, "spawn")
		k.setState(srv.StateStopped)
		k.fake.Before = func(_ context.Context, args []string) error {
			if args[0] == "start" {
				return srvtest.CommandError(args, "insufficient host memory")
			}
			return nil
		}
		if _, err := k.op("spawn"); err == nil || !strings.Contains(err.Error(), "insufficient host memory") {
			t.Fatalf("err = %v", err)
		}
		if k.fake.Count("new") != 1 {
			t.Fatal("replaced a sandbox that could not start")
		}
	})
	t.Run("Docker inside sandboxes", func(t *testing.T) {
		k := newDock(t)
		if _, err := k.op("spawn", "CAPY_DOCK_DOCKER=sysbox"); err == nil || len(k.fake.Calls) != 0 {
			t.Fatalf("err = %v, calls = %v", err, k.fake.Calls)
		}
	})
}

func TestOptionalOperations(t *testing.T) {
	k := newDock(t)
	for _, op := range []string{"commit", "image_list", "image_delete"} {
		if _, err := k.op(op); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %v", op, err)
		}
	}
	k.want("", "renew")
	if _, err := k.op("explode"); err == nil {
		t.Error("unknown operation succeeded")
	}
}

func exitError(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	if err == nil {
		t.Fatal("no exit error")
	}
	return &srv.CommandError{Args: []string{"ssh"}, Err: err}
}
