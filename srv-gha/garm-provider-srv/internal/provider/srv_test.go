package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	commonParams "github.com/cloudbase/garm-provider-common/params"
)

func TestMapStatus(t *testing.T) {
	tests := map[string]commonParams.InstanceStatus{
		"ready":            commonParams.InstanceRunning,
		"stopped":          commonParams.InstanceStopped,
		"stopping":         commonParams.InstanceStopped,
		"failed":           commonParams.InstanceError,
		"provisioning":     commonParams.InstanceStatusUnknown,
		"awaiting-tailnet": commonParams.InstanceStatusUnknown,
		"deleting":         commonParams.InstanceStatusUnknown,
		"something-new":    commonParams.InstanceStatusUnknown,
	}
	for state, want := range tests {
		if got := MapStatus(state); got != want {
			t.Errorf("MapStatus(%q) = %q, want %q", state, got, want)
		}
		// GARM v0.2.1 ValidateResult only accepts these four.
		switch MapStatus(state) {
		case commonParams.InstanceRunning, commonParams.InstanceStopped,
			commonParams.InstanceError, commonParams.InstanceStatusUnknown:
		default:
			t.Errorf("MapStatus(%q) is not a status GARM accepts from providers", state)
		}
	}
}

// fakeSrv emulates `ssh srv ...` and guest Tailscale SSH for tests.
type fakeSrv struct {
	mu        sync.Mutex
	instances map[string]SrvInstance
	calls     [][]string
	// newState is the state an instance has right after `srv new`.
	newState string
	// failNew makes `srv new` create a failed VM and exit non-zero.
	failNew bool
	// guestDown makes guest ssh fail.
	guestDown bool
	installs  map[string][]byte
	// front makes the fake answer like srv-front with one backend "a" in
	// front of instances; hostDown adds a second, unreachable backend "b".
	front    bool
	hostDown bool
}

func newFakeSrv() *fakeSrv {
	return &fakeSrv{instances: map[string]SrvInstance{}, newState: srvStateReady, installs: map[string][]byte{}}
}

func cmdErr(args []string, stderr string) error {
	return &CommandError{Args: args, Stderr: stderr, Err: errors.New("exit status 1")}
}

func (f *fakeSrv) run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{name}, args...))
	if name != "ssh" {
		return nil, fmt.Errorf("unexpected binary %s", name)
	}
	if i := slices.Index(args, "--"); i >= 0 && args[i-1] == "srv" {
		return f.srvCmd(args[i+1:])
	}
	host := args[len(args)-2]
	id := strings.TrimPrefix(host, "root@")
	if f.guestDown {
		return nil, cmdErr(args, "connection refused")
	}
	if _, ok := f.instances[id]; !ok {
		return nil, cmdErr(args, "no such host")
	}
	if remote := args[len(args)-1]; remote != "true" {
		if !strings.Contains(remote, "systemd-run --unit=garm-runner-install --collect bash /run/garm/runner-install.sh") {
			return nil, fmt.Errorf("unexpected guest command %q", remote)
		}
		f.installs[id] = stdin
	}
	return nil, nil
}

// srvCmd answers like srv-front when f.front, else like a single backend.
func (f *fakeSrv) srvCmd(args []string) ([]byte, error) {
	if !f.front {
		return f.backendCmd(args)
	}
	if len(args) == 2 && args[0] == "--json" && args[1] == "list" {
		data, err := f.backendCmd(args)
		if err != nil {
			return nil, err
		}
		hosts := []string{fmt.Sprintf(`{"host":"a","data":%s}`, data)}
		if f.hostDown {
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
			return nil, cmdErr(args, err.Error())
		}
		args = slices.Clone(args)
		args[i] = name
	}
	return f.backendCmd(args)
}

