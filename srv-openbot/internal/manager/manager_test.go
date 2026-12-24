package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
	"github.com/Agentifiers/srv-ops/pkg/srv/srvtest"
)

// foreign is an unregistered VM present in every test; nothing may touch it.
const foreign = "ob-ffffffffffffffff"

// env is a daemon in front of a fake srv. Guest commands really run, in a
// directory per VM that stands in for its filesystem.
type env struct {
	t     *testing.T
	fake  *srvtest.Fake
	cfg   *Config
	m     *Manager
	api   *httptest.Server
	root  string
	clock *atomic.Int64

	mu sync.Mutex
	// before and guest, when set, run ahead of each srv or guest command.
	before func(ctx context.Context, args []string) error
	guest  func(ctx context.Context, vm, command string) error
	pipe   func() error
}

func newEnv(t *testing.T, edit func(*Config)) *env {
	t.Helper()
	cfg := &Config{
		SrvHost:      srvtest.Host,
		StateDir:     filepath.Join(t.TempDir(), "state"),
		Image:        "arch",
		CPUs:         4,
		RAM:          8 * 1024,
		Disk:         40 * 1024,
		IdleTimeout:  Duration{2 * time.Hour},
		Retention:    Duration{168 * time.Hour},
		MaxRunning:   60,
		DefaultMode:  ModeThread,
		ReadyTimeout: Duration{10 * time.Second},
	}
	if edit != nil {
		edit(cfg)
	}
	e := &env{t: t, cfg: cfg, fake: srvtest.New(), root: t.TempDir(), clock: new(atomic.Int64)}
	e.fake.Front = true
	e.fake.Instances[foreign] = srv.Instance{Name: foreign, State: srv.StateReady}
	e.fake.Before = func(ctx context.Context, args []string) error {
		if f := locked(&e.mu, func() func(context.Context, []string) error { return e.before }); f != nil {
			return f(ctx, args)
		}
		return nil
	}
	e.fake.Guest = func(ctx context.Context, vm string, stdin []byte, command string) ([]byte, error) {
		if f := locked(&e.mu, func() func(context.Context, string, string) error { return e.guest }); f != nil {
			if err := f(ctx, vm, command); err != nil {
				return nil, err
			}
		}
		return e.shell(ctx, stdin, e.local(vm, command))
	}
	bin := filepath.Join(e.root, "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "flock"), []byte("#!/bin/sh\n[ $# -gt 1 ] || exit 0\nshift\nexec \"$@\"\n"), 0o755)
	e.start()
	t.Cleanup(func() {
		e.stop()
		e.fake.Do(func() {
			if e.fake.Instances[foreign].State != srv.StateReady {
				t.Error("an unregistered VM was touched")
			}
		})
	})
	return e
}

func locked[T any](mu *sync.Mutex, f func() T) T {
	mu.Lock()
	defer mu.Unlock()
	return f()
}

func (e *env) hook(f func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f()
}

func (e *env) start() {
	e.t.Helper()
	m, err := New(e.cfg, e.fake.Run, e.copy, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		e.t.Fatal(err)
	}
	m.now = func() time.Time { return time.Now().Add(time.Duration(e.clock.Load())) }
	m.pollWait = 2 * time.Millisecond
	m.branchWait = 200 * time.Millisecond
	m.snapshotWait = 50 * time.Millisecond
	e.m, e.api = m, httptest.NewServer(m.Handler())
}

func (e *env) stop() {
	e.m.interrupt()
	e.api.Close()
	e.m.Close()
}

func (e *env) advance(d time.Duration) { e.clock.Add(int64(d)) }

func (e *env) path(vm string, elem ...string) string {
	return filepath.Join(append([]string{e.root, vm}, elem...)...)
}

// local maps the guest paths in command to vm's directory.
func (e *env) local(vm, command string) string {
	for _, p := range []string{"workspace", "state", "home"} {
		os.MkdirAll(e.path(vm, p), 0o755)
	}
	return strings.NewReplacer(
		"/workspace", e.path(vm, "workspace"),
		"/var/lib/srv-openbot", e.path(vm, "state"),
		"HOME=/root", "HOME="+e.path(vm, "home"),
		OMPDir, e.path(vm, "lib"),
		OMPPath, e.path(vm, "bin", "omp"),
	).Replace(command)
}

func (e *env) shell(ctx context.Context, stdin []byte, command string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "bash", "-o", "pipefail", "-c", command)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(e.root, "bin")+":"+os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &srv.CommandError{Args: []string{"ssh"}, Stderr: stderr.String(), Err: err}
	}
	return stdout.Bytes(), nil
}

// copy is the manager's Pipe.
func (e *env) copy(ctx context.Context, from, to []string) error {
	half := func(args []string) (string, error) {
		vm := strings.TrimPrefix(args[len(args)-2], "root@")
		if state := e.vm(vm); state != srv.StateReady {
			return "", fmt.Errorf("%s is %q during the copy", vm, state)
		}
		return e.local(vm, args[len(args)-1]), nil
	}
	src, err := half(from)
	if err != nil {
		return err
	}
	dst, err := half(to)
	if err != nil {
		return err
	}
	if _, err := e.shell(ctx, nil, src+" | "+dst); err != nil {
		return err
	}
	if f := locked(&e.mu, func() func() error { return e.pipe }); f != nil {
		return f()
	}
	return nil
}

// vm returns the VM's srv state, "" if it does not exist.
func (e *env) vm(name string) (state string) {
	e.fake.Do(func() { state = e.fake.Instances[name].State })
	return state
}

func (e *env) setVM(name, state string) {
	e.fake.Do(func() {
		inst := e.fake.Instances[name]
		inst.State = state
		e.fake.Instances[name] = inst
	})
}

// vms counts the VMs that exist beside the foreign one.
func (e *env) vms() (n int) {
	e.fake.Do(func() { n = len(e.fake.Instances) - 1 })
	return n
}

func (e *env) do(method, path string, body, result any) (int, string) {
	e.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	req, _ := http.NewRequest(method, e.api.URL+path, bytes.NewReader(data))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Error(err)
		return 0, ""
	}
	defer resp.Body.Close()
	data, _ = io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var eb ErrorBody
		if err := json.Unmarshal(data, &eb); err != nil || eb.Error == "" {
			e.t.Errorf("%s %s: status %d with body %q, want an error object", method, path, resp.StatusCode, data)
		}
		return resp.StatusCode, eb.Error
	}
	if result != nil {
		if err := json.Unmarshal(data, result); err != nil {
			e.t.Errorf("%s %s: %v in %q", method, path, err, data)
		}
	}
	return resp.StatusCode, ""
}

