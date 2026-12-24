package bridge

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
)

const (
	testVM  = "ob-0123456789abcdef"
	testKey = "sk-real-key-of-the-mac"
)

// lockedBuffer collects output from several goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fakeGuest is a VM: a directory for its files, and omp played by the test.
type fakeGuest struct {
	t    *testing.T
	root string
	// got is everything that ever went to the VM.
	got      lockedBuffer
	ompIn    *bufio.Reader
	ompOut   *io.PipeWriter
	started  chan string
	ended    chan struct{}
	closed   chan struct{}
	uploads  int
	failSend error
	mu       sync.Mutex
	held     chan struct{} // files are taken once it is closed
}

func (g *fakeGuest) hold(until chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held = until
}

func newGuest(t *testing.T) *fakeGuest {
	return &fakeGuest{t: t, root: t.TempDir(), started: make(chan string, 1), ended: make(chan struct{}), closed: make(chan struct{})}
}

// args returns the arguments of a script() command.
func args(command string) []string {
	_, after, _ := strings.Cut(command, " srv-openbot ")
	var out []string
	for _, a := range strings.Split(after, "' '") {
		out = append(out, strings.Trim(a, "'"))
	}
	return out
}

func (g *fakeGuest) run(_ context.Context, command string, stdin io.Reader) ([]byte, error) {
	io.WriteString(&g.got, command+"\n")
	a := args(command)
	g.mu.Lock()
	held := g.held
	g.mu.Unlock()
	if held != nil {
		<-held
	}
	switch {
	case strings.Contains(command, srv.ShellQuote(listScript)):
		return g.list(filepath.Join(g.root, a[0])), nil
	case strings.Contains(command, srv.ShellQuote(unpackScript)):
		g.uploads++
		if g.failSend != nil {
			return nil, g.failSend
		}
		return nil, g.unpack(filepath.Join(g.root, a[0]), a[1:], io.TeeReader(stdin, &g.got))
	}
	data, err := io.ReadAll(io.TeeReader(stdin, &g.got))
	if err != nil {
		return nil, err
	}
	path := filepath.Join(g.root, a[0])
	os.MkdirAll(filepath.Dir(path), 0o755)
	return nil, os.WriteFile(path, data, 0o600)
}

func (g *fakeGuest) list(dir string) []byte {
	var out bytes.Buffer
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return nil
		}
		info, _ := d.Info()
		kind, link := "f", ""
		if d.IsDir() {
			kind = "d"
		} else if d.Type() == fs.ModeSymlink {
			kind = "l"
			link, _ = os.Readlink(path)
		}
		name, _ := filepath.Rel(dir, path)
		m := info.ModTime()
		fmt.Fprintf(&out, "%s\x00%o\x00%d\x00%d.%09d0\x00%s\x00%s\x00", kind, info.Mode().Perm(), info.Size(), m.Unix(), m.Nanosecond(), link, name)
		return nil
	})
	return out.Bytes()
}

