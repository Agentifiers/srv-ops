// Package manager runs one srv microVM per OpenBot thread or agent: it
// creates, prepares, stops and deletes them, and serves the HTTP API OpenBot
// and its Pi extension use.
package manager

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
)

const (
	// fanoutConcurrency bounds the requests srv-front answers by asking
	// every backend.
	fanoutConcurrency = 4
	// opTimeout bounds one inspect, list, stop or delete.
	opTimeout = 2 * time.Minute
	// setupTimeout bounds filling a workspace: clone or copy, plus the
	// setup script.
	setupTimeout = 15 * time.Minute
)

// apiError is an error with the HTTP status that tells the client what to do
// about it.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func apiErrorf(status int, format string, args ...any) error {
	return &apiError{status: status, msg: fmt.Sprintf(format, args...)}
}

var (
	// errGone: srv definitely has no VM for the sandbox. An unreachable
	// backend never causes it.
	errGone = errors.New("the VM no longer exists in srv")
	errFull = &apiError{http.StatusServiceUnavailable, "max_running VMs are running; stop one or raise max_running"}
)

// sandbox is one registered VM. Whoever holds lock may run srv commands on
// the VM and move the record's state. The record itself is guarded by
// Manager.mu.
type sandbox struct {
	id   string
	lock chan struct{}
	rec  Record
}

func (sb *sandbox) acquire(ctx context.Context) error {
	select {
	case sb.lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (sb *sandbox) tryAcquire() bool {
	select {
	case sb.lock <- struct{}{}:
		return true
	default:
		return false
	}
}

func (sb *sandbox) release() { <-sb.lock }

// flight is one provisioning that every concurrent ensure for its owner waits
// for.
type flight struct {
	done chan struct{}
	view View
	err  error
}

// Manager owns the registry. Provisioning runs on its own context, so a
// client that hangs up does not abort the work others wait for.
type Manager struct {
	cfg    *Config
	ctx    context.Context
	cancel context.CancelFunc
	store  *store
	srv    *srv.Client
	run    srv.Runner
	pipe   Pipe
	log    *slog.Logger
	now    func() time.Time

	pollWait     time.Duration
	branchWait   time.Duration
	snapshotWait time.Duration

	wake chan struct{}
	wg   sync.WaitGroup

	mu        sync.Mutex
	sandboxes map[string]*sandbox
	// threads holds each server's latest snapshot since the daemon started;
	// published is closed and replaced when one arrives.
	threads     map[string][]Thread
	published   chan struct{}
	flights     map[Owner]*flight
	refillAfter time.Time
}

// New loads the registry in cfg.StateDir and takes its lock. run and pipe
// execute ssh; pass srv.ExecRunner and ExecPipe outside tests.
func New(cfg *Config, run srv.Runner, pipe Pipe, log *slog.Logger) (*Manager, error) {
	st, err := openStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	recs, err := st.list()
	if err != nil {
		st.close()
		return nil, err
	}
	m := &Manager{
		cfg:          cfg,
		store:        st,
		srv:          srv.NewClient(cfg.SrvHost, run, srv.Limit(fanoutConcurrency)),
		run:          run,
		pipe:         pipe,
		log:          log,
		now:          time.Now,
		pollWait:     time.Second,
		branchWait:   2 * time.Minute,
		snapshotWait: 15 * time.Second,
		wake:         make(chan struct{}, 1),
		sandboxes:    make(map[string]*sandbox, len(recs)),
		threads:      map[string][]Thread{},
		published:    make(chan struct{}),
		flights:      map[Owner]*flight{},
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	for _, r := range recs {
		m.sandboxes[r.ID] = &sandbox{id: r.ID, lock: make(chan struct{}, 1), rec: r}
	}
	return m, nil
}

// Close aborts running work and releases the registry. Interrupted sandboxes
// keep their state and resume when the next daemon starts.
func (m *Manager) Close() {
	m.interrupt()
	m.wg.Wait()
	m.store.close()
}

func (m *Manager) interrupt() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancel()
}

// background runs f unless the manager is closing.
func (m *Manager) background(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() == nil {
		m.wg.Go(f)
	}
}

func (m *Manager) nudge() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) sleep(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(m.pollWait):
		return nil
	}
}

func (m *Manager) record(sb *sandbox) Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return sb.rec
}

func (m *Manager) all() []*sandbox {
	m.mu.Lock()
	defer m.mu.Unlock()
	sbs := make([]*sandbox, 0, len(m.sandboxes))
	for _, sb := range m.sandboxes {
		sbs = append(sbs, sb)
	}
	return sbs
}

// find returns the sandbox of o, if any.
func (m *Manager) find(o Owner) *sandbox {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.findLocked(o)
}

func (m *Manager) findLocked(o Owner) *sandbox {
	for _, sb := range m.sandboxes {
		if sb.rec.Owner == o {
			return sb
		}
	}
	return nil
}