type ensured struct {
	Mode    string `json:"mode"`
	Sandbox *View  `json:"sandbox"`
}

// know lists a thread in the current snapshot unless it is there already.
func (e *env) know(agent, thread string, main bool) {
	e.m.mu.Lock()
	defer e.m.mu.Unlock()
	if !slices.ContainsFunc(e.m.threads["s1"], func(t Thread) bool { return t.ThreadID == thread }) {
		e.m.threads["s1"] = append(slices.Clone(e.m.threads["s1"]), Thread{AgentID: agent, ThreadID: thread, Main: main, State: "open"})
	}
}

func (e *env) tryEnsure(agent, thread string, main bool) (ensured, int, string) {
	e.t.Helper()
	e.know(agent, thread, main)
	return e.rawEnsure(agent, thread, main)
}

// rawEnsure is tryEnsure for a thread the daemon may not know.
func (e *env) rawEnsure(agent, thread string, main bool) (ensured, int, string) {
	e.t.Helper()
	var resp ensured
	status, msg := e.do("POST", "/v1/sandboxes/ensure", map[string]any{"serverId": "s1", "agentId": agent, "threadId": thread, "main": main}, &resp)
	return resp, status, msg
}

// ensure requires a ready VM for a thread that is not the main one.
func (e *env) ensure(agent, thread string) View {
	e.t.Helper()
	resp, status, msg := e.tryEnsure(agent, thread, false)
	if status != 200 || resp.Mode != "vm" || resp.Sandbox == nil {
		e.t.Fatalf("ensure %s/%s = %d %s %+v", agent, thread, status, msg, resp)
	}
	v := *resp.Sandbox
	if v.State != "ready" || e.vm(v.VM) != srv.StateReady {
		e.t.Fatalf("ensure %s/%s returned %+v with its VM %q", agent, thread, v, e.vm(v.VM))
	}
	return v
}

func (e *env) list() []ListedView {
	e.t.Helper()
	var resp Sandboxes
	if status, msg := e.do("GET", "/v1/sandboxes", nil, &resp); status != 200 {
		e.t.Fatalf("list = %d %s", status, msg)
	}
	return resp.Sandboxes
}

// only returns the one sandbox there is.
func (e *env) only() ListedView {
	e.t.Helper()
	l := e.list()
	if len(l) != 1 {
		e.t.Fatalf("sandboxes = %+v, want one", l)
	}
	return l[0]
}

func (e *env) lease(id, lease string, ttl int) int {
	e.t.Helper()
	status, _ := e.do("PUT", "/v1/sandboxes/"+id+"/leases/"+lease, map[string]int{"ttlSeconds": ttl}, nil)
	return status
}

func (e *env) must(want int, method, path string, body any) {
	e.t.Helper()
	if status, msg := e.do(method, path, body, nil); status != want {
		e.t.Fatalf("%s %s = %d %s, want %d", method, path, status, msg, want)
	}
}

func (e *env) snapshot(threads ...Thread) {
	e.t.Helper()
	if threads == nil {
		threads = []Thread{}
	}
	for i := range threads {
		if threads[i].State == "" {
			threads[i].State = "open"
		}
	}
	e.must(204, "PUT", "/v1/servers/s1/threads", map[string]any{"threads": threads})
}

func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	for range 2000 {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting until %s", what)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(data)
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "init.defaultBranch=main"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestConcurrentEnsureCreatesOneVM(t *testing.T) {
	e := newEnv(t, nil)
	e.before = func(_ context.Context, args []string) error {
		if args[0] == "new" {
			if _, err := os.Stat(filepath.Join(e.cfg.StateDir, args[1]+".json")); err != nil {
				t.Errorf("srv new ran before the record was written: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		return nil
	}
	ids := make([]string, 16)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			resp, status, msg := e.tryEnsure("a", "t1", i%2 == 0)
			if status != 200 || resp.Sandbox == nil {
				t.Errorf("ensure = %d %s", status, msg)
				return
			}
			ids[i] = resp.Sandbox.ID
		})
	}
	wg.Wait()
	if n := e.fake.Count("new"); n != 1 {
		t.Fatalf("srv new ran %d times", n)
	}
	v := e.only()
	for _, id := range ids {
		if id != v.ID {
			t.Fatalf("ensure returned %q, want %q", id, v.ID)
		}
	}
	want := ListedView{
		View:     View{ID: v.ID, VM: v.ID, Host: "a", State: "ready", SSHTarget: "root@" + v.ID, Workspace: "/workspace", PreviewHost: v.ID},
		ServerID: "s1", AgentID: "a", ThreadID: "t1", LastActiveAt: v.LastActiveAt,
	}
	if v != want || !sandboxIDRE.MatchString(v.ID) {
		t.Fatalf("sandbox = %+v, want %+v", v, want)
	}
	if !e.fake.Called("new", v.ID, "--image", "arch", "--cpus", "4", "--ram", "8G", "--rootfs-size", "40G") {
		t.Fatal("srv new did not get the configured shape")
	}
}

func TestClientDisconnectDoesNotAbortProvisioning(t *testing.T) {
	e := newEnv(t, nil)
	block := make(chan struct{})
	e.before = func(_ context.Context, args []string) error {
		if args[0] == "new" {
			<-block
		}
		return nil
	}
	e.know("a", "t1", false)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.api.URL+"/v1/sandboxes/ensure", strings.NewReader(`{"serverId":"s1","agentId":"a","threadId":"t1","main":false}`))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := http.DefaultClient.Do(req); err == nil {
			t.Error("cancelled request succeeded")
		}
	}()
	e.eventually("srv new runs", func() bool { return e.fake.Called("new") })
	cancel()
	<-done
	close(block)
	e.ensure("a", "t1")
	if n := e.fake.Count("new"); n != 1 {
		t.Fatalf("srv new ran %d times", n)
	}
}