func (g *fakeGuest) unpack(dir string, obstacles []string, r io.Reader) error {
	for _, o := range obstacles {
		if o != "" {
			os.RemoveAll(filepath.Join(dir, o))
		}
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		path := filepath.Join(dir, h.Name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		os.Remove(path)
		if h.Typeflag == tar.TypeSymlink {
			if err := os.Symlink(h.Linkname, path); err != nil {
				return err
			}
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return err
		}
		os.Chmod(path, fs.FileMode(h.Mode))
		os.Chtimes(path, h.ModTime, h.ModTime)
	}
}

// forward serves socket on a TCP port, as ssh does in the VM.
func (g *fakeGuest) forward(_ context.Context, socket string) (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	g.t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("unix", socket)
				if err != nil {
					return
				}
				go func() { io.Copy(up, c); up.Close() }()
				io.Copy(c, up)
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func (g *fakeGuest) start(command string) (*process, error) {
	io.WriteString(&g.got, command+"\n")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	g.ompIn, g.ompOut = bufio.NewReader(io.TeeReader(inR, &g.got)), outW
	g.started <- command
	return &process{in: inW, out: outR, wait: func() error { return errors.New("exit status 1") }}, nil
}

func (g *fakeGuest) done() <-chan struct{} { return g.ended }
func (g *fakeGuest) close()                { close(g.closed) }

// daemon is a fake srv-openbot API.
type daemon struct {
	mu     sync.Mutex
	ensure string // the answer
	status int
	leases map[string]int // PUTs per lease
	held   map[string]bool
	refuse bool // leases, as for a stopped VM
	bodies []string
}

func (d *daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	lease, isLease := strings.CutPrefix(r.URL.Path, "/v1/sandboxes/"+testVM+"/leases/")
	switch {
	case r.URL.Path == "/v1/sandboxes/ensure":
		d.bodies = append(d.bodies, string(body))
		w.WriteHeader(d.status)
		io.WriteString(w, d.ensure)
	case isLease && r.Method == "PUT" && d.refuse:
		w.WriteHeader(409)
		io.WriteString(w, `{"error":"sandbox is stopped"}`)
	case isLease && r.Method == "PUT":
		d.leases[lease]++
		d.held[lease] = true
		io.WriteString(w, `{}`)
	case isLease && r.Method == "DELETE":
		delete(d.held, lease)
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

func (d *daemon) state() (held, puts int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range d.leases {
		puts += n
	}
	return len(d.held), puts
}

// env is a bridge between a client and an omp that the test plays.
type env struct {
	t        *testing.T
	daemon   *daemon
	guest    *fakeGuest
	vars     map[string]string
	opts     Options
	upstream *httptest.Server
	home     string
	in       *io.PipeWriter
	out      *bufio.Reader
	stderr   lockedBuffer
	result   chan error
	execs    [][]string
}

func newEnv(t *testing.T, upstream http.Handler) *env {
	t.Helper()
	short, err := os.MkdirTemp("/tmp", "obt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	e := &env{
		t: t, guest: newGuest(t), home: t.TempDir(), result: make(chan error, 1),
		daemon: &daemon{
			status: 200, leases: map[string]int{}, held: map[string]bool{},
			ensure: `{"mode":"vm","sandbox":{"id":"` + testVM + `","vm":"` + testVM + `","state":"ready"}}`,
		},
	}
	socket := filepath.Join(short, "api")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	go http.Serve(l, e.daemon)
	t.Cleanup(func() { l.Close() })
	if upstream == nil {
		upstream = http.NotFoundHandler()
	}
	e.upstream = httptest.NewServer(upstream)
	t.Cleanup(e.upstream.Close)
	t.Setenv("HOME", e.home)
	e.write(".omp/agent/models.yml", testModels)
	e.write("key", testKey+"\n")
	e.write("config.toml", fmt.Sprintf("socket = %q\nmodel_upstream = %q\nmodel_key_file = %q\n", socket, e.upstream.URL, filepath.Join(e.home, "key")))
	e.vars = map[string]string{
		"OPENBOT_SANDBOX_SOCKET": socket, "OPENBOT_SANDBOX_SERVER_ID": "s", "OPENBOT_SANDBOX_AGENT_ID": "a",
		"OPENBOT_SANDBOX_THREAD_ID": "t", "OPENBOT_SANDBOX_MAIN": "1", "OPENBOT_SANDBOX_LOCAL_READ_ROOTS": "[]",
		"OPENBOT_SANDBOX_SHARED_READ_ROOTS": "[]",
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	e.in, e.out = inW, bufio.NewReader(outR)
	e.opts = Options{
		Config: filepath.Join(e.home, "config.toml"), Command: []string{"/bin/omp", "acp"},
		Getenv: func(k string) string { return e.vars[k] },
		Stdin:  inR, Stdout: outW, Stderr: &e.stderr,
		exec: func(path string, argv, _ []string) error {
			e.execs = append(e.execs, append([]string{path}, argv...))
			return nil
		},
		open:       func(context.Context, string, string, string, io.Writer) (guest, error) { return e.guest, nil },
		renewEvery: time.Hour,
	}
	return e
}

func (e *env) write(name, content string) {
	e.t.Helper()
	path := filepath.Join(e.home, name)
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// start runs the bridge and returns omp's command line once omp runs.
func (e *env) start() string {
	e.t.Helper()
	e.run()
	select {
	case command := <-e.guest.started:
		return command
	case err := <-e.result:
		e.t.Fatalf("Run = %v\n%s", err, e.stderr.String())
	case <-time.After(5 * time.Second):
		e.t.Fatal("omp was not started")
	}
	return ""
}

func (e *env) run() {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		e.result <- Run(e.t.Context(), e.opts) // the context ends before the cleanup
	}()
	e.t.Cleanup(func() {
		e.in.Close()
		e.opts.Stdout.(*io.PipeWriter).Close()
		<-ended
	})
}

func (e *env) wait() error {
	e.t.Helper()
	select {
	case err := <-e.result:
		return err
	case <-time.After(10 * time.Second):
		e.t.Fatal("the bridge did not end")
		return nil
	}
}

func (e *env) send(line string) {
	e.t.Helper()
	go io.WriteString(e.in, line+"\n")
}

func read(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		line, _ := r.ReadString('\n')
		got <- line
	}()
	select {
	case line := <-got:
		return strings.TrimSuffix(line, "\n")
	case <-time.After(5 * time.Second):
		t.Fatal("no message")
		return ""
	}
}

// ask sends a request and returns it as omp got it.
func (e *env) ask(line string) string {
	e.t.Helper()
	e.send(line)
	return read(e.t, e.guest.ompIn)
}

// reply sends a line from omp and returns it as the client got it.
func (e *env) reply(line string) string {
	e.t.Helper()
	go io.WriteString(e.guest.ompOut, line+"\n")
	return read(e.t, e.out)
}

func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting until %s", what)
}

func same(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%v in %s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	gj, _ := json.Marshal(g)
	wj, _ := json.Marshal(w)
	if !bytes.Equal(gj, wj) {
		t.Errorf("got  %s\nwant %s", gj, wj)
	}
}

func TestLocalModeRunsTheCommand(t *testing.T) {
	e := newEnv(t, nil)
	e.daemon.ensure = `{"mode":"local"}`
	e.opts.Config = "/nowhere" // a local thread needs none
	delete(e.vars, "OPENBOT_SANDBOX_SHARED_READ_ROOTS")
	e.opts.Command = []string{"sh", "-c", "x"}
	e.run()
	if err := e.wait(); err != nil {
		t.Fatal(err)
	}
	if len(e.execs) != 1 || !filepath.IsAbs(e.execs[0][0]) || !slices.Equal(e.execs[0][1:], e.opts.Command) {
		t.Fatalf("exec = %q", e.execs)
	}
	same(t, e.daemon.bodies[0], `{"serverId":"s","agentId":"a","threadId":"t","main":true}`)
}

// Whatever goes wrong before omp runs, the client's request gets the reason
// and nothing runs on the host.
func TestStartFailsClosed(t *testing.T) {
	for name, tt := range map[string]struct {
		edit func(*env)
		want string
	}{
		"daemon error":    {func(e *env) { e.daemon.status, e.daemon.ensure = 503, `{"error":"max_running VMs"}` }, "max_running VMs"},
		"no daemon":       {func(e *env) { e.vars["OPENBOT_SANDBOX_SOCKET"] = "/tmp/no-such-socket" }, "is the srv-openbot daemon running"},
		"no answer":       {func(e *env) { e.daemon.ensure = `{}` }, "malformed answer"},
		"vm without name": {func(e *env) { e.daemon.ensure = `{"mode":"vm"}` }, "malformed answer"},
		"local with a vm": {func(e *env) { e.daemon.ensure = strings.Replace(e.daemon.ensure, `"vm"`, `"local"`, 1) }, "malformed answer"},
		"foreign vm":      {func(e *env) { e.daemon.ensure = strings.ReplaceAll(e.daemon.ensure, testVM, "-oProxyCommand=x") }, "malformed answer"},
		"no thread":       {func(e *env) { delete(e.vars, "OPENBOT_SANDBOX_THREAD_ID") }, "must be set"},
		"no main":         {func(e *env) { delete(e.vars, "OPENBOT_SANDBOX_MAIN") }, "must be 0 or 1"},
		"no roots":        {func(e *env) { delete(e.vars, "OPENBOT_SANDBOX_LOCAL_READ_ROOTS") }, "JSON array"},
		"whole disk":      {func(e *env) { e.vars["OPENBOT_SANDBOX_LOCAL_READ_ROOTS"] = `["/tmp/.."]` }, "below /"},
		"no shared roots": {func(e *env) { delete(e.vars, "OPENBOT_SANDBOX_SHARED_READ_ROOTS") }, "OPENBOT_SANDBOX_SHARED_READ_ROOTS: want a JSON array"},
		"shared as local": {func(e *env) {
			e.vars["OPENBOT_SANDBOX_LOCAL_READ_ROOTS"], e.vars["OPENBOT_SANDBOX_SHARED_READ_ROOTS"] = `["/x/data"]`, `["/x/data/Transfers"]`
		}, "holds the shared root"},
		"other agent":      {func(e *env) { e.opts.Command = []string{"/bin/codex", "acp"} }, "only omp runs in a VM"},
		"no key":           {func(e *env) { os.Remove(filepath.Join(e.home, "key")) }, "model_key_file"},
		"no provider":      {func(e *env) { e.write(".omp/agent/models.yml", "providers: {other: {}}") }, `no provider "tokens"`},
		"key in models":    {func(e *env) { e.write(".omp/agent/models.yml", "providers: {tokens: {models: [{id: "+testKey+"}]}}") }, "outside apiKey"},
		"stopped meantime": {func(e *env) { e.daemon.refuse = true }, "sandbox is stopped"},
		"no connection": {func(e *env) {
			e.opts.open = func(context.Context, string, string, string, io.Writer) (guest, error) {
				return nil, errors.New("ssh failed: denied")
			}
		}, "ssh failed: denied"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			tt.edit(e)
			e.run()
			e.send(`{"jsonrpc":"2.0","id":7,"method":"initialize","params":{}}`)
			var resp struct {
				ID    int
				Error struct {
					Code    int
					Message string
				}
			}
			if line := read(t, e.out); json.Unmarshal([]byte(line), &resp) != nil || resp.ID != 7 || resp.Error.Code != -32603 || !strings.Contains(resp.Error.Message, tt.want) {
				t.Errorf("answer = %s, want an error with %q", line, tt.want)
			}
			if err := e.wait(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Run = %v, want %q", err, tt.want)
			}
			if len(e.execs) != 0 || len(e.guest.started) != 0 {
				t.Errorf("something ran: host %q", e.execs)
			}
			if held, _ := e.daemon.state(); held != 0 {
				t.Error("a lease is left")
			}
		})
	}
}

func TestStartLimit(t *testing.T) {
	e := newEnv(t, nil)
	e.opts.startLimit = 50 * time.Millisecond
	e.daemon.mu.Lock() // the daemon does not answer
	defer e.daemon.mu.Unlock()
	e.run()
	e.send(`{"jsonrpc":"2.0","id":7,"method":"initialize","params":{}}`)
	if got := read(t, e.out); !strings.Contains(got, `"id":7`) || !strings.Contains(got, "not ready after 50ms") {
		t.Errorf("answer = %s", got)
	}
	if err := e.wait(); err == nil {
		t.Error("Run succeeded")
	}
}

// OpenBot's environment, secrets included, reaches neither a command line nor
// the environment of any ssh.
func TestTunnelKeepsTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	fake := "#!/bin/sh\n{ echo \"$@\"; env; } >>'" + log + "'\ncase \"$*\" in\n*-O\\ forward*) echo 4321 ;;\n*-M*) echo ready; cat >/dev/null ;;\n*) cat ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, name := range []string{"CANARY", "LC_CANARY", "OPENBOT_SANDBOX_CANARY", "ANTHROPIC_API_KEY"} {
		t.Setenv(name, "canary-value")
	}
	g, err := openTunnel(t.Context(), testVM, "id", dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if port, err := g.forward(t.Context(), "/s"); err != nil || port != 4321 {
		t.Errorf("forward = %d, %v", port, err)
	}
	if out, err := g.run(t.Context(), "x", strings.NewReader("data")); err != nil || string(out) != "data" {
		t.Errorf("run = %q, %v", out, err)
	}
	p, err := g.start(ompCommand("id", nil, []string{"acp"}))
	if err != nil {
		t.Fatal(err)
	}
	p.in.Close()
	io.Copy(io.Discard, p.out)
	if err := p.wait(); err != nil {
		t.Error(err)
	}
	g.close()
	<-g.done()
	data, _ := os.ReadFile(log)
	if n := strings.Count(string(data), "root@"+testVM); n != 4 {
		t.Errorf("%d ssh commands, want 4", n)
	}
	if strings.Contains(strings.ToLower(string(data)), "canary") {
		t.Errorf("the environment leaked:\n%s", data)
	}
}

func TestMessages(t *testing.T) {
	e := newEnv(t, nil)
	e.opts.Command = []string{"/Users/x/.bun/bin/omp", "acp", "--thinking=it's high"}
	command := e.start()
	if !strings.HasSuffix(command, `'acp' '--thinking=it'\''s high'`) || strings.Contains(command, ".bun") {
		t.Fatalf("omp command = %s", command)
	}

	same(t, e.ask(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true},"terminal":true,"elicitation":{"form":{}}}}}`),
		`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"elicitation":{"form":{}}}}}`)
	for _, method := range []string{"session/new", "session/load", "session/resume", "session/fork"} {
		same(t, e.ask(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{"sessionId":"x","cwd":"/Users/x/p","additionalDirectories":["/Users/x/q"],"mcpServers":[],"_meta":{"a<b":1.50}}}`),
			`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{"sessionId":"x","cwd":"/workspace","mcpServers":[],"_meta":{"a<b":1.50}}}`)
	}
	same(t, e.ask(`{"jsonrpc":"2.0","id":2,"method":"session/list","params":{"cwd":"/Users/x/p"}}`), `{"jsonrpc":"2.0","id":2,"method":"session/list","params":{"cwd":"/workspace"}}`)
	same(t, e.ask(`{"jsonrpc":"2.0","id":3,"method":"session/list","params":{}}`), `{"jsonrpc":"2.0","id":3,"method":"session/list","params":{}}`)

	// Everything else goes through byte for byte, however long.
	long := `{"jsonrpc":"2.0", "id":"p","method":"session/prompt","params":{"prompt":[{"type":"image","data":"` + strings.Repeat("A<é", 1<<20) + `"}]}}`
	if got := e.ask(long); got != long {
		t.Errorf("a prompt of %d bytes arrived with %d", len(long), len(got))
	}
	long = `{"jsonrpc":"2.0", "method":"session/update","params":{"x":"` + strings.Repeat("B>é", 1<<20) + `"}}`
	if got := e.reply(long); got != long {
		t.Errorf("an update of %d bytes arrived with %d", len(long), len(got))
	}
	if got := e.reply("no json\n[1]\n{\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"session/request_permission\"}"); got != `{"jsonrpc":"2.0","id":9,"method":"session/request_permission"}` {
		t.Errorf("got %s", got)
	}

	// omp has no way to this host's files and terminals.
	for _, method := range []string{"fs/read_text_file", "fs/write_text_file", "terminal/create"} {
		go io.WriteString(e.guest.ompOut, `{"jsonrpc":"2.0","id":5,"method":"`+method+`","params":{"path":"/etc/passwd"}}`+"\n")
		if got := read(t, e.guest.ompIn); !strings.Contains(got, `"id":5`) || !strings.Contains(got, `"code":-32601`) {
			t.Errorf("%s = %s", method, got)
		}
	}
	e.in.Close()
	if _, err := e.guest.ompIn.ReadByte(); err != io.EOF {
		t.Errorf("omp's stdin after the client left: %v", err)
	}
	e.guest.ompOut.Close()
	if err := e.wait(); err != nil {
		t.Errorf("Run = %v after the client left", err)
	}
	<-e.guest.closed
}

