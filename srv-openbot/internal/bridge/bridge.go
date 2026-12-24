// Package bridge connects an ACP client on this host to omp in the thread's
// microVM. It passes ACP messages through, and gives the VM the few things it
// needs from this host over the one SSH connection it opens: the model API,
// the client's MCP servers and the files prompts refer to.
package bridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Agentifiers/srv-ops/srv-openbot/internal/manager"
)

const (
	leaseTTL   = 2 * time.Minute
	leaseRenew = 30 * time.Second
	// startLimit bounds everything before omp runs. OpenBot gives up on the
	// first answer after 5 minutes, and would have no reason to show.
	startLimit = 4*time.Minute + 30*time.Second
	// exitWait is how long omp may take to end once its client is gone.
	exitWait = 5 * time.Second
	// rejectWait is how long a bridge that failed to start waits for the
	// client's first request, to answer it with the reason.
	rejectWait = 5 * time.Second
)

// Options says what to bridge.
type Options struct {
	// Config is the path of the srv-openbot config, read only for a VM.
	Config string
	// Command is the ACP agent's command line on this host.
	Command        []string
	Getenv         func(string) string
	Stdin          io.Reader
	Stdout, Stderr io.Writer

	// Replaced in tests.
	exec       func(path string, argv, env []string) error
	open       func(ctx context.Context, vm, id, dir string, stderr io.Writer) (guest, error)
	renewEvery time.Duration
	startLimit time.Duration
}

type bridge struct {
	Options
	// life ends with the bridge.
	life   context.Context
	api    *manager.Client
	cfg    *manager.Config
	client *bufio.Reader
	id     string
	dir    string
	guest  guest
	omp    *process
	lease  *lease
	files  *syncer
	key    string

	modelPort  int
	modelsFile string
	models     []byte
	mcp        map[string]string

	outMu, inMu sync.Mutex
	mu          sync.Mutex
	pending     map[string]json.RawMessage
}