func TestModes(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.DefaultMode = ModeLocal
		c.Agents = map[string]Agent{
			"local": {Mode: ModeLocal}, "agent": {Mode: ModeAgent}, "thread": {Mode: ModeThread}, "hybrid": {Mode: ModeHybrid},
		}
	})
	vm := func(agent, thread string, main bool) string {
		t.Helper()
		resp, status, msg := e.tryEnsure(agent, thread, main)
		if status != 200 {
			t.Fatalf("ensure %s/%s = %d %s", agent, thread, status, msg)
		}
		if resp.Mode == "local" {
			if resp.Sandbox != nil {
				t.Fatalf("local thread got sandbox %+v", resp.Sandbox)
			}
			return "local"
		}
		return resp.Sandbox.VM
	}
	for _, agent := range []string{"local", "unlisted"} {
		if got := vm(agent, "m", true); got != "local" {
			t.Errorf("%s main thread runs in %s", agent, got)
		}
	}
	for _, tt := range []struct {
		agent        string
		mainIsShared bool // main and x share a VM
		xIsY         bool // x and y share a VM
	}{{"agent", true, true}, {"thread", false, false}, {"hybrid", false, false}} {
		main, x, y := vm(tt.agent, "m-"+tt.agent, true), vm(tt.agent, "x-"+tt.agent, false), vm(tt.agent, "y-"+tt.agent, false)
		if slices.Contains([]string{main, x, y}, "local") || (main == x) != tt.mainIsShared || (x == y) != tt.xIsY {
			t.Errorf("%s: main %s, x %s, y %s", tt.agent, main, x, y)
		}
		if again := vm(tt.agent, "x-"+tt.agent, false); again != x {
			t.Errorf("%s: x moved from %s to %s", tt.agent, x, again)
		}
	}
	// A rotated main thread keeps the agent's VM in hybrid mode only.
	if vm("hybrid", "m-hybrid", true) != vm("hybrid", "m2-hybrid", true) {
		t.Error("hybrid: the agent's VM does not outlive a main thread")
	}
	if vm("thread", "m-thread", true) == vm("thread", "m2-thread", true) {
		t.Error("thread: two main threads share a VM")
	}
}

func TestEnsureRestartsStoppedVM(t *testing.T) {
	e := newEnv(t, nil)
	v := e.ensure("a", "t1")
	write(t, e.path(v.VM, "workspace", "work"), "kept")

	var stopped View
	if status, msg := e.do("POST", "/v1/sandboxes/"+v.ID+"/stop", nil, &stopped); status != 200 || stopped.State != "stopped" {
		t.Fatalf("stop = %d %s %+v", status, msg, stopped)
	}
	if e.vm(v.VM) != srv.StateStopped {
		t.Fatal("VM still runs")
	}
	if status := e.lease(v.ID, "l", 60); status != 409 {
		t.Fatalf("lease on a stopped sandbox = %d, want 409", status)
	}
	if got := e.ensure("a", "t1"); got.ID != v.ID {
		t.Fatalf("ensure returned %s, want %s", got.ID, v.ID)
	}
	// Stopped behind the daemon's back, such as in a host reboot.
	e.setVM(v.VM, srv.StateStopped)
	e.ensure("a", "t1")

	e.must(200, "POST", "/v1/sandboxes/"+v.ID+"/stop", nil)
	var resumed View
	if status, msg := e.do("POST", "/v1/sandboxes/"+v.ID+"/resume", nil, &resumed); status != 200 || resumed.State != "ready" {
		t.Fatalf("resume = %d %s %+v", status, msg, resumed)
	}
	if n := e.fake.Count("new"); n != 1 || read(e.path(v.VM, "workspace", "work")) != "kept" {
		t.Fatalf("srv new ran %d times; workspace file: %q", n, read(e.path(v.VM, "workspace", "work")))
	}
}

func TestLeaseBlocksReaping(t *testing.T) {
	e := newEnv(t, nil)
	v := e.ensure("a", "t1")
	e.m.sweep()
	if e.vm(v.VM) != srv.StateReady {
		t.Fatal("an active VM was reaped")
	}
	if status := e.lease(v.ID, "l1", 3*60*60); status != 200 {
		t.Fatalf("lease = %d", status)
	}
	// The lease holds past the idle timeout, across a daemon restart.
	e.stop()
	e.start()
	e.advance(150 * time.Minute)
	e.m.sweep()
	if e.vm(v.VM) != srv.StateReady {
		t.Fatal("a leased VM was reaped")
	}
	// The client crashed: the lease expires and nobody renews it.
	e.advance(31 * time.Minute)
	e.m.sweep()
	if e.vm(v.VM) != srv.StateStopped || e.only().State != "stopped" {
		t.Fatalf("an idle VM is %s after its lease expired", e.vm(v.VM))
	}

	// Releasing a lease counts as activity, and only that lease goes.
	e.ensure("a", "t1")
	e.lease(v.ID, "l1", 24*60*60)
	e.lease(v.ID, "l2", 24*60*60)
	for range 2 {
		e.must(204, "DELETE", "/v1/sandboxes/"+v.ID+"/leases/l1", nil)
	}
	e.must(204, "DELETE", "/v1/sandboxes/ob-0000000000000000/leases/l1", nil)
	e.advance(3 * time.Hour)
	e.m.sweep()
	if e.vm(v.VM) != srv.StateReady {
		t.Fatal("releasing one lease dropped the other")
	}
	e.must(204, "DELETE", "/v1/sandboxes/"+v.ID+"/leases/l2", nil)
	e.m.sweep()
	if e.vm(v.VM) != srv.StateReady {
		t.Fatal("reaped right after the last lease")
	}
	e.advance(2 * time.Hour)
	e.m.sweep()
	if e.vm(v.VM) != srv.StateStopped {
		t.Fatal("idle VM was not reaped")
	}
}

// A lease asked for while the VM is stopping waits, then learns the truth.
func TestLeaseWaitsForPendingStop(t *testing.T) {
	e := newEnv(t, nil)
	v := e.ensure("a", "t1")
	entered, proceed := make(chan struct{}), make(chan struct{})
	e.hook(func() {
		e.before = func(_ context.Context, args []string) error {
			if args[0] == "stop" {
				close(entered)
				<-proceed
			}
			return nil
		}
	})
	e.advance(3 * time.Hour)
	swept := make(chan struct{})
	go func() { e.m.sweep(); close(swept) }()
	<-entered
	got := make(chan int)
	go func() { got <- e.lease(v.ID, "l", 60) }()
	select {
	case status := <-got:
		t.Fatalf("lease = %d while the VM was stopping", status)
	case <-time.After(50 * time.Millisecond):
	}
	close(proceed)
	if status := <-got; status != 409 {
		t.Fatalf("lease after the stop = %d, want 409", status)
	}
	<-swept
	e.hook(func() { e.before = nil })
	e.ensure("a", "t1")
	if status := e.lease(v.ID, "l", 60); status != 200 {
		t.Fatalf("lease after ensure = %d", status)
	}
}