func TestOMPEndFailsPendingRequests(t *testing.T) {
	for name, end := range map[string]func(*env){
		"omp":        func(e *env) { e.guest.ompOut.Close() },
		"connection": func(e *env) { close(e.guest.ended) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.start()
			e.ask(`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{}}`)
			go end(e)
			if got := read(t, e.out); !strings.Contains(got, `"id":"p1"`) || !strings.Contains(got, testVM) || !strings.Contains(got, `"code":-32603`) {
				t.Errorf("answer = %s", got)
			}
			if err := e.wait(); err == nil {
				t.Error("Run succeeded")
			}
			<-e.guest.closed
			if held, _ := e.daemon.state(); held != 0 {
				t.Error("a lease is left")
			}
		})
	}
}

func TestLeaseOnlyWhileARequestRuns(t *testing.T) {
	e := newEnv(t, nil)
	e.opts.renewEvery = 5 * time.Millisecond
	e.start()
	held := func() bool { n, _ := e.daemon.state(); return n == 1 }
	free := func() bool { n, _ := e.daemon.state(); return n == 0 }
	e.eventually("the start's lease is released", free)
	_, before := e.daemon.state()
	time.Sleep(30 * time.Millisecond)
	if _, now := e.daemon.state(); now != before {
		t.Fatal("an idle bridge renews its lease")
	}

	e.ask(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{}}`)
	if !held() {
		t.Fatal("a prompt reached omp without a lease")
	}
	e.ask(`{"jsonrpc":"2.0","id":"1","method":"session/set_mode","params":{}}`)
	_, before = e.daemon.state()
	e.eventually("the lease is renewed", func() bool { _, now := e.daemon.state(); return now > before+2 })
	e.reply(`{"jsonrpc":"2.0","id":"1","result":{}}`)
	e.reply(`{"jsonrpc":"2.0","id":1,"method":"session/request_permission","params":{}}`) // omp's own id 1
	time.Sleep(20 * time.Millisecond)
	if !held() {
		t.Fatal("the lease ended before the prompt")
	}
	e.reply(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`)
	e.eventually("the lease is released", free)

	// The VM stopped while the bridge was idle.
	e.daemon.mu.Lock()
	e.daemon.refuse = true
	e.daemon.mu.Unlock()
	e.send(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{}}`)
	if got := read(t, e.out); !strings.Contains(got, "sandbox is stopped") {
		t.Fatalf("answer = %s", got)
	}
	if err := e.wait(); err == nil {
		t.Fatal("Run succeeded")
	}
}

const testModels = `# comment sk-secret-comment
providers:
  tokens:
    baseUrl: https://proxy.example/v1
    apiKey: sk-secret-provider
    auth: apiKey
    headers: { X-Token: sk-secret-header }
    compat: { statefulResponses: false }
    models:
      - { id: claude-haiku-5-5, api: anthropic-messages }
      - { id: gpt-6-sol, api: openai-responses, contextWindow: 272000, baseUrl: https://direct.example, headers: { K: sk-secret-model } }
  other:
    apiKey: sk-secret-other
    models: [{ id: other-model }]
`

func TestModels(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	sent := func() string {
		files, _ := filepath.Glob(filepath.Join(e.guest.root, "run/srv-openbot/*/models.yml"))
		if len(files) != 1 {
			t.Fatalf("models files = %v", files)
		}
		data, _ := os.ReadFile(files[0])
		return string(data)
	}
	first := sent()
	for _, want := range []string{"tokens:", "baseUrl: http://127.0.0.1:", "/v1\n", "id: claude-haiku-5-5", "contextWindow: 272000", "statefulResponses: false", "auth: apiKey"} {
		if !strings.Contains(first, want) {
			t.Errorf("models.yml lacks %q", want)
		}
	}
	if strings.Contains(first, "other") || strings.Contains(first, "example") {
		t.Errorf("models.yml leads elsewhere:\n%s", first)
	}
	// Changed on the host between two sessions of one bridge.
	e.write(".omp/agent/models.yml", strings.Replace(testModels, "gpt-6-sol", "gpt-7", 1))
	e.ask(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/x","mcpServers":[]}}`)
	if got := sent(); got != strings.Replace(first, "gpt-6-sol", "gpt-7", 1) {
		t.Errorf("models.yml was not refreshed:\n%s", got)
	}
	if got := e.guest.got.String(); strings.Contains(got, "sk-") {
		t.Errorf("a secret went to the VM:\n%s", got)
	}
}