// Run bridges until either side ends. For a thread that runs on this host it
// replaces the process by the command instead. Any failure is an error, for
// the client's pending requests too; the command never runs on this host as a
// fallback.
func Run(ctx context.Context, opts Options) error {
	if opts.exec == nil {
		opts.exec = syscall.Exec
	}
	if opts.open == nil {
		opts.open = openTunnel
	}
	if opts.renewEvery == 0 {
		opts.renewEvery = leaseRenew
	}
	if opts.startLimit == 0 {
		opts.startLimit = startLimit
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b := &bridge{
		Options: opts,
		life:    ctx,
		client:  bufio.NewReader(opts.Stdin),
		mcp:     map[string]string{},
		pending: map[string]json.RawMessage{},
	}
	start, cancel := context.WithTimeout(ctx, opts.startLimit)
	defer cancel()
	late := func(err error) error {
		if start.Err() == context.DeadlineExceeded {
			return fmt.Errorf("not ready after %s; the VM may still be on its way, so try again: %w", opts.startLimit, err)
		}
		return err
	}
	vm, req, err := b.ensure(start)
	if err != nil {
		err = late(err)
		return b.reject(ctx, fmt.Errorf("no sandbox for agent %s, thread %s: %w", req.AgentID, req.ThreadID, err))
	}
	if vm == "" {
		path, err := exec.LookPath(opts.Command[0])
		if err != nil {
			return b.reject(ctx, err)
		}
		if err := opts.exec(path, opts.Command, os.Environ()); err != nil {
			return b.reject(ctx, err)
		}
		return nil
	}
	defer b.close()
	if err := b.connect(start, vm); err != nil {
		return b.reject(ctx, fmt.Errorf("sandbox %s: %w", vm, late(err)))
	}
	if err := b.serve(ctx); err != nil {
		return b.fail(fmt.Errorf("sandbox %s: %w", vm, err))
	}
	return nil
}

// ensure reads the thread's identity from the environment and returns its VM,
// or "" if the thread runs on this host.
func (b *bridge) ensure(ctx context.Context) (vm string, req manager.EnsureRequest, err error) {
	socket := b.Getenv("OPENBOT_SANDBOX_SOCKET")
	req = manager.EnsureRequest{
		ServerID: b.Getenv("OPENBOT_SANDBOX_SERVER_ID"),
		AgentID:  b.Getenv("OPENBOT_SANDBOX_AGENT_ID"),
		ThreadID: b.Getenv("OPENBOT_SANDBOX_THREAD_ID"),
	}
	main := b.Getenv("OPENBOT_SANDBOX_MAIN")
	switch {
	case !filepath.IsAbs(socket):
		return "", req, errors.New("OPENBOT_SANDBOX_SOCKET must be an absolute path")
	case req.ServerID == "" || req.AgentID == "" || req.ThreadID == "":
		return "", req, errors.New("OPENBOT_SANDBOX_SERVER_ID, _AGENT_ID and _THREAD_ID must be set")
	case main != "0" && main != "1":
		return "", req, errors.New("OPENBOT_SANDBOX_MAIN must be 0 or 1")
	}
	isMain := main == "1"
	req.Main = &isMain
	b.api = manager.NewClient(socket)
	view, err := b.api.Ensure(ctx, req)
	if err != nil || view == nil {
		return "", req, err
	}
	return view.VM, req, nil
}

// connect opens the connection to the VM and starts omp there.
func (b *bridge) connect(ctx context.Context, vm string) (err error) {
	const local, shared = "OPENBOT_SANDBOX_LOCAL_READ_ROOTS", "OPENBOT_SANDBOX_SHARED_READ_ROOTS"
	b.files = &syncer{log: b.Stderr, lock: make(chan struct{}, 1), sent: map[string]string{}}
	if b.files.roots, err = parseRoots(b.Getenv(local)); err != nil {
		return fmt.Errorf("%s: %w", local, err)
	}
	if b.files.shared, err = parseRoots(b.Getenv(shared)); err != nil {
		return fmt.Errorf("%s: %w", shared, err)
	}
	if err := b.files.checkRoots(); err != nil {
		return err
	}
	if name := filepath.Base(b.Command[0]); name != "omp" {
		return fmt.Errorf("only omp runs in a VM, not %s", name)
	}
	if b.Config == "" {
		if b.Config, err = manager.DefaultConfigPath(); err != nil {
			return err
		}
	}
	if b.cfg, err = manager.LoadConfig(b.Config); err != nil {
		return err
	}
	if b.key, err = readKey("model_key_file", b.cfg.ModelKeyFile); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	b.modelsFile = filepath.Join(home, ".omp/agent/models.yml")

	var random [8]byte
	rand.Read(random[:])
	b.id = hex.EncodeToString(random[:])
	b.lease = &lease{api: b.api, vm: vm, id: "acp-" + b.id, log: b.Stderr}
	// Held until omp runs; after that only while a request is pending.
	if err := b.lease.hold(ctx); err != nil {
		return err
	}
	defer b.lease.drop()
	go b.lease.renew(b.life, b.renewEvery)

	// Not $TMPDIR: macOS allows a socket path 104 bytes.
	if b.dir, err = os.MkdirTemp("/tmp", "srv-openbot-"); err != nil {
		return err
	}
	if b.guest, err = b.open(ctx, vm, b.id, b.dir, b.Stderr); err != nil {
		return err
	}
	b.files.guest = b.guest
	upstream, err := url.Parse(b.cfg.ModelUpstream)
	if err != nil {
		return err
	}
	if b.modelPort, err = b.publish(ctx, "models", modelProxy(upstream, b.key)); err != nil {
		return err
	}
	if err := b.sendModels(ctx); err != nil {
		return err
	}
	env, err := b.publishServices(ctx, b.Getenv("OPENBOT_SANDBOX_AGENT_ID"))
	if err != nil {
		return err
	}
	b.omp, err = b.guest.start(ompCommand(b.id, env, b.Command[1:]))
	return err
}

// publish serves handler to the VM and returns its port there. On this host
// it listens on a socket only this user can reach.
func (b *bridge) publish(ctx context.Context, name string, handler http.Handler) (port int, err error) {
	socket := filepath.Join(b.dir, name)
	l, err := net.Listen("unix", socket)
	if err != nil {
		return 0, err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 30 * time.Second, ErrorLog: discardLog}
	go server.Serve(l)
	context.AfterFunc(b.life, func() { server.Close() })
	return b.guest.forward(ctx, socket)
}

// sendModels writes the VM's models.yml if this host's changed.
func (b *bridge) sendModels(ctx context.Context) error {
	source, err := os.ReadFile(b.modelsFile)
	if err != nil {
		return err
	}
	models, err := renderModels(source, b.cfg.ModelProvider, fmt.Sprintf("http://127.0.0.1:%d/v1", b.modelPort))
	if err != nil {
		return fmt.Errorf("%s: %w", b.modelsFile, err)
	}
	if bytes.Contains(models, []byte(b.key)) {
		return fmt.Errorf("%s: provider %s holds the model key outside apiKey", b.modelsFile, b.cfg.ModelProvider)
	}
	if bytes.Equal(models, b.models) {
		return nil
	}
	// In place: omp sees this very file through a bind mount.
	if _, err := b.guest.run(ctx, script(`cat >"$1"`, runDir(b.id)+"/models.yml"), bytes.NewReader(models)); err != nil {
		return fmt.Errorf("writing models.yml: %w", err)
	}
	b.models = models
	return nil
}

func (b *bridge) close() {
	if b.guest != nil {
		b.guest.close()
	}
	if b.lease != nil {
		b.lease.end()
	}
	if b.dir != "" {
		os.RemoveAll(b.dir)
	}
}

func (b *bridge) serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client, omp := make(chan error, 1), make(chan error, 1)
	go func() { client <- b.fromClient(ctx) }()
	go func() { omp <- b.fromGuest() }()
	select {
	case <-ctx.Done():
		return errors.New("the bridge was told to stop")
	case err := <-omp:
		return err
	case <-b.guest.done():
		return errors.New("the connection to the VM ended")
	case err := <-client:
		if err != nil {
			return err
		}
	}
	// The client closed its side. omp ends by itself; if not, the guard in the
	// VM ends it.
	b.omp.in.Close()
	select {
	case <-omp:
	case <-ctx.Done():
	case <-time.After(exitWait):
	}
	return nil
}