// Whichever of a lease and an idle stop comes first, a granted lease is on a
// running VM.
func TestLeaseRacesStop(t *testing.T) {
	e := newEnv(t, nil)
	granted := 0
	for i := range 60 {
		v := e.ensure("a", "t1")
		e.advance(3 * time.Hour)
		var wg sync.WaitGroup
		delay := time.Duration(i/2%10) * 100 * time.Microsecond
		wg.Go(func() {
			if i%2 == 0 {
				time.Sleep(delay)
			}
			e.m.sweep()
		})
		if i%2 == 1 {
			time.Sleep(delay)
		}
		status := e.lease(v.ID, "l", 60)
		if state := e.vm(v.VM); status == 200 && state != srv.StateReady {
			t.Fatalf("lease granted on a VM that is %s", state)
		}
		wg.Wait()
		switch state := e.vm(v.VM); {
		case status == 200 && state == srv.StateReady:
			granted++
			e.must(204, "DELETE", "/v1/sandboxes/"+v.ID+"/leases/l", nil)
		case status == 409 && state == srv.StateStopped:
		default:
			t.Fatalf("lease = %d with the VM %s", status, state)
		}
	}
	t.Logf("%d of 60 leases came first", granted)
}

func TestThreadMissingThenBack(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Agents = map[string]Agent{"h": {Mode: ModeHybrid}} })
	v := e.ensure("a", "t1")
	if resp, status, msg := e.tryEnsure("h", "m", true); status != 200 {
		t.Fatalf("ensure = %d %s %+v", status, msg, resp)
	}
	deleteAfter := func(agent string) *time.Time {
		t.Helper()
		for _, s := range e.list() {
			if s.AgentID == agent {
				return s.DeleteAfter
			}
		}
		t.Fatalf("no sandbox of agent %s", agent)
		return nil
	}
	t0, t1, m := Thread{AgentID: "a", ThreadID: "t0"}, Thread{AgentID: "a", ThreadID: "t1"}, Thread{AgentID: "h", ThreadID: "m", Main: true}
	e.snapshot(t0, t1, m)
	if deleteAfter("a") != nil || deleteAfter("h") != nil {
		t.Fatal("a present thread is scheduled for deletion")
	}
	e.snapshot(t0, m)
	first := deleteAfter("a")
	if first == nil || deleteAfter("h") != nil {
		t.Fatalf("deleteAfter: a %v, h %v", first, deleteAfter("h"))
	}
	if d := first.Sub(e.m.now()); d > 168*time.Hour || d < 167*time.Hour {
		t.Fatalf("deleteAfter is %s away", d)
	}
	// Repeating the snapshot does not push the date back.
	e.advance(100 * time.Hour)
	e.snapshot(t0, m)
	if got := deleteAfter("a"); got == nil || !got.Equal(*first) {
		t.Fatalf("deleteAfter moved from %v to %v", first, got)
	}
	e.snapshot(t1, m)
	e.advance(100 * time.Hour)
	e.m.sweep()
	if deleteAfter("a") != nil || e.ensure("a", "t1").ID != v.ID {
		t.Fatal("the thread came back but its sandbox did not stay")
	}
	// Another server's snapshot says nothing about ours.
	e.must(204, "PUT", "/v1/servers/s2/threads", map[string]any{"threads": []Thread{}})
	if deleteAfter("a") != nil {
		t.Fatal("another server's snapshot scheduled a deletion")
	}

	// Gone for good: a lease still delays the deletion.
	e.snapshot(t0, m)
	e.advance(168 * time.Hour)
	e.ensureLeased(v)
	e.snapshot(t0, m)
	e.advance(168*time.Hour + time.Minute)
	e.m.sweep()
	if e.vm(v.VM) != "" || e.only().AgentID != "h" {
		t.Fatalf("expired sandbox is still there: %+v", e.list())
	}
	// A shared VM goes only when the agent has no threads left.
	e.snapshot(Thread{AgentID: "h", ThreadID: "side"})
	if deleteAfter("h") != nil {
		t.Fatal("the agent's VM is scheduled for deletion while it has a thread")
	}
	e.snapshot()
	if deleteAfter("h") == nil {
		t.Fatal("the agent's VM outlives all of its threads")
	}
}

func TestDeletedAgentLosesItsVMsSoon(t *testing.T) {
	e := newEnv(t, nil)
	v1, v2, other := e.ensure("a", "t1"), e.ensure("a", "t2"), e.ensure("b", "t3")
	t1, t3 := Thread{AgentID: "a", ThreadID: "t1"}, Thread{AgentID: "b", ThreadID: "t3"}
	left := func(id string) time.Duration {
		t.Helper()
		for _, s := range e.list() {
			if s.ID == id {
				if s.DeleteAfter == nil {
					return 0
				}
				return s.DeleteAfter.Sub(e.m.now())
			}
		}
		t.Fatalf("no sandbox %s", id)
		return 0
	}
	e.snapshot(t1, t3)
	if left(v1.ID) != 0 || left(v2.ID) < 167*time.Hour {
		t.Fatalf("deleted thread: %s and %s left", left(v1.ID), left(v2.ID))
	}
	// Deleting the agent also shortens the wait of a thread deleted before.
	e.snapshot(t3)
	for _, v := range []View{v1, v2} {
		if d := left(v.ID); d <= 0 || d > agentGrace {
			t.Fatalf("a deleted agent's VM has %s left", d)
		}
	}
	// An agent that was only missed for a moment keeps its VM.
	e.snapshot(t1, t3)
	e.advance(agentGrace)
	e.m.sweep()
	if e.vm(v1.VM) == "" || left(v1.ID) != 0 {
		t.Fatal("the agent came back but its VM did not stay")
	}
	e.snapshot(t3)
	e.advance(agentGrace)
	e.ensureLeased(v1)
	e.m.sweep()
	if e.vm(v1.VM) != "" || e.vm(v2.VM) != "" || e.vm(other.VM) == "" {
		t.Fatalf("after the deletion of agent a: %+v", e.list())
	}
	// No threads at all looks like a lost profile.
	e.snapshot()
	if d := left(other.ID); d < 167*time.Hour {
		t.Fatalf("an empty list leaves a VM %s", d)
	}
}