// lockID returns the registered sandbox id with its lock held.
func (m *Manager) lockID(ctx context.Context, id string) (*sandbox, error) {
	m.mu.Lock()
	sb := m.sandboxes[id]
	m.mu.Unlock()
	if sb != nil {
		if err := sb.acquire(ctx); err != nil {
			return nil, err
		}
		m.mu.Lock()
		registered := m.sandboxes[id] == sb
		m.mu.Unlock()
		if registered {
			return sb, nil
		}
		sb.release()
	}
	return nil, apiErrorf(http.StatusNotFound, "no sandbox %q", id)
}

// update persists a change that leaves the state alone. An error from edit
// cancels it.
func (m *Manager) update(sb *sandbox, edit func(*Record) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updateLocked(sb, edit)
}

func (m *Manager) updateLocked(sb *sandbox, edit func(*Record) error) error {
	next := sb.rec
	if err := edit(&next); err != nil {
		return err
	}
	if err := m.store.put(&next); err != nil {
		return err
	}
	sb.rec = next
	return nil
}

// transition is the only way a sandbox changes state. The caller holds its
// lock. edit sees the record in its old state and may veto the move; the
// check and the move are one step, so nothing (such as a new lease) can slip
// in between.
func (m *Manager) transition(sb *sandbox, to State, edit func(*Record) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.transitionLocked(sb, to, edit)
}

func (m *Manager) transitionLocked(sb *sandbox, to State, edit func(*Record) error) error {
	from := sb.rec.State
	if err := from.check(to); err != nil {
		return err
	}
	if to == Starting && !from.running() && m.runningLocked() >= m.cfg.MaxRunning {
		return errFull
	}
	err := m.updateLocked(sb, func(r *Record) error {
		r.Error = ""
		if edit != nil {
			if err := edit(r); err != nil {
				return err
			}
		}
		r.State = to
		return nil
	})
	if err == nil && from != to {
		m.log.Info("sandbox", "id", sb.id, "from", from, "to", to, "error", sb.rec.Error)
	}
	return err
}

// fail moves sb to a failed state and returns cause.
func (m *Manager) fail(sb *sandbox, to State, cause error) error {
	err := m.transition(sb, to, func(r *Record) error {
		r.Error = cause.Error()
		return nil
	})
	return errors.Join(cause, err)
}

func (m *Manager) runningLocked() int {
	n := 0
	for _, sb := range m.sandboxes {
		if sb.rec.State.running() {
			n++
		}
	}
	return n
}

// registerLocked writes the record of a VM about to be created and returns
// its sandbox with the lock held.
func (m *Manager) registerLocked(o Owner, shape Shape, branchFrom string) (*sandbox, error) {
	if m.runningLocked() >= m.cfg.MaxRunning {
		return nil, errFull
	}
	var b [8]byte
	rand.Read(b[:])
	now := m.now().UTC()
	rec := Record{
		ID:           "ob-" + hex.EncodeToString(b[:]),
		State:        Creating,
		Owner:        o,
		Shape:        shape,
		BranchFrom:   branchFrom,
		CreatedAt:    now,
		LastActiveAt: now,
	}
	if err := m.store.put(&rec); err != nil {
		return nil, err
	}
	sb := &sandbox{id: rec.ID, lock: make(chan struct{}, 1), rec: rec}
	sb.lock <- struct{}{}
	m.sandboxes[sb.id] = sb
	m.log.Info("sandbox", "id", sb.id, "to", Creating, "agent", o.AgentID, "thread", o.ThreadID)
	return sb, nil
}

// forget drops the record of a VM that srv no longer has.
func (m *Manager) forget(sb *sandbox) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.store.delete(sb.id); err != nil {
		return err
	}
	delete(m.sandboxes, sb.id)
	m.log.Info("sandbox removed", "id", sb.id)
	return nil
}

// admit runs f, which books a running VM, giving up a spare VM for it if the
// limit is reached.
func (m *Manager) admit(f func() error) error {
	for {
		err := f()
		if !errors.Is(err, errFull) || !m.evictSpare() {
			return err
		}
	}
}

func (m *Manager) evictSpare() bool {
	for _, sb := range m.all() {
		if m.record(sb).State != Spare || !sb.tryAcquire() {
			continue
		}
		err := m.destroySpare(sb)
		sb.release()
		if err == nil {
			return true
		}
	}
	return false
}

// destroySpare deletes sb unless it was claimed before its lock was taken.
func (m *Manager) destroySpare(sb *sandbox) error {
	return m.destroy(sb, func(r *Record) error {
		if r.State != Spare {
			return errNotDue
		}
		return nil
	})
}

// View is a sandbox as clients see it.
type View struct {
	ID          string `json:"id"`
	VM          string `json:"vm"`
	Host        string `json:"host"`
	State       string `json:"state"`
	SSHTarget   string `json:"sshTarget"`
	Workspace   string `json:"workspace"`
	PreviewHost string `json:"previewHost"`
}

func (r *Record) view() View {
	return View{
		ID:          r.ID,
		VM:          r.ID,
		Host:        r.Host,
		State:       r.State.api(),
		SSHTarget:   "root@" + r.ID,
		Workspace:   Workspace,
		PreviewHost: r.ID,
	}
}

func (m *Manager) view(sb *sandbox) View {
	rec := m.record(sb)
	return rec.view()
}