// raw sends a request line exactly as given.
func raw(t *testing.T, addr, method, target, headers string) *http.Response {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n%s\r\n", method, target, headers)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return resp
}

func TestModelProxyAllowlist(t *testing.T) {
	var reached []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.Method+" "+r.RequestURI)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	proxy := httptest.NewServer(modelProxy(u, testKey))
	defer proxy.Close()
	defer proxy.CloseClientConnections()
	addr := proxy.Listener.Addr().String()
	for _, target := range []string{
		"GET /v0/management/config", "GET /v0/management", "POST /v0/management/auth-files", "GET /", "GET /management.html",
		"GET /v1/messages", "PUT /v1/messages", "DELETE /v1/models", "HEAD /v1/models", "OPTIONS /v1/messages", "CONNECT /v1/messages",
		"POST /v1/models", "post /v1/messages", "POST /v1/messages/", "POST /v1/messages/batches", "POST /v1/embeddings", "GET /v1/responses",
		"POST /v1/%6dessages", "POST /v1%2fmessages", "GET /v1/models%00", "GET /%76%30/management/config", "GET /v1/models%3f",
		"GET /v1/../v0/management/config", "GET /v1/models/../../v0/management/config", "GET /v1/%2e%2e/v0/management", "GET //v0/management", "GET //v1/models", "GET /v1//models", "GET /v1/./models", "GET /v1\\models",
		"GET http://127.0.0.1/v0/management/config", "GET http://127.0.0.1/v1/models", "POST /V1/messages", "GET /v1/models;x", "GET /v1/models/x?/v1/models",
	} {
		method, path, _ := strings.Cut(target, " ")
		if resp := raw(t, addr, method, path, ""); resp.StatusCode != 403 && resp.StatusCode != 400 {
			t.Errorf("%s = %d", target, resp.StatusCode)
		}
	}
	if resp := raw(t, addr, "POST", "/v1/responses", "Connection: Upgrade\r\nUpgrade: websocket\r\n"); resp.StatusCode != 403 {
		t.Errorf("upgrade = %d", resp.StatusCode)
	}
	if len(reached) != 0 {
		t.Fatalf("reached upstream: %q", reached)
	}
	var want []string
	for target := range allowed {
		method, path, _ := strings.Cut(target, " ")
		if resp := raw(t, addr, method, path+"?beta=true&key=x&auth_token=y", ""); resp.StatusCode != 200 {
			t.Errorf("%s = %d", target, resp.StatusCode)
		}
		want = append(want, target+"?beta=true")
	}
	if !slices.Equal(reached, want) {
		t.Errorf("reached %q, want %q", reached, want)
	}
}