// ensureLeased checks that a due deletion spares v while it is leased.
func (e *env) ensureLeased(v View) {
	e.t.Helper()
	if status := e.lease(v.ID, "l", 60); status != 200 {
		e.t.Fatalf("lease = %d", status)
	}
	e.m.sweep()
	if e.vm(v.VM) == "" {
		e.t.Fatal("a leased VM was deleted")
	}
	e.must(204, "DELETE", "/v1/sandboxes/"+v.ID+"/leases/l", nil)
}

func TestBadSnapshotChangesNothing(t *testing.T) {
	e := newEnv(t, nil)
	e.ensure("a", "t1")
	for _, body := range []any{
		map[string]any{},
		map[string]any{"threads": nil},
		map[string]any{"threads": []Thread{{AgentID: "a", ThreadID: "t2", State: "closed"}}},
		map[string]any{"threads": []Thread{{AgentID: "a", State: "open"}}},
	} {
		if status, _ := e.do("PUT", "/v1/servers/s1/threads", body, nil); status != 400 {
			t.Errorf("snapshot %v = %d, want 400", body, status)
		}
	}
	if d := e.only().DeleteAfter; d != nil {
		t.Fatalf("a rejected snapshot scheduled a deletion for %v", d)
	}
}

func TestArchivedStopsOnceUnleased(t *testing.T) {
	e := newEnv(t, nil)
	v := e.ensure("a", "t1")
	e.lease(v.ID, "l", 600)
	e.snapshot(Thread{AgentID: "a", ThreadID: "t1", State: "archived"})
	e.advance(5 * time.Minute)
	e.m.sweep()
	if e.vm(v.VM) != srv.StateReady {
		t.Fatal("a leased VM was stopped")
	}
	e.must(204, "DELETE", "/v1/sandboxes/"+v.ID+"/leases/l", nil)
	e.advance(archiveGrace)
	e.m.sweep()
	if e.vm(v.VM) != srv.StateStopped || e.only().DeleteAfter != nil {
		t.Fatalf("archived sandbox: VM %s, %+v", e.vm(v.VM), e.only())
	}
}

// crash replaces the daemon by one that starts from the state directory as it
// is now, as after a SIGKILL.
func (e *env) crash() {
	e.t.Helper()
	dir := filepath.Join(e.t.TempDir(), "state")
	if err := os.CopyFS(dir, os.DirFS(e.cfg.StateDir)); err != nil {
		e.t.Fatal(err)
	}
	e.stop()
	cfg := *e.cfg
	cfg.StateDir = dir
	e.cfg = &cfg
	e.start()
}

func TestCrashDuringProvisioningConverges(t *testing.T) {
	setup := filepath.Join(t.TempDir(), "setup.sh")
	write(t, setup, "echo ran >>../setup-runs\n")
	for name, blockOn := range map[string]string{
		"before the workspace":   prepareScript,
		"after the workspace":    setupScript,
		"before srv lists a VM":  "new",
		"while the guest is off": "true",
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(c *Config) { c.Agents = map[string]Agent{"a": {SetupScript: setup}} })
			hit := make(chan struct{}, 100)
			block := func(ctx context.Context) error {
				hit <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			e.hook(func() {
				switch blockOn {
				case "new":
					e.before = func(ctx context.Context, args []string) error {
						if args[0] == "new" {
							return block(ctx)
						}
						return nil
					}
				case "true":
					e.fake.GuestDown = true
				default:
					e.guest = func(ctx context.Context, _, command string) error {
						if strings.Contains(command, srv.ShellQuote(blockOn)) {
							return block(ctx)
						}
						return nil
					}
				}
			})
			e.know("a", "t1", false)
			req, _ := http.NewRequest("POST", e.api.URL+"/v1/sandboxes/ensure", strings.NewReader(`{"serverId":"s1","agentId":"a","threadId":"t1","main":false}`))
			done := make(chan struct{})
			go func() {
				defer close(done)
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}()
			if blockOn == "true" {
				e.eventually("the VM exists", func() bool { return e.vms() == 1 })
			} else {
				<-hit
			}
			before := e.only()
			if before.State != "provisioning" {
				t.Fatalf("sandbox is %s", before.State)
			}
			e.crash()
			<-done
			e.hook(func() { e.before, e.guest = nil, nil })
			e.fake.Do(func() { e.fake.GuestDown = false })

			// The daemon finishes on its own, before anyone asks.
			if err := e.m.reconcile(); err != nil {
				t.Fatal(err)
			}
			e.eventually("the sandbox is ready", func() bool { return e.only().State == "ready" })
			if v := e.ensure("a", "t1"); v.ID != before.ID || e.vms() != 1 {
				t.Fatalf("converged on %s with %d VMs, want %s", v.ID, e.vms(), before.ID)
			}
			if runs := read(e.path(before.VM, "setup-runs")); runs != "ran\n" {
				t.Fatalf("setup script runs: %q", runs)
			}
		})
	}
}

