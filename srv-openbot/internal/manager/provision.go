package manager

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Agentifiers/srv-ops/pkg/srv"
)

// maxFailures is how many srv requests in a row may fail before a wait gives
// up; a backend that stays away should fail an ensure, not hang it.
const maxFailures = 5

// errRetry reports that the sandbox was removed and the owner needs a new
// one.
var errRetry = errors.New("the sandbox was removed")

func (r *Record) target() string { return srv.Target(r.ID, r.Host) }

// provision returns o's sandbox, ready to use.
func (m *Manager) provision(ctx context.Context, o Owner) (View, error) {
	agent := m.cfg.agent(o.AgentID)
	branchFrom := ""
	for attempt := 1; ; attempt++ {
		sb, fresh, err := m.claim(ctx, o, m.cfg.shape(agent), branchFrom)
		if err != nil {
			return View{}, err
		}
		if !m.record(sb).State.hasWorkspace() {
			branchFrom = m.record(sb).BranchFrom
		}
		err = m.advance(ctx, sb, agent, fresh)
		v := m.view(sb)
		sb.release()
		if err == nil {
			return v, nil
		}
		if !errors.Is(err, errRetry) || attempt == 3 {
			return View{}, err
		}
	}
}

// claim returns o's sandbox with its lock held: the registered one, else a
// spare of the right shape, else a new record (fresh) whose VM does not exist
// yet.
func (m *Manager) claim(ctx context.Context, o Owner, shape Shape, branchFrom string) (sb *sandbox, fresh bool, err error) {
	for {
		have := m.find(o)
		if have == nil {
			break
		}
		sb, err := m.lockID(ctx, have.id)
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusNotFound {
			continue // removed while we waited
		}
		return sb, false, err
	}
	if branchFrom == "" && o.ThreadID != "" {
		if branchFrom, err = m.awaitBranchSource(ctx, o); err != nil {
			return nil, false, err
		}
	}
	err = m.admit(func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, spare := range m.sandboxes {
			if spare.rec.State != Spare || spare.rec.Shape != shape || !spare.tryAcquire() {
				continue
			}
			err := m.transitionLocked(spare, Setup, func(r *Record) error {
				r.Owner, r.BranchFrom, r.LastActiveAt = o, branchFrom, m.now().UTC()
				return nil
			})
			if err != nil {
				spare.release()
				return err
			}
			sb = spare
			return nil
		}
		var err error
		sb, err = m.registerLocked(o, shape, branchFrom)
		fresh = err == nil
		return err
	})
	if err != nil {
		return nil, false, err
	}
	m.nudge() // refill the warm pool
	return sb, fresh, nil
}

// advance takes a locked sandbox from whatever state it is in to Ready.
func (m *Manager) advance(ctx context.Context, sb *sandbox, agent Agent, fresh bool) error {
	booted := false
	switch m.record(sb).State {
	case Deleting:
		if err := m.destroy(sb, nil); err != nil {
			return err
		}
		return errRetry
	case Creating:
		if err := m.create(ctx, sb, fresh); err != nil {
			return err
		}
		booted = true
		fallthrough
	case Setup, SetupFailed:
		if err := m.setup(ctx, sb, agent, booted); err != nil {
			return err
		}
	default:
		if err := m.resume(ctx, sb); err != nil {
			return err
		}
	}
	if err := m.installOMP(ctx, sb); err != nil {
		return err
	}
	return m.update(sb, func(r *Record) error {
		r.LastActiveAt, r.DeleteAfter = m.now().UTC(), nil
		return nil
	})
}