// resolve mirrors srv-front: host/name goes to that host; a bare name needs
// every host to answer and exactly one match.
func (f *fakeSrv) resolve(target string) (string, error) {
	if host, name, ok := strings.Cut(target, "/"); ok {
		if host != "a" {
			return "", fmt.Errorf("unknown host %q", host)
		}
		return name, nil
	}
	if f.hostDown {
		return "", fmt.Errorf("cannot resolve %s: host b: dial tcp 100.64.0.2:22: connection refused", target)
	}
	if _, ok := f.instances[target]; !ok {
		return "", fmt.Errorf("name %q resolves to 0 hosts; use host/name", target)
	}
	return target, nil
}

func (f *fakeSrv) backendCmd(args []string) ([]byte, error) {
	missing := func(cmd, name string) error {
		return cmdErr(args, fmt.Sprintf("%s %s: instance %q does not exist\n", cmd, name, name))
	}
	switch {
	case len(args) == 2 && args[0] == "--json" && args[1] == "list":
		var parts []string
		for _, inst := range f.instances {
			parts = append(parts, fmt.Sprintf(`{"name":%q,"state":%q,"tailscale_ip":%q}`, inst.Name, inst.State, inst.TailscaleIP))
		}
		return []byte(`{"instances":[` + strings.Join(parts, ",") + `]}`), nil
	case len(args) == 3 && args[0] == "--json" && args[1] == "inspect":
		inst, ok := f.instances[args[2]]
		if !ok {
			return nil, missing("inspect", args[2])
		}
		return fmt.Appendf(nil, `{"instance":{"name":%q,"image":%q,"state":%q,"tailscale_ip":%q,"last_error":%q},"events":[]}`,
			inst.Name, inst.Image, inst.State, inst.TailscaleIP, inst.LastError), nil
	case args[0] == "new":
		name := args[1]
		if _, ok := f.instances[name]; ok {
			return nil, cmdErr(args, "already exists")
		}
		inst := SrvInstance{Name: name, Image: args[3], State: f.newState, TailscaleIP: "100.64.0.9"}
		if f.failNew {
			inst.State, inst.LastError = srvStateFailed, "boom"
			f.instances[name] = inst
			return nil, cmdErr(args, "new failed")
		}
		f.instances[name] = inst
		return nil, nil
	case len(args) == 2 && args[0] == "delete":
		if _, ok := f.instances[args[1]]; !ok {
			return nil, missing("delete", args[1])
		}
		delete(f.instances, args[1])
		return nil, nil
	case len(args) == 2 && (args[0] == "start" || args[0] == "stop"):
		inst, ok := f.instances[args[1]]
		if !ok {
			return nil, missing(args[0], args[1])
		}
		inst.State = map[string]string{"start": srvStateReady, "stop": srvStateStopped}[args[0]]
		f.instances[args[1]] = inst
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected srv command %v", args)
}

func (f *fakeSrv) called(prefix ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if i := slices.Index(c, "--"); i >= 0 && len(c[i+1:]) >= len(prefix) && slices.Equal(c[i+1:i+1+len(prefix)], prefix) {
			return true
		}
	}
	return false
}

func TestSrvInspectAndNotFound(t *testing.T) {
	f := newFakeSrv()
	f.instances["gha-1"] = SrvInstance{Name: "gha-1", State: "ready", TailscaleIP: "100.64.0.1"}
	s := NewSrv("srv", f.run, nil)
	inst, err := s.Inspect(context.Background(), "gha-1")
	if err != nil || inst.State != "ready" || inst.TailscaleIP != "100.64.0.1" {
		t.Fatalf("Inspect = %+v, %v", inst, err)
	}
	if _, err := s.Inspect(context.Background(), "gha-2"); !errors.Is(err, errSrvNotFound) {
		t.Fatalf("Inspect missing = %v", err)
	}
	if err := s.Delete(context.Background(), "gha-2"); !errors.Is(err, errSrvNotFound) {
		t.Fatalf("Delete missing = %v", err)
	}
	// Other failures are not mistaken for not-found.
	other := NewSrv("srv", func(context.Context, []byte, string, ...string) ([]byte, error) {
		return nil, cmdErr(nil, "ssh: connect to host srv port 22: Connection refused")
	}, nil)
	if _, err := other.Inspect(context.Background(), "gha-1"); err == nil || errors.Is(err, errSrvNotFound) {
		t.Fatalf("Inspect on ssh failure = %v", err)
	}
}