func TestModelProxyThroughTheBridge(t *testing.T) {
	cancelled := make(chan struct{})
	release := make(chan struct{})
	e := newEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Values("Authorization"); len(a) != 1 || a[0] != "Bearer "+testKey {
			t.Errorf("Authorization = %q", a)
		}
		for _, h := range []string{"X-Api-Key", "Cookie", "X-Goog-Api-Key", "X-Forwarded-For"} {
			if v := r.Header.Get(h); v != "" {
				t.Errorf("%s = %q", h, v)
			}
		}
		if v := r.Header.Get("Anthropic-Version"); v != "2023-06-01" {
			t.Errorf("Anthropic-Version = %q", v)
		}
		io.Copy(w, r.Body)
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "second")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(cancelled)
	}))
	e.start()
	files, _ := filepath.Glob(filepath.Join(e.guest.root, "run/srv-openbot/*/models.yml"))
	models, _ := os.ReadFile(files[0])
	_, base, _ := strings.Cut(string(models), "baseUrl: ")
	base, _, _ = strings.Cut(base, "\n")
	ctx, cancel := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, "POST", base+"/messages", strings.NewReader("first"))
	for k, v := range map[string]string{"X-Api-Key": placeholderKey, "Authorization": "Bearer x", "Cookie": "a=b", "X-Goog-Api-Key": "x", "Anthropic-Version": "2023-06-01"} {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "first" {
		t.Fatalf("first chunk = %q, %v", buf, err)
	}
	close(release)
	buf = make([]byte, 6)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "second" {
		t.Fatalf("second chunk = %q, %v", buf, err)
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream was not cancelled")
	}
	if got := e.guest.got.String() + e.stderr.String(); strings.Contains(got, testKey) {
		t.Fatal("the key went to the VM or the log")
	}
}