// create makes sb's VM and waits until it answers SSH. A VM that fails before
// it has a workspace is deleted again. If the record is not fresh, an earlier
// daemon may have run `srv new` already; as long as srv cannot say whether it
// did, the record stays and nothing is created.
func (m *Manager) create(ctx context.Context, sb *sandbox, fresh bool) error {
	exists := false
	if !fresh {
		_, err := m.inspect(ctx, sb)
		if err != nil && !errors.Is(err, errGone) {
			return err
		}
		exists = err == nil
	}
	if !exists {
		rec := m.record(sb)
		nctx, cancel := context.WithTimeout(ctx, m.cfg.ReadyTimeout.Duration)
		err := m.srv.New(nctx, sb.id, rec.Image, rec.srvArgs()...)
		cancel()
		if refused(err) {
			return errors.Join(apiErrorf(http.StatusServiceUnavailable, "%v", brief("srv has no room for a VM", err)), m.forget(sb))
		}
		if err != nil {
			return m.discard(ctx, sb, brief("srv new", err))
		}
	}
	if err := m.boot(ctx, sb); err != nil {
		return m.discard(ctx, sb, err)
	}
	next := Setup
	if m.record(sb).AgentID == "" {
		if err := m.installOMP(ctx, sb); err != nil {
			return m.discard(ctx, sb, err)
		}
		next = Spare
	}
	return m.transition(sb, next, nil)
}

// refused reports srv's admission refusal, after which nothing was allocated.
func refused(err error) bool {
	var exit interface{ ExitCode() int }
	return errors.As(err, &exit) && exit.ExitCode() == 3
}

// discard deletes a VM whose creation failed and returns cause. When the
// daemon is stopping it leaves the sandbox for the next one to finish.
func (m *Manager) discard(ctx context.Context, sb *sandbox, cause error) error {
	if ctx.Err() != nil {
		return cause
	}
	if err := m.destroy(sb, nil); err != nil {
		return fmt.Errorf("%w; cleanup failed and will be retried: %v", cause, err)
	}
	return cause
}

// setup fills the workspace of a VM that never had one.
func (m *Manager) setup(ctx context.Context, sb *sandbox, agent Agent, booted bool) error {
	if err := m.transition(sb, Setup, nil); err != nil {
		return err
	}
	var err error
	if !booted {
		err = m.boot(ctx, sb)
		if errors.Is(err, errGone) {
			return errors.Join(errRetry, m.forget(sb))
		}
	}
	if err == nil {
		err = m.fillWorkspace(ctx, sb, agent)
	}
	switch {
	case err == nil:
		return m.transition(sb, Ready, nil)
	case ctx.Err() != nil:
		return err // the next daemon resumes the setup
	default:
		return m.fail(sb, SetupFailed, err)
	}
}

// resume makes a sandbox that has a workspace run and answer SSH. It creates
// nothing: if the VM is gone, so is the workspace, and only a person can
// decide to start over.
func (m *Manager) resume(ctx context.Context, sb *sandbox) error {
	state := m.record(sb).State
	if state == Ready {
		if _, err := m.guest(ctx, sb.id, nil, "true"); err == nil {
			return nil
		}
	}
	inst, err := m.inspect(ctx, sb)
	switch {
	case errors.Is(err, errGone) || err == nil && inst.State == srv.StateDeleting:
		return m.fail(sb, Failed, fmt.Errorf("sandbox %s: %w; run `srv-openbot delete %s` to start over with an empty workspace", sb.id, errGone, sb.id))
	case err != nil:
		return err // unknown, so the state stays
	case state == Ready && inst.State == srv.StateReady:
		wctx, cancel := context.WithTimeout(ctx, m.cfg.ReadyTimeout.Duration)
		defer cancel()
		return m.waitSSH(wctx, sb.id)
	}
	err = m.admit(func() error { return m.transition(sb, Starting, nil) })
	if err != nil {
		return err
	}
	if err := m.boot(ctx, sb); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return m.fail(sb, Failed, err)
	}
	return m.transition(sb, Ready, nil)
}

// inspect returns errGone if srv definitely has no such VM.
func (m *Manager) inspect(ctx context.Context, sb *sandbox) (srv.Instance, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	rec := m.record(sb)
	inst, err := m.srv.Inspect(ctx, rec.target())
	switch {
	case errors.Is(err, srv.ErrNotFound) || err == nil && inst.State == srv.StateDeleted:
		return srv.Instance{}, errGone
	case err != nil:
		return srv.Instance{}, brief("srv inspect "+rec.target(), err)
	}
	return inst, nil
}