// reject answers the client's first request with cause and returns cause.
func (b *bridge) reject(ctx context.Context, cause error) error {
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		for {
			line, err := b.client.ReadBytes('\n')
			if msg, ok := parse(line); ok && msg.isRequest() {
				b.answerError(msg["id"], cause)
				return
			}
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-answered:
	case <-ctx.Done():
	case <-time.After(rejectWait):
	}
	return cause
}

// fail answers every pending request with cause and returns cause.
func (b *bridge) fail(cause error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range b.pending {
		b.answerError(id, cause)
	}
	return cause
}

// answerError reports cause to the client. The code is JSON-RPC's internal
// error: clients read others, such as "resource not found", as proof that a
// session is lost.
func (b *bridge) answerError(id json.RawMessage, cause error) {
	b.toClient(errorResponse(id, -32603, "srv-openbot: "+cause.Error()))
}

func (b *bridge) toClient(line []byte) error {
	b.outMu.Lock()
	defer b.outMu.Unlock()
	_, err := b.Stdout.Write(line)
	return err
}

func (b *bridge) toGuest(line []byte) error {
	b.inMu.Lock()
	defer b.inMu.Unlock()
	if _, err := b.omp.in.Write(line); err != nil {
		return fmt.Errorf("omp stopped reading: %w", err)
	}
	return nil
}