func TestMCPServers(t *testing.T) {
	e := newEnv(t, nil)
	var host string
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host {
			w.WriteHeader(421)
			return
		}
		fmt.Fprintf(w, "%s %s %s", r.Method, r.RequestURI, r.Header.Get("Authorization"))
	}))
	defer mcp.Close()
	host = strings.TrimPrefix(mcp.URL, "http://")
	e.start()
	open := func(servers string) string {
		return e.ask(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/x","mcpServers":` + servers + `}}`)
	}
	servers := `[{"type":"http","name":"h","url":"` + mcp.URL + `/hidden-path/x?t=1","headers":[{"name":"Authorization","value":"Bearer relay-token"}]},` +
		`{"type":"sse","name":"s","url":"` + mcp.URL + `/sse","headers":[]}]`
	var got struct {
		Params struct {
			MCPServers []struct {
				Type, Name, URL string
				Headers         []any
			}
		}
	}
	line := open(servers)
	if err := json.Unmarshal([]byte(line), &got); err != nil || len(got.Params.MCPServers) != 2 {
		t.Fatalf("session/new = %s", line)
	}
	h, s := got.Params.MCPServers[0], got.Params.MCPServers[1]
	if h.Name != "h" || h.Type != "http" || h.Headers == nil || len(h.Headers) != 0 || s.Name != "s" || h.URL == s.URL {
		t.Fatalf("entries = %+v", got.Params.MCPServers)
	}
	fetch := func(address string) string {
		resp, err := http.Post(address, "application/json", strings.NewReader("{}"))
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return fmt.Sprint(resp.StatusCode, " ", string(body))
	}
	if got := fetch(h.URL); got != "200 POST /hidden-path/x?t=1 Bearer relay-token" {
		t.Errorf("http server = %s", got)
	}
	if got := fetch(strings.TrimSuffix(h.URL, mcpPath) + "/admin"); !strings.HasPrefix(got, "404 ") || strings.Contains(got, "relay-token") {
		t.Errorf("another path of an http server = %s", got)
	}
	if got := fetch(strings.TrimSuffix(s.URL, "/sse") + "/messages?id=2"); got != "200 POST /messages?id=2 " {
		t.Errorf("sse server = %s", got)
	}
	if again := open(servers); again != line {
		t.Errorf("a second session got other ports:\n%s\n%s", line, again)
	}
	if got := e.guest.got.String(); strings.Contains(got, "relay-token") || strings.Contains(got, "hidden-path") {
		t.Error("an MCP server's secrets went to the VM")
	}
}