// boot waits until the VM is ready and answers SSH, starting it if it is
// down, and records its host on the way.
func (m *Manager) boot(ctx context.Context, sb *sandbox) error {
	wctx, cancel := context.WithTimeout(ctx, m.cfg.ReadyTimeout.Duration)
	defer cancel()
	var startErr error
	started, failures, last := false, 0, ""
	for {
		if err := m.recordHost(wctx, sb); err != nil {
			return err
		}
		rec := m.record(sb)
		inst, err := m.inspect(wctx, sb)
		switch {
		case errors.Is(err, errGone):
			return err
		case err != nil:
			if failures++; failures == maxFailures {
				return err
			}
			last = err.Error()
		case inst.State == srv.StateReady:
			return m.waitSSH(wctx, sb.id)
		case inst.State == srv.StateDeleting:
			return errGone
		case !started && (inst.State == srv.StateStopped || inst.State == srv.StateFailed || inst.State == srv.StateAwaitingTailnet):
			started, failures = true, 0
			if startErr = m.srv.Start(wctx, rec.target()); startErr == nil {
				continue
			}
			startErr = brief("srv start "+rec.target(), startErr)
			last = startErr.Error()
		case inst.State == srv.StateStopped || inst.State == srv.StateFailed:
			if startErr != nil {
				return startErr
			}
			return fmt.Errorf("VM %s is %s after a start: %s (see: ssh %s logs %s serial)", rec.target(), inst.State, inst.LastError, m.cfg.SrvHost, rec.target())
		default:
			failures = 0
			last = "state " + inst.State
		}
		if err := m.sleep(wctx); err != nil {
			return fmt.Errorf("timed out after %s waiting for %s to become ready (last: %s)", m.cfg.ReadyTimeout, rec.target(), last)
		}
	}
}

// recordHost stores the srv-front host of the VM once srv lists it. A failed
// lookup is left for the next attempt: bare names resolve while every host
// answers.
func (m *Manager) recordHost(ctx context.Context, sb *sandbox) error {
	if m.record(sb).Host != "" {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	host, err := m.srv.Locate(lctx, sb.id)
	if err != nil || host == "" {
		return nil
	}
	return m.update(sb, func(r *Record) error {
		r.Host = host
		return nil
	})
}

func (m *Manager) waitSSH(ctx context.Context, id string) error {
	for {
		_, err := m.guest(ctx, id, nil, "true")
		if err == nil {
			return nil
		}
		if serr := m.sleep(ctx); serr != nil {
			return fmt.Errorf("timed out waiting for Tailscale SSH: %w", err)
		}
	}
}

// stop shuts the VM down. edit may veto it (see transition).
func (m *Manager) stop(sb *sandbox, edit func(*Record) error) error {
	if err := m.transition(sb, Stopping, edit); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(m.ctx, opTimeout)
	defer cancel()
	rec := m.record(sb)
	err := m.srv.Stop(ctx, rec.target())
	if err == nil {
		return m.transition(sb, Stopped, nil)
	}
	err = brief("srv stop "+rec.target(), err)
	inst, ierr := m.inspect(m.ctx, sb)
	switch {
	case errors.Is(ierr, errGone):
		return m.fail(sb, Failed, errGone)
	case ierr != nil:
		return err // unknown: stays Stopping, and the loop tries again
	case inst.State == srv.StateStopped:
		return m.transition(sb, Stopped, nil)
	case inst.State == srv.StateReady:
		return errors.Join(err, m.transition(sb, Ready, nil))
	case inst.State == srv.StateFailed:
		return m.fail(sb, Failed, err)
	default:
		return err
	}
}

// destroy deletes the VM and, once srv confirms, its record. edit may veto it
// (see transition).
func (m *Manager) destroy(sb *sandbox, edit func(*Record) error) error {
	if err := m.transition(sb, Deleting, edit); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(m.ctx, opTimeout)
	defer cancel()
	rec := m.record(sb)
	if err := m.srv.Delete(ctx, rec.target()); err != nil && !errors.Is(err, srv.ErrNotFound) {
		// srv also refuses to delete a VM that is already deleted.
		if _, ierr := m.inspect(m.ctx, sb); !errors.Is(ierr, errGone) {
			return brief("srv delete "+rec.target(), err)
		}
	}
	return m.forget(sb)
}