// ensure brings o's sandbox to ready, creating it if needed. Concurrent calls
// for one owner share the work.
func (m *Manager) ensure(ctx context.Context, o Owner) (View, error) {
	m.mu.Lock()
	f := m.flights[o]
	if f == nil {
		if m.ctx.Err() != nil {
			m.mu.Unlock()
			return View{}, apiErrorf(http.StatusServiceUnavailable, "srv-openbot is shutting down")
		}
		f = &flight{done: make(chan struct{})}
		m.flights[o] = f
		m.wg.Go(func() {
			v, err := m.provision(m.ctx, o)
			if err != nil {
				m.log.Error("ensure", "agent", o.AgentID, "thread", o.ThreadID, "error", err)
			}
			m.mu.Lock()
			f.view, f.err = v, err
			delete(m.flights, o)
			m.mu.Unlock()
			close(f.done)
		})
	}
	m.mu.Unlock()
	select {
	case <-f.done:
		return f.view, f.err
	case <-ctx.Done():
		return View{}, ctx.Err()
	}
}

// resumeID is ensure for a sandbox named by its id.
func (m *Manager) resumeID(ctx context.Context, id string) (View, error) {
	m.mu.Lock()
	sb := m.sandboxes[id]
	var o Owner
	if sb != nil {
		o = sb.rec.Owner
	}
	m.mu.Unlock()
	switch {
	case sb == nil:
		return View{}, apiErrorf(http.StatusNotFound, "no sandbox %q", id)
	case o.AgentID == "":
		return View{}, apiErrorf(http.StatusConflict, "%s is a spare VM", id)
	}
	return m.ensure(ctx, o)
}

// stopID stops a sandbox now, whatever its leases.
func (m *Manager) stopID(ctx context.Context, id string) (View, error) {
	sb, err := m.lockID(ctx, id)
	if err != nil {
		return View{}, err
	}
	defer sb.release()
	switch state := m.record(sb).State; {
	case !state.hasWorkspace():
		return View{}, apiErrorf(http.StatusConflict, "%s is %s; only a prepared sandbox can be stopped", id, state)
	case state != Stopped:
		if err := m.stop(sb, dropLeases); err != nil {
			return View{}, err
		}
	}
	return m.view(sb), nil
}

// deleteID deletes a sandbox now, whatever its leases.
func (m *Manager) deleteID(ctx context.Context, id string) error {
	sb, err := m.lockID(ctx, id)
	if err != nil {
		return err
	}
	defer sb.release()
	return m.destroy(sb, dropLeases)
}

func dropLeases(r *Record) error {
	r.Leases = nil
	return nil
}

// lease grants or renews a lease. It never lands on a VM that is about to
// stop: a sandbox leaves Ready in one step with the check that it has no
// lease, so either the lease is there first and the stop is off, or this call
// waits for the operation and finds the sandbox stopped.
func (m *Manager) lease(ctx context.Context, id, leaseID string, ttl time.Duration) (time.Time, error) {
	var expiry time.Time
	grant := func(r *Record) error {
		if r.State != Ready {
			return apiErrorf(http.StatusConflict, "sandbox %s is %s; ensure it first", id, r.State)
		}
		now := m.now().UTC()
		expiry = now.Add(ttl)
		leases := make(map[string]time.Time, len(r.Leases)+1)
		for k, v := range r.Leases {
			if now.Before(v) {
				leases[k] = v
			}
		}
		leases[leaseID] = expiry
		r.Leases, r.LastActiveAt = leases, now
		return nil
	}
	m.mu.Lock()
	sb := m.sandboxes[id]
	if sb != nil && sb.rec.State == Ready {
		defer m.mu.Unlock()
		err := m.updateLocked(sb, grant)
		return expiry, err
	}
	m.mu.Unlock()
	sb, err := m.lockID(ctx, id)
	if err != nil {
		return time.Time{}, err
	}
	defer sb.release()
	err = m.update(sb, grant)
	return expiry, err
}

// unlease drops a lease. An unknown lease or sandbox is fine.
func (m *Manager) unlease(id, leaseID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb := m.sandboxes[id]
	if sb == nil {
		return nil
	}
	if _, ok := sb.rec.Leases[leaseID]; !ok {
		return nil
	}
	return m.updateLocked(sb, func(r *Record) error {
		r.Leases = maps.Clone(r.Leases)
		delete(r.Leases, leaseID)
		r.LastActiveAt = m.now().UTC()
		return nil
	})
}

// brief shortens a failed command to its exit status and the end of its
// stderr; the ssh command line says nothing the caller does not know.
func brief(what string, err error) error {
	var ce *srv.CommandError
	if !errors.As(err, &ce) {
		return fmt.Errorf("%s: %w", what, err)
	}
	const limit = 2000
	msg := strings.TrimSpace(ce.Stderr)
	if len(msg) > limit {
		msg = "…" + strings.ToValidUTF8(msg[len(msg)-limit:], "")
	}
	if msg == "" {
		return fmt.Errorf("%s: %w", what, ce.Err)
	}
	return fmt.Errorf("%s: %w: %s", what, ce.Err, msg)
}