func TestCrashDuringStopAndDeleteConverges(t *testing.T) {
	for _, op := range []string{"stop", "delete"} {
		t.Run(op, func(t *testing.T) {
			e := newEnv(t, nil)
			v := e.ensure("a", "t1")
			hit := make(chan struct{}, 1)
			e.hook(func() {
				e.before = func(ctx context.Context, args []string) error {
					if args[0] == op {
						hit <- struct{}{}
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}
			})
			done := make(chan struct{})
			go func() {
				defer close(done)
				method, path := "POST", "/v1/sandboxes/"+v.ID+"/stop"
				if op == "delete" {
					method, path = "DELETE", "/v1/sandboxes/"+v.ID
				}
				e.do(method, path, nil, nil)
			}()
			<-hit
			e.crash()
			<-done
			e.hook(func() { e.before = nil })
			e.m.sweep()
			if op == "delete" && (e.vms() != 0 || len(e.list()) != 0) {
				t.Fatalf("delete did not finish: %d VMs, %+v", e.vms(), e.list())
			}
			if op == "stop" && (e.vm(v.VM) != srv.StateStopped || e.only().State != "stopped") {
				t.Fatalf("stop did not finish: VM %s, %+v", e.vm(v.VM), e.only())
			}
		})
	}
}

func TestUnreachableBackendKeepsVM(t *testing.T) {
	e := newEnv(t, nil)
	v := e.ensure("a", "t1")
	idle := e.ensure("a", "t2")
	e.must(200, "POST", "/v1/sandboxes/"+idle.ID+"/stop", nil)
	news := e.fake.Count("new")

	// One backend away: the inventory is incomplete, not smaller.
	e.fake.Do(func() {
		e.fake.HostDown = true
		delete(e.fake.Instances, v.VM) // as if v were on the silent host
	})
	if err := e.m.reconcile(); err == nil {
		t.Fatal("reconcile accepted an incomplete inventory")
	}
	if e.ensure("a", "t2").ID != idle.ID {
		t.Fatal("a VM on a reachable host was replaced")
	}
	e.fake.Do(func() {
		e.fake.HostDown = false
		e.fake.Instances[v.VM] = srv.Instance{Name: v.VM, State: srv.StateStopped}
	})

	// All of srv away.
	e.hook(func() {
		e.before = func(_ context.Context, args []string) error {
			return srvtest.CommandError(args, "ssh: connect to host srv port 22: Operation timed out")
		}
	})
	if err := e.m.reconcile(); err == nil {
		t.Fatal("reconcile succeeded without srv")
	}
	if _, status, msg := e.tryEnsure("a", "t1", false); status < 500 || !strings.Contains(msg, "Operation timed out") {
		t.Fatalf("ensure without srv = %d %s", status, msg)
	}
	if n := len(e.list()); n != 2 {
		t.Fatalf("%d sandboxes left", n)
	}
	e.hook(func() { e.before = nil })
	if got := e.ensure("a", "t1"); got.ID != v.ID || e.fake.Count("new") != news {
		t.Fatalf("ensure returned %s after %d creates, want %s after %d", got.ID, e.fake.Count("new"), v.ID, news)
	}
}

// A VM someone deleted took the workspace with it: say so instead of handing
// out an empty one, until the sandbox is deleted too.
func TestVanishedVMIsAnError(t *testing.T) {
	e := newEnv(t, nil)
	v := e.ensure("a", "t1")
	e.fake.Do(func() { delete(e.fake.Instances, v.VM) })
	if err := e.m.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := e.only(); got.ID != v.ID || got.State != "failed" {
		t.Fatalf("sandbox = %+v", got)
	}
	if _, status, msg := e.tryEnsure("a", "t1", false); status != 500 || !strings.Contains(msg, "srv-openbot delete "+v.ID) {
		t.Fatalf("ensure = %d %s", status, msg)
	}
	e.must(204, "DELETE", "/v1/sandboxes/"+v.ID, nil)
	if got := e.ensure("a", "t1"); got.ID == v.ID {
		t.Fatal("the deleted sandbox came back")
	}
	e.must(404, "DELETE", "/v1/sandboxes/"+v.ID, nil)
}

func TestFailedCreateLeavesNothing(t *testing.T) {
	refused := func(_ context.Context, args []string) error {
		if args[0] == "new" {
			return &srv.CommandError{Args: args, Stderr: "no eligible host", Err: exitStatus(3)}
		}
		if args[0] == "delete" {
			t.Error("srv delete ran after an admission refusal")
		}
		return nil
	}
	for name, tt := range map[string]struct {
		setup  func(*env)
		status int
	}{
		"new fails":    {func(e *env) { e.fake.FailNew = true }, 500},
		"never ready":  {func(e *env) { e.fake.NewState = srv.StateProvisioning }, 500},
		"guest no ssh": {func(e *env) { e.fake.GuestDown = true }, 500},
		"refused":      {func(e *env) { e.before = refused }, 503},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(c *Config) { c.ReadyTimeout = Duration{100 * time.Millisecond} })
			tt.setup(e)
			if _, status, msg := e.tryEnsure("a", "t1", false); status != tt.status {
				t.Fatalf("ensure = %d %s, want %d", status, msg, tt.status)
			}
			files, _ := filepath.Glob(filepath.Join(e.cfg.StateDir, "ob-*"))
			if e.vms() != 0 || len(e.list()) != 0 || len(files) != 0 {
				t.Fatalf("left behind: %d VMs, sandboxes %+v, files %v", e.vms(), e.list(), files)
			}
		})
	}
}

type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(s)) }
func (s exitStatus) ExitCode() int { return int(s) }

// A failed create whose cleanup fails too keeps its record until srv confirms
// that the VM is gone.
func TestFailedCleanupIsRetried(t *testing.T) {
	e := newEnv(t, nil)
	e.fake.FailNew = true
	e.before = func(_ context.Context, args []string) error {
		if args[0] == "delete" || slices.Contains(args, "inspect") {
			return srvtest.CommandError(args, "connection reset")
		}
		return nil
	}
	if _, status, msg := e.tryEnsure("a", "t1", false); status != 500 || !strings.Contains(msg, "cleanup failed") {
		t.Fatalf("ensure = %d %s", status, msg)
	}
	if e.vms() != 1 || len(e.list()) != 1 {
		t.Fatalf("%d VMs, sandboxes %+v; the VM must stay registered", e.vms(), e.list())
	}
	e.hook(func() { e.before = nil })
	e.m.sweep()
	if e.vms() != 0 || len(e.list()) != 0 {
		t.Fatalf("cleanup was not retried: %d VMs, %+v", e.vms(), e.list())
	}
}

func TestWorkspaceSetup(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "it's a repo")
	os.Mkdir(repo, 0o755)
	git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "f"), "main")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "1")
	git(t, repo, "checkout", "-qb", "dev")
	write(t, filepath.Join(repo, "f"), "dev")
	git(t, repo, "commit", "-qam", "2")
	git(t, repo, "checkout", "-q", "main")
	script := filepath.Join(dir, "setup.sh")
	write(t, script, "cat f >>installed; [ -e ok ] || { touch ok; echo 'mirror is down' >&2; exit 7; }\n")

	e := newEnv(t, func(c *Config) {
		c.Agents = map[string]Agent{"a": {Repo: repo, BaseRef: "dev", SetupScript: script, CPUs: 2, RAM: 512}}
	})
	const thread = "openbot-thread-0f8fad5b-d9cb-469f-a165-70867728950e"
	_, status, msg := e.tryEnsure("a", thread, false)
	if status != 500 || !strings.Contains(msg, "mirror is down") {
		t.Fatalf("ensure with a failing setup script = %d %s", status, msg)
	}
	failed := e.only()
	if failed.State != "failed" {
		t.Fatalf("sandbox is %s", failed.State)
	}
	v := e.ensure("a", thread)
	ws := e.path(v.VM, "workspace")
	if v.ID != failed.ID || read(filepath.Join(ws, "f")) != "dev" || read(filepath.Join(ws, "installed")) != "devdev" {
		t.Fatalf("after the retry: %s, f %q, installed %q", v.ID, read(filepath.Join(ws, "f")), read(filepath.Join(ws, "installed")))
	}
	if b := git(t, ws, "branch", "--show-current"); b != "openbot/0f8fad5b" {
		t.Fatalf("branch = %q", b)
	}
	if !e.fake.Called("new", v.ID, "--image", "arch", "--cpus", "2", "--ram", "512M", "--rootfs-size", "40G") {
		t.Fatal("the agent's sizes were not used")
	}
	e.ensure("a", thread)
	if got := read(filepath.Join(ws, "installed")); got != "devdev" {
		t.Fatalf("setup ran again: %q", got)
	}
}