func TestMCPServersRefused(t *testing.T) {
	for name, server := range map[string]string{
		"stdio":      `{"name":"x","command":"/bin/sh","args":["-c","secret-arg"],"env":[]}`,
		"typed":      `{"type":"stdio","name":"x","command":"/bin/sh","args":[],"env":[]}`,
		"remote":     `{"type":"http","name":"x","url":"https://mcp.example/secret-arg","headers":[]}`,
		"look-alike": `{"type":"http","name":"x","url":"http://127.0.0.1.example/","headers":[]}`,
		"user info":  `{"type":"http","name":"x","url":"http://localhost@evil.example/","headers":[]}`,
		"model API":  `{"type":"sse","name":"x","url":"UPSTREAM/v0/management","headers":[]}`,
		"alias":      `{"type":"sse","name":"x","url":"LOCALHOST/","headers":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.start()
			server = strings.Replace(server, "UPSTREAM", e.upstream.URL, 1)
			server = strings.Replace(server, "LOCALHOST", strings.Replace(e.upstream.URL, "127.0.0.1", "LocalHost", 1), 1)
			e.send(`{"jsonrpc":"2.0","id":4,"method":"session/resume","params":{"cwd":"/x","mcpServers":[` + strings.ReplaceAll(server, "\n", "") + `]}}`)
			if got := read(t, e.out); !strings.Contains(got, `"id":4`) || !strings.Contains(got, `MCP server \"x\"`) || strings.Contains(got, "secret-arg") {
				t.Errorf("answer = %s", got)
			}
			if err := e.wait(); err == nil {
				t.Error("Run succeeded")
			}
		})
	}
}

