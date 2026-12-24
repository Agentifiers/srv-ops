package manager

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
)

const (
	sweepInterval     = 30 * time.Second
	reconcileInterval = 10 * time.Minute
	// archiveGrace covers the moment between an ensure and its first lease.
	archiveGrace = time.Minute
	// agentGrace is how long the VMs of a deleted agent are kept, in case
	// OpenBot's list only missed the agent for a moment.
	agentGrace = time.Minute
	// refillBackoff follows a failed attempt to create a spare VM.
	refillBackoff = 5 * time.Minute
)

// errNotDue vetoes a stop or delete whose reason is gone.
var errNotDue = errors.New("no longer due")

// Run reconciles, reaps, deletes and refills until Close.
func (m *Manager) Run() {
	var reconciled time.Time
	for {
		if m.now().Sub(reconciled) >= reconcileInterval {
			if err := m.reconcile(); err != nil {
				m.log.Warn("reconcile put off", "error", err)
			} else {
				reconciled = m.now()
			}
		}
		m.sweep()
		m.refill()
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
		case <-time.After(sweepInterval):
		}
	}
}

// each runs f on every sandbox whose lock is free, in parallel and with the
// lock held. A busy sandbox is being taken care of.
func (m *Manager) each(f func(*sandbox)) {
	var wg sync.WaitGroup
	for _, sb := range m.all() {
		if sb.tryAcquire() {
			wg.Go(func() {
				defer sb.release()
				f(sb)
			})
		}
	}
	wg.Wait()
}

// dueLocked returns the state the loop should move r to next, or "" to leave
// it alone.
func (m *Manager) dueLocked(r *Record) State {
	now := m.now()
	if r.State == Deleting {
		return Deleting
	}
	if r.AgentID == "" || r.leased(now) {
		return ""
	}
	if r.DeleteAfter != nil && !now.Before(*r.DeleteAfter) {
		return Deleting
	}
	idle := now.Sub(r.LastActiveAt)
	expired := idle >= m.cfg.IdleTimeout.Duration
	switch r.State {
	case Creating, Setup, SetupFailed:
		if expired { // nothing in it to keep
			return Deleting
		}
	case Ready, Starting:
		if expired || idle >= archiveGrace && m.archivedLocked(r.Owner) {
			return Stopping
		}
	case Stopping:
		return Stopping
	}
	return ""
}

// sweep stops and deletes what is due.
func (m *Manager) sweep() {
	m.each(func(sb *sandbox) {
		m.mu.Lock()
		due := m.dueLocked(&sb.rec)
		m.mu.Unlock()
		// Decide again in the same step as the transition: a lease may have
		// come in.
		still := func(r *Record) error {
			if m.dueLocked(r) != due {
				return errNotDue
			}
			return nil
		}
		var err error
		switch due {
		case Stopping:
			err = m.stop(sb, still)
		case Deleting:
			err = m.destroy(sb, still)
		}
		if err != nil && !errors.Is(err, errNotDue) {
			m.log.Error("sweep", "id", sb.id, "error", err)
		}
	})
}

// reconcile compares the registry with srv's inventory and resumes work a
// previous daemon left unfinished. If any backend does not answer it changes
// nothing.
func (m *Manager) reconcile() error {
	ctx, cancel := context.WithTimeout(m.ctx, opTimeout)
	defer cancel()
	insts, err := m.srv.List(ctx)
	if err != nil {
		return brief("srv list", err)
	}
	listed := make(map[string]srv.Instance, len(insts))
	for _, inst := range insts {
		listed[inst.Name] = inst
	}
	m.each(func(sb *sandbox) {
		if err := m.refresh(sb, listed); err != nil {
			m.log.Error("reconcile", "id", sb.id, "error", err)
		}
	})
	for _, sb := range m.all() {
		rec := m.record(sb)
		switch {
		case rec.AgentID == "" && rec.State == Creating:
			m.background(func() { m.finishSpare(sb) })
		case rec.AgentID != "" && (rec.State == Creating || rec.State == Setup):
			m.background(func() { m.ensure(m.ctx, rec.Owner) })
		}
	}
	return nil
}

// refresh corrects the state of a locked sandbox whose VM changed behind our
// back, such as in a host reboot. The inventory may be older than the record,
// so it only says where to look.
func (m *Manager) refresh(sb *sandbox, listed map[string]srv.Instance) error {
	rec := m.record(sb)
	if !rec.State.hasWorkspace() && rec.State != Spare {
		return nil
	}
	if inst, ok := listed[sb.id]; ok {
		if rec.Host == "" && inst.Host != "" {
			err := m.update(sb, func(r *Record) error {
				r.Host = inst.Host
				return nil
			})
			if err != nil {
				return err
			}
		}
		if inst.State == srv.StateReady && (rec.State == Ready || rec.State == Spare) || inst.State == srv.StateStopped && rec.State == Stopped {
			return nil
		}
	}
	inst, err := m.inspect(m.ctx, sb)
	gone := errors.Is(err, errGone)
	switch {
	case err != nil && !gone:
		return err
	case rec.State == Spare:
		if gone {
			return m.forget(sb)
		}
		if inst.State != srv.StateReady {
			return m.destroySpare(sb)
		}
	case gone:
		if rec.State != Failed {
			m.fail(sb, Failed, errGone)
		}
	case inst.State == srv.StateReady:
		return m.transition(sb, Ready, nil)
	case inst.State == srv.StateStopped:
		return m.transition(sb, Stopped, nil)
	}
	return nil
}