func TestBranchCopiesWorkspace(t *testing.T) {
	script := filepath.Join(t.TempDir(), "setup.sh")
	write(t, script, "echo x >>../setup-runs\n")
	e := newEnv(t, func(c *Config) { c.Agents = map[string]Agent{"a": {Mode: ModeHybrid, SetupScript: script}} })
	resp, status, msg := e.tryEnsure("a", "main", true)
	if status != 200 {
		t.Fatalf("ensure = %d %s", status, msg)
	}
	src := *resp.Sandbox
	ws := e.path(src.VM, "workspace")
	git(t, ws, "init", "-q")
	write(t, filepath.Join(ws, "f"), "committed")
	git(t, ws, "add", ".")
	git(t, ws, "commit", "-qm", "1")
	write(t, filepath.Join(ws, "f"), "uncommitted")

	threads := []Thread{{AgentID: "a", ThreadID: "main", Main: true}}
	for _, id := range []string{"b1", "b2", "b3", "b4"} {
		threads = append(threads, Thread{AgentID: "a", ThreadID: id, BranchOf: "main"})
	}
	// c never ran in between, so its branch starts from main's workspace.
	threads = append(threads, Thread{AgentID: "a", ThreadID: "c", BranchOf: "main"}, Thread{AgentID: "a", ThreadID: "cc", BranchOf: "c"})
	e.snapshot(threads...)
	check := func(thread string, v View) {
		t.Helper()
		dst := e.path(v.VM, "workspace")
		if v.ID == src.ID || read(filepath.Join(dst, "f")) != "uncommitted" {
			t.Fatalf("branch %s in %s has f = %q", thread, v.ID, read(filepath.Join(dst, "f")))
		}
		if b := git(t, dst, "branch", "--show-current"); b != "openbot/"+thread {
			t.Fatalf("branch = %q", b)
		}
		if runs := read(e.path(v.VM, "setup-runs")); runs != "x\n" {
			t.Fatalf("setup script runs in the branch: %q", runs)
		}
	}

	stops := e.fake.Count("stop")
	check("b1", e.ensure("a", "b1"))
	check("cc", e.ensure("a", "cc"))
	if e.fake.Count("stop") != stops || e.vm(src.VM) != srv.StateReady {
		t.Fatal("a running source did not keep running")
	}

	// A stopped source runs for the copy only.
	e.must(200, "POST", "/v1/sandboxes/"+src.ID+"/stop", nil)
	check("b2", e.ensure("a", "b2"))
	e.eventually("the source is stopped again", func() bool { return e.vm(src.VM) == srv.StateStopped })

	// A failed copy is an error, never a partial or empty workspace.
	e.hook(func() { e.pipe = func() error { return errors.New("reading the source: exit status 255") } })
	if _, status, msg := e.tryEnsure("a", "b3", false); status != 500 || !strings.Contains(msg, "exit status 255") {
		t.Fatalf("ensure with a failing copy = %d %s", status, msg)
	}
	var broken ListedView
	for _, s := range e.list() {
		if s.ThreadID == "b3" {
			broken = s
		}
	}
	if broken.State != "failed" {
		t.Fatalf("sandbox = %+v", broken)
	}
	if status := e.lease(broken.ID, "l", 60); status != 409 {
		t.Fatalf("lease on a sandbox without its workspace = %d", status)
	}
	write(t, e.path(broken.VM, "workspace", "leftover"), "partial")
	e.hook(func() { e.pipe = nil })
	v := e.ensure("a", "b3")
	check("b3", v)
	if _, err := os.Stat(e.path(v.VM, "workspace", "leftover")); v.ID != broken.ID || err == nil {
		t.Fatalf("retry in %s (was %s) kept the failed copy's files", v.ID, broken.ID)
	}

	// The source is in use: wait for the lease, but not forever.
	e.eventually("the source is stopped again", func() bool { return e.vm(src.VM) == srv.StateStopped })
	e.must(200, "POST", "/v1/sandboxes/"+src.ID+"/resume", nil)
	e.lease(src.ID, "turn", 600)
	if _, status, msg := e.tryEnsure("a", "b4", false); status != 503 || !strings.Contains(msg, "still working") {
		t.Fatalf("ensure from a busy source = %d %s", status, msg)
	}
	e.must(204, "DELETE", "/v1/sandboxes/"+src.ID+"/leases/turn", nil)
	check("b4", e.ensure("a", "b4"))
}

// A branch whose copy failed and whose source is gone since stays an error.
func TestBranchWithoutItsSourceIsAnError(t *testing.T) {
	e := newEnv(t, nil)
	src := e.ensure("a", "t1")
	e.snapshot(Thread{AgentID: "a", ThreadID: "t1"}, Thread{AgentID: "a", ThreadID: "b", BranchOf: "t1"})
	e.hook(func() { e.pipe = func() error { return errors.New("broken pipe") } })
	e.tryEnsure("a", "b", false)
	e.hook(func() { e.pipe = nil })
	e.must(204, "DELETE", "/v1/sandboxes/"+src.ID, nil)
	if _, status, msg := e.tryEnsure("a", "b", false); status != 500 || !strings.Contains(msg, "source sandbox no longer exists") {
		t.Fatalf("ensure = %d %s", status, msg)
	}
}