// fromClient passes the client's messages to omp until the client closes its
// side, which is no error.
func (b *bridge) fromClient(ctx context.Context) error {
	for {
		line, err := b.client.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if err := b.clientMessage(ctx, line); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading from the client: %w", err)
		}
	}
}

func (b *bridge) clientMessage(ctx context.Context, line []byte) error {
	msg, ok := parse(line)
	if !ok {
		fmt.Fprintf(b.Stderr, "srv-openbot: dropped %d bytes from the client that are no JSON-RPC message\n", len(line))
		return nil
	}
	method := msg.method()
	if msg.isRequest() {
		b.mu.Lock()
		b.pending[idKey(msg["id"])] = msg["id"]
		first := len(b.pending) == 1
		b.mu.Unlock()
		if first {
			if err := b.lease.hold(ctx); err != nil {
				return err
			}
		}
	}
	changed := false
	switch method {
	case "initialize":
		changed = true
		if err := msg.editParams(withoutHostAccess); err != nil {
			return err
		}
	case "session/new", "session/load", "session/resume", "session/fork":
		changed = true
		if err := b.sendModels(ctx); err != nil {
			return err
		}
		if err := b.files.sync(ctx, line); err != nil {
			return err
		}
		if err := msg.editParams(func(p message) error { return b.openParams(ctx, p) }); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
	case "session/list":
		changed = true
		if err := msg.editParams(func(p message) error {
			if cwd := p["cwd"]; cwd != nil && string(cwd) != "null" {
				p["cwd"] = encode(manager.Workspace)
			}
			return nil
		}); err != nil {
			return err
		}
	case "session/prompt", "_session/steering":
		if err := b.files.sync(ctx, line); err != nil {
			return err
		}
	}
	if changed {
		line = append(encode(msg), '\n')
	} else if line[len(line)-1] != '\n' {
		line = append(line, '\n')
	}
	return b.toGuest(line)
}

// withoutHostAccess makes sure omp is never told that it may use this host's
// files or terminals.
func withoutHostAccess(params message) error {
	return params.edit("clientCapabilities", func(c message) error {
		delete(c, "fs")
		delete(c, "terminal")
		delete(c, "auth")
		return nil
	})
}

// openParams maps the parameters that open a session to the VM.
func (b *bridge) openParams(ctx context.Context, params message) error {
	params["cwd"] = encode(manager.Workspace)
	delete(params, "additionalDirectories")
	raw := params["mcpServers"]
	if raw == nil || string(raw) == "null" {
		return nil
	}
	var servers []message
	if err := json.Unmarshal(raw, &servers); err != nil {
		return fmt.Errorf("mcpServers: %w", err)
	}
	for _, s := range servers {
		if err := b.bridgeMCP(ctx, s); err != nil {
			return err
		}
	}
	params["mcpServers"] = encode(servers)
	return nil
}

// fromGuest passes omp's messages to the client until omp ends, which is
// always an error: the client did not ask for it.
func (b *bridge) fromGuest() error {
	out := bufio.NewReader(b.omp.out)
	for {
		line, err := out.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if werr := b.guestMessage(line); werr != nil {
				return werr
			}
		}
		if err != nil {
			break
		}
	}
	if err := b.omp.wait(); err != nil {
		return fmt.Errorf("omp ended: %w", err)
	}
	return errors.New("omp ended")
}