// refill deletes spare VMs nobody would claim and creates missing ones.
func (m *Manager) refill() {
	want := m.cfg.spares()
	var surplus, missing []*sandbox
	m.mu.Lock()
	for _, sb := range m.sandboxes {
		if sb.rec.AgentID != "" || sb.rec.State != Creating && sb.rec.State != Spare {
			continue
		}
		if want[sb.rec.Shape] > 0 {
			want[sb.rec.Shape]--
		} else if sb.rec.State == Spare {
			surplus = append(surplus, sb)
		}
	}
	if m.ctx.Err() == nil && !m.now().Before(m.refillAfter) {
	create:
		for shape, n := range want {
			for range n {
				sb, err := m.registerLocked(Owner{}, shape, "")
				if err != nil {
					if !errors.Is(err, errFull) {
						m.log.Error("warm pool", "error", err)
					}
					break create
				}
				missing = append(missing, sb)
			}
		}
	}
	m.mu.Unlock()
	for _, sb := range surplus {
		if sb.tryAcquire() {
			if err := m.destroySpare(sb); err != nil && !errors.Is(err, errNotDue) {
				m.log.Error("warm pool", "id", sb.id, "error", err)
			}
			sb.release()
		}
	}
	for _, sb := range missing {
		m.background(func() {
			defer sb.release()
			m.createSpare(sb, true)
		})
	}
}

// finishSpare completes a spare VM a previous daemon started to create.
func (m *Manager) finishSpare(sb *sandbox) {
	if !sb.tryAcquire() {
		return
	}
	defer sb.release()
	if m.record(sb).State == Creating {
		m.createSpare(sb, false)
	}
}

func (m *Manager) createSpare(sb *sandbox, fresh bool) {
	if err := m.create(m.ctx, sb, fresh); err != nil {
		m.log.Error("warm pool", "id", sb.id, "error", err)
		m.mu.Lock()
		m.refillAfter = m.now().Add(refillBackoff)
		m.mu.Unlock()
	}
}

// Thread is one entry of a server's thread snapshot.
type Thread struct {
	AgentID  string `json:"agentId"`
	ThreadID string `json:"threadId"`
	Main     bool   `json:"main"`
	State    string `json:"state"`
	BranchOf string `json:"branchOf,omitempty"`
}

// setThreads replaces a server's thread snapshot and derives from it which
// sandboxes are scheduled for deletion: soon if their agent is gone, after
// cfg.Retention if only their thread is. A list without any thread is more
// likely a lost OpenBot profile than the end of every agent, so it gets the
// long wait too.
func (m *Manager) setThreads(serverID string, threads []Thread) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.threads[serverID] = threads
	close(m.published)
	m.published = make(chan struct{})
	type key struct{ agent, thread string }
	present := make(map[key]bool, 2*len(threads))
	for _, t := range threads {
		present[key{t.AgentID, t.ThreadID}] = true
		// A VM shared by an agent's threads stays while any of them does.
		present[key{t.AgentID, ""}] = true
	}
	now := m.now().UTC()
	threadExpiry, agentExpiry := now.Add(m.cfg.Retention.Duration), now.Add(agentGrace)
	var errs []error
	for _, sb := range m.sandboxes {
		r := &sb.rec
		if r.AgentID == "" || r.ServerID != serverID {
			continue
		}
		var want *time.Time
		if !present[key{r.AgentID, r.ThreadID}] {
			if m.flights[r.Owner] != nil {
				continue // in use, whatever this snapshot missed
			}
			want = &threadExpiry
			if len(threads) > 0 && !present[key{r.AgentID, ""}] {
				want = &agentExpiry
			}
		}
		// A date that is set may move forward, never back.
		if want == nil && r.DeleteAfter == nil || want != nil && r.DeleteAfter != nil && !want.Before(*r.DeleteAfter) {
			continue
		}
		errs = append(errs, m.updateLocked(sb, func(r *Record) error {
			r.DeleteAfter = want
			return nil
		}))
	}
	return errors.Join(errs...)
}

// archivedLocked reports whether every thread that uses o's sandbox is
// archived.
func (m *Manager) archivedLocked(o Owner) bool {
	agent := m.cfg.agent(o.AgentID)
	archived := false
	for _, t := range m.threads[o.ServerID] {
		if t.AgentID != o.AgentID {
			continue
		}
		if t.ThreadID != o.ThreadID {
			if to, ok := agent.owner(o.ServerID, t.AgentID, t.ThreadID, t.Main); !ok || to != o {
				continue
			}
		}
		if t.State != "archived" {
			return false
		}
		archived = true
	}
	return archived
}