// An ensure that overtakes the snapshot announcing its thread waits for it: the
// thread may be a branch.
func TestEnsureWaitsForTheSnapshot(t *testing.T) {
	e := newEnv(t, nil)
	src := e.ensure("a", "t1")
	write(t, e.path(src.VM, "workspace", "f"), "x")
	t1, b := Thread{AgentID: "a", ThreadID: "t1"}, Thread{AgentID: "a", ThreadID: "b", BranchOf: "t1"}

	if _, status, msg := e.rawEnsure("a", "b", false); status != 503 || !strings.Contains(msg, "snapshot") {
		t.Fatalf("ensure of an unknown thread = %d %s", status, msg)
	}
	if e.fake.Count("new") != 1 || len(e.list()) != 1 {
		t.Fatalf("an unknown thread got a VM: %+v", e.list())
	}

	e.m.snapshotWait = 10 * time.Second
	got := make(chan ensured)
	go func() {
		resp, _, _ := e.rawEnsure("a", "b", false)
		got <- resp
	}()
	time.Sleep(20 * time.Millisecond)
	e.snapshot(t1) // still without it
	time.Sleep(20 * time.Millisecond)
	if n := e.fake.Count("new"); n != 1 {
		t.Fatal("a snapshot without the thread ended the wait")
	}
	e.snapshot(t1, b)
	if resp := <-got; resp.Sandbox == nil || read(e.path(resp.Sandbox.VM, "workspace", "f")) != "x" {
		t.Fatalf("a branch ensured ahead of its snapshot = %+v", resp)
	}

	// A restarted daemon has no snapshot, but a known sandbox needs none.
	e.stop()
	e.start()
	if _, status, msg := e.rawEnsure("a", "b", false); status != 200 {
		t.Fatalf("ensure of a known sandbox = %d %s", status, msg)
	}
}

func TestSnapshotSparesRunningEnsure(t *testing.T) {
	e := newEnv(t, nil)
	entered, proceed := make(chan struct{}), make(chan struct{})
	e.before = func(_ context.Context, args []string) error {
		if args[0] == "new" {
			close(entered)
			<-proceed
		}
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.tryEnsure("a", "t1", false)
	}()
	<-entered
	e.snapshot(Thread{AgentID: "a", ThreadID: "other"})
	if d := e.only().DeleteAfter; d != nil {
		t.Errorf("a sandbox being ensured is due for deletion at %v", d)
	}
	close(proceed)
	<-done
	if d := e.only().DeleteAfter; d != nil {
		t.Errorf("deleteAfter = %v after the ensure", d)
	}
	e.snapshot(Thread{AgentID: "a", ThreadID: "other"})
	if e.only().DeleteAfter == nil {
		t.Error("the next snapshot did not schedule the deletion")
	}
}

func TestWarmPool(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.WarmPool, c.MaxRunning = 2, 3
		c.Agents = map[string]Agent{"big": {CPUs: 16}}
	})
	spares := func() (n int) {
		for _, s := range e.list() {
			if s.AgentID == "" && e.m.record(e.m.sandboxes[s.ID]).State == Spare {
				n++
			}
		}
		return n
	}
	e.m.refill()
	e.eventually("two spares are up", func() bool { return spares() == 2 })
	e.m.refill()
	if n := e.fake.Count("new"); n != 2 {
		t.Fatalf("srv new ran %d times", n)
	}
	// One spare per shape; each goes to the agent it fits.
	v := e.ensure("a", "t1")
	big := e.ensure("big", "t2")
	if n := e.fake.Count("new"); n != 2 || spares() != 0 {
		t.Fatalf("claiming took %d creates and left %d spares", n, spares())
	}
	if !e.fake.Called("new", big.ID, "--image", "arch", "--cpus", "16") || !e.fake.Called("new", v.ID, "--image", "arch", "--cpus", "4") {
		t.Fatal("a spare of the wrong shape was claimed")
	}
	// Spares fill what max_running leaves, and make room for real work.
	e.m.refill()
	e.eventually("one spare is up", func() bool { return spares() == 1 })
	e.m.refill()
	shape := e.m.cfg.shape(e.m.cfg.agent("a"))
	for _, sb := range e.m.all() {
		if rec := e.m.record(sb); rec.State == Spare && rec.Shape == shape {
			shape = e.m.cfg.shape(e.m.cfg.agent("big"))
		}
	}
	agent := map[int]string{4: "a", 16: "big"}[shape.CPUs]
	e.ensure(agent, "t3")
	if spares() != 0 || e.vms() != 3 {
		t.Fatalf("%d spares, %d VMs", spares(), e.vms())
	}
	if _, status, msg := e.tryEnsure("a", "t4", false); status != 503 || !strings.Contains(msg, "max_running") {
		t.Fatalf("ensure past max_running = %d %s", status, msg)
	}
	// A stopped VM frees its place, and needs one to start again.
	e.must(200, "POST", "/v1/sandboxes/"+v.ID+"/stop", nil)
	e.ensure("a", "t4")
	if _, status, _ := e.tryEnsure("a", "t1", false); status != 503 {
		t.Fatalf("start past max_running = %d", status)
	}
}

func TestAPIErrors(t *testing.T) {
	e := newEnv(t, nil)
	v := e.ensure("a", "t1")
	for _, tt := range []struct {
		method, path string
		body         any
		want         int
	}{
		{"GET", "/healthz", nil, 200},
		{"GET", "/nope", nil, 404},
		{"POST", "/v1/sandboxes/ensure", map[string]any{"serverId": "s1", "agentId": "a", "threadId": "t1"}, 400},
		{"POST", "/v1/sandboxes/ensure", map[string]any{"serverId": "s1", "agentId": "a", "main": true}, 400},
		{"POST", "/v1/sandboxes/ensure", "x", 400},
		{"PUT", "/v1/sandboxes/" + v.ID + "/leases/l", map[string]int{"ttlSeconds": 0}, 400},
		{"PUT", "/v1/sandboxes/" + v.ID + "/leases/l", map[string]int{"ttlSeconds": 86401}, 400},
		{"PUT", "/v1/sandboxes/" + v.ID + "/leases/copy:x", map[string]int{"ttlSeconds": 60}, 400},
		{"PUT", "/v1/sandboxes/" + foreign + "/leases/l", map[string]int{"ttlSeconds": 60}, 404},
		{"POST", "/v1/sandboxes/" + foreign + "/stop", nil, 404},
		{"POST", "/v1/sandboxes/" + foreign + "/resume", nil, 404},
		{"DELETE", "/v1/sandboxes/" + foreign, nil, 404},
	} {
		if status, msg := e.do(tt.method, tt.path, tt.body, nil); status != tt.want {
			t.Errorf("%s %s = %d %s, want %d", tt.method, tt.path, status, msg, tt.want)
		}
	}
}

func TestSecondDaemonIsRefused(t *testing.T) {
	e := newEnv(t, nil)
	if _, err := New(e.cfg, e.fake.Run, e.copy, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("two daemons share a state directory")
	}
}