// Fan-out requests (list, bare names) from any number of concurrent callers
// never exceed the slot count at srv-front, and host/name requests are not
// held up behind them.
func TestSrvFanoutBounded(t *testing.T) {
	f := newFakeSrv()
	f.front = true
	f.instances["gha-1"] = SrvInstance{Name: "gha-1", State: "ready"}
	var mu sync.Mutex
	inFlight, peak := 0, 0
	run := func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		return f.run(ctx, stdin, name, args...)
	}
	store := NewStore(t.TempDir())
	const slots = 2
	gate := func(ctx context.Context) (func(), error) {
		l, err := store.Slot(ctx, slots)
		if err != nil {
			return nil, err
		}
		return l.Unlock, nil
	}
	s := NewSrv("srv", run, gate)

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 12 {
		wg.Go(func() {
			var err error
			if i%2 == 0 {
				_, err = s.List(context.Background())
			} else {
				_, err = s.Inspect(context.Background(), "gha-1")
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if peak > slots {
		t.Fatalf("%d fan-out requests in flight, want at most %d", peak, slots)
	}

	// All slots taken: a bare name waits (and gives up with its context),
	// host/name goes through.
	for i := range slots {
		l, ok, err := store.TryLock(fmt.Sprintf("fanout-%d", i))
		if err != nil || !ok {
			t.Fatalf("taking slot %d: ok=%v err=%v", i, ok, err)
		}
		defer l.Unlock()
	}
	if _, err := s.Inspect(context.Background(), Target("gha-1", "a")); err != nil {
		t.Fatalf("Inspect a/gha-1 with slots full = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := s.Delete(ctx, "gha-1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete bare name with slots full = %v, want deadline exceeded", err)
	}
	if f.called("delete") {
		t.Fatal("bare-name delete reached srv-front while every slot was held")
	}
}

func TestSrvBehindFrontend(t *testing.T) {
	ctx := context.Background()
	f := newFakeSrv()
	f.front = true
	f.instances["gha-1"] = SrvInstance{Name: "gha-1", State: "ready", TailscaleIP: "100.64.0.1"}
	s := NewSrv("srv", f.run, nil)

	insts, err := s.List(ctx)
	if err != nil || len(insts) != 1 || insts[0].Name != "gha-1" || insts[0].Host != "a" {
		t.Fatalf("List = %+v, %v", insts, err)
	}
	if host, err := s.Locate(ctx, "gha-1"); err != nil || host != "a" {
		t.Fatalf("Locate = %q, %v", host, err)
	}
	if inst, err := s.Inspect(ctx, Target("gha-1", "a")); err != nil || inst.State != "ready" {
		t.Fatalf("Inspect a/gha-1 = %+v, %v", inst, err)
	}
	// Every host answered and none has it: definite absence.
	if _, err := s.Inspect(ctx, "gha-2"); !errors.Is(err, errSrvNotFound) {
		t.Fatalf("Inspect missing bare name = %v", err)
	}
	if _, err := s.Inspect(ctx, Target("gha-2", "a")); !errors.Is(err, errSrvNotFound) {
		t.Fatalf("Inspect missing a/gha-2 = %v", err)
	}

	// An unreachable host never reads as an empty or smaller inventory, and a
	// bare name that cannot be resolved is not "does not exist".
	f.hostDown = true
	if insts, err := s.List(ctx); err == nil {
		t.Fatalf("List with a host down = %+v, want error", insts)
	}
	if _, err := s.Inspect(ctx, "gha-1"); err == nil || errors.Is(err, errSrvNotFound) {
		t.Fatalf("Inspect bare name with a host down = %v, want non-not-found error", err)
	}
	if inst, err := s.Inspect(ctx, Target("gha-1", "a")); err != nil || inst.Name != "gha-1" {
		t.Fatalf("Inspect a/gha-1 with b down = %+v, %v", inst, err)
	}
}