func (b *bridge) guestMessage(line []byte) error {
	msg, ok := parse(line)
	if !ok {
		fmt.Fprintf(b.Stderr, "srv-openbot: dropped %d bytes from omp that are no JSON-RPC message\n", len(line))
		return nil
	}
	method := msg.method()
	// The VM's agent has no business with this host's files and terminals,
	// whatever the client would allow.
	if strings.HasPrefix(method, "fs/") || strings.HasPrefix(method, "terminal/") {
		if !msg.isRequest() {
			return nil
		}
		return b.toGuest(errorResponse(msg["id"], -32601, method+" is not available: this session runs in a VM"))
	}
	if line[len(line)-1] != '\n' {
		line = append(line, '\n')
	}
	if err := b.toClient(line); err != nil {
		return fmt.Errorf("writing to the client: %w", err)
	}
	if method == "" && msg["id"] != nil {
		b.mu.Lock()
		key := idKey(msg["id"])
		_, known := b.pending[key]
		delete(b.pending, key)
		last := known && len(b.pending) == 0
		b.mu.Unlock()
		if last {
			go b.lease.drop()
		}
	}
	return nil
}

// message is a JSON object whose values stay as they were written.
type message map[string]json.RawMessage

func parse(line []byte) (message, bool) {
	var m message
	if err := json.Unmarshal(line, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func (m message) method() string {
	var s string
	json.Unmarshal(m["method"], &s)
	return s
}

func (m message) isRequest() bool {
	return m.method() != "" && m["id"] != nil && string(m["id"]) != "null"
}

// edit changes the object at key, which may be missing.
func (m message) edit(key string, f func(message) error) error {
	v := message{}
	if raw := m[key]; raw != nil && string(raw) != "null" {
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	if err := f(v); err != nil {
		return err
	}
	m[key] = encode(v)
	return nil
}

func (m message) editParams(f func(message) error) error { return m.edit("params", f) }

// encode marshals v, which cannot fail for the types used here.
func encode(v any) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func errorResponse(id json.RawMessage, code int, text string) []byte {
	return append(encode(map[string]any{
		"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": text},
	}), '\n')
}

// idKey identifies a request by its id however the id is written.
func idKey(id json.RawMessage) string {
	var s string
	if json.Unmarshal(id, &s) == nil {
		return "s" + s
	}
	return "n" + string(id)
}

// lease keeps the VM running while it is held at least once.
type lease struct {
	api    *manager.Client
	vm, id string
	log    io.Writer

	mu    sync.Mutex
	holds int
	taken bool
}

// hold takes the lease unless it is held already. It fails if the VM does not
// run.
func (l *lease) hold(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.taken {
		if err := l.api.Lease(ctx, l.vm, l.id, leaseTTL); err != nil {
			return fmt.Errorf("taking a lease: %w", err)
		}
		l.taken = true
	}
	l.holds++
	return nil
}

func (l *lease) drop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.holds--
	if l.holds == 0 {
		l.release()
	}
}

// end releases the lease however often it is held.
func (l *lease) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.holds = 0
	if l.taken {
		l.release()
	}
}

// release may fail: the lease then expires by itself.
func (l *lease) release() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := l.api.Unlease(ctx, l.vm, l.id); err != nil {
		fmt.Fprintf(l.log, "srv-openbot: releasing the lease: %v\n", err)
	}
	l.taken = false
}

func (l *lease) renew(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		l.mu.Lock()
		if l.holds > 0 {
			err := l.api.Lease(ctx, l.vm, l.id, leaseTTL)
			l.taken = err == nil
			if err != nil {
				fmt.Fprintf(l.log, "srv-openbot: renewing the lease: %v\n", err)
			}
		}
		l.mu.Unlock()
	}
}

func parseRoots(text string) ([]string, error) {
	var roots []string
	if err := json.Unmarshal([]byte(text), &roots); err != nil {
		return nil, fmt.Errorf("want a JSON array of directories: %w", err)
	}
	for i, root := range roots {
		if !filepath.IsAbs(root) || strings.ContainsRune(root, 0) || filepath.Clean(root) == "/" {
			return nil, fmt.Errorf("%q is not an absolute directory below /", root)
		}
		roots[i] = filepath.Clean(root)
	}
	slices.Sort(roots)
	return slices.Compact(roots), nil
}