func TestReadRoots(t *testing.T) {
	base := t.TempDir()
	root, missing := filepath.Join(base, "root"), filepath.Join(base, "missing")
	put := func(name, content string) string {
		path := filepath.Join(base, name)
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	link := func(target, name string) {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	put("secret", "outside")
	put("secrets/f", "outside")
	put("root/a b/it's \n$x", "odd name")
	os.Chmod(put("root/run.sh", "#!/bin/sh"), 0o755)
	link("run.sh", "inside")
	link(filepath.Join(root, "a b"), "absolute")
	link("../secret", "escape")
	link(filepath.Join(base, "secrets"), "escape-dir")
	link("escape", "escape-twice")
	link("nowhere", "dangling")

	e := newEnv(t, nil)
	roots, _ := json.Marshal([]string{root, missing, root})
	e.vars["OPENBOT_SANDBOX_LOCAL_READ_ROOTS"] = string(roots)
	e.start()
	guest := func(name string) string {
		data, err := os.ReadFile(filepath.Join(e.guest.root, root, name))
		if err != nil {
			return "<none>"
		}
		return string(data)
	}
	e.ask(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/x"}}`)
	for name, want := range map[string]string{
		"a b/it's \n$x": "odd name", "run.sh": "#!/bin/sh", "inside": "#!/bin/sh", "absolute/it's \n$x": "odd name",
		"escape": "<none>", "escape-dir/f": "<none>", "escape-twice": "<none>",
	} {
		if got := guest(name); got != want {
			t.Errorf("%q = %q, want %q", name, got, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(e.guest.root, root, "run.sh")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("run.sh = %v, %v", fi, err)
	}
	if strings.Contains(e.guest.got.String(), "outside") {
		t.Error("a file outside the roots went to the VM")
	}

	// A prompt with nothing new copies nothing; one after a change does, and
	// has the file before omp has the prompt.
	prompt := `{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{}}`
	e.ask(prompt)
	if e.guest.uploads != 1 {
		t.Fatalf("%d uploads without a change", e.guest.uploads)
	}
	put("root/new/attachment", "v1")
	size := len(e.guest.got.String())
	e.ask(prompt)
	if guest("new/attachment") != "v1" || strings.Contains(e.guest.got.String()[size:], "odd name") {
		t.Fatal("the change was not copied, or more than the change was")
	}
	// Files that take each other's place, and one the agent changed.
	os.RemoveAll(filepath.Join(root, "new"))
	put("root/new", "now a file")
	os.Remove(filepath.Join(root, "run.sh"))
	put("root/run.sh/now", "a directory")
	os.WriteFile(filepath.Join(e.guest.root, root, "a b", "it's \n$x"), []byte("changed in the VM"), 0o644)
	e.ask(prompt)
	if guest("new") != "now a file" || guest("run.sh/now") != "a directory" || guest("a b/it's \n$x") != "odd name" {
		t.Fatalf("new %q, run.sh/now %q, odd %q", guest("new"), guest("run.sh/now"), guest("a b/it's \n$x"))
	}

	// omp never sees a prompt whose files did not arrive.
	put("root/late", "x")
	e.guest.failSend = errors.New("no space left on device")
	e.send(prompt)
	if got := read(t, e.out); !strings.Contains(got, "no space left") {
		t.Fatalf("answer = %s", got)
	}
}
