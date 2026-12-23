package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
)

// Workspace is the directory in a VM that agents work in.
const Workspace = "/workspace"

// The guest scripts keep their progress in /var/lib/srv-openbot, so a setup
// that was cut short resumes where it stopped: `filled` exists once the
// workspace is, `setup` once the setup script succeeded. The lock
// makes a retry wait for a script that outlived its ssh session.
const guestPreamble = `set -eu
state=/var/lib/srv-openbot
mkdir -p "$state" ` + Workspace + `
exec 9>"$state/lock"
flock 9
export HOME=/root GIT_TERMINAL_PROMPT=0
export GIT_SSH_COMMAND="ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new"
use_branch() {
	if git show-ref --verify --quiet "refs/heads/$1"; then git checkout -q "$1"; else git checkout -q -b "$1"; fi
}
`

const (
	// prepareScript prints "filled" if the workspace is complete, else
	// empties it.
	prepareScript = guestPreamble + `if [ -e "$state/filled" ]; then echo filled; exit 0; fi
find ` + Workspace + ` -mindepth 1 -delete
`
	// cloneScript REPO BASE_REF BRANCH
	cloneScript = guestPreamble + `git clone -q -- "$1" ` + Workspace + ` 9>&-
cd ` + Workspace + `
[ -z "$2" ] || git checkout -q "$2"
use_branch "$3"
`
	filledScript = guestPreamble + `touch "$state/filled"
`
	// setupScript runs the host's setup script, given on stdin.
	setupScript = guestPreamble + `[ ! -e "$state/setup" ] || exit 0
cat >"$state/setup.sh"
cd ` + Workspace + `
bash "$state/setup.sh" </dev/null >&2 9>&-
touch "$state/setup"
`
	// branchScript BRANCH
	branchScript = guestPreamble + `cd ` + Workspace + `
[ -e .git ] || exit 0
use_branch "$1"
`
	packCommand   = `tar -C ` + Workspace + ` -cpf - .`
	unpackCommand = `flock /var/lib/srv-openbot/lock tar -C ` + Workspace + ` -xpf -`
)

// GuestArgs returns the ssh arguments that run command as root in VM id.
func GuestArgs(id, command string) []string {
	return append([]string{"-o", "LogLevel=ERROR", "-o", "ServerAliveInterval=15"}, srv.GuestSSHArgs(id, command)...)
}

func (m *Manager) guest(ctx context.Context, id string, stdin []byte, command string) ([]byte, error) {
	return m.run(ctx, stdin, "ssh", GuestArgs(id, command)...)
}

func (m *Manager) guestScript(ctx context.Context, id, script string, stdin []byte, args ...string) (string, error) {
	command := "bash -c " + srv.ShellQuote(script) + " srv-openbot"
	for _, a := range args {
		command += " " + srv.ShellQuote(a)
	}
	out, err := m.guest(ctx, id, stdin, command)
	return strings.TrimSpace(string(out)), err
}

// fillWorkspace runs every setup step the guest has not finished yet.
func (m *Manager) fillWorkspace(ctx context.Context, sb *sandbox, agent Agent) error {
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	rec := m.record(sb)
	branch := rec.gitBranch()
	have, err := m.guestScript(ctx, sb.id, prepareScript, nil)
	if err != nil {
		return brief("preparing "+Workspace, err)
	}
	if have != "filled" {
		switch {
		case rec.BranchFrom != "":
			if err := m.copyWorkspace(ctx, sb, rec.BranchFrom); err != nil {
				return fmt.Errorf("copying the workspace of %s: %w", rec.BranchFrom, err)
			}
		case agent.Repo != "":
			if _, err := m.guestScript(ctx, sb.id, cloneScript, nil, agent.Repo, agent.BaseRef, branch); err != nil {
				return brief("cloning "+agent.Repo, err)
			}
		}
		if _, err := m.guestScript(ctx, sb.id, filledScript, nil); err != nil {
			return brief("preparing "+Workspace, err)
		}
	}
	if agent.SetupScript != "" {
		script, err := os.ReadFile(agent.SetupScript)
		if err != nil {
			return fmt.Errorf("setup_script: %w", err)
		}
		if _, err := m.guestScript(ctx, sb.id, setupScript, script); err != nil {
			return brief("setup_script "+agent.SetupScript, err)
		}
	}
	if rec.BranchFrom != "" {
		if _, err := m.guestScript(ctx, sb.id, branchScript, nil, branch); err != nil {
			return brief("creating git branch "+branch, err)
		}
	}
	return nil
}

var (
	uuidRE    = regexp.MustCompile(`([0-9a-f]{8})-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	unsafeRef = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

// gitBranch names the sandbox's git branch after its thread, or after its
// agent if threads share the VM: the start of the id's UUID, else the id.
func (r *Record) gitBranch() string {
	id := r.ThreadID
	if id == "" {
		id = r.AgentID
	}
	if u := uuidRE.FindStringSubmatch(id); u != nil {
		id = u[1]
	}
	id = strings.Trim(unsafeRef.ReplaceAllString(id, "-"), "-")
	return "openbot/" + id[:min(len(id), 40)]
}

// branchSourceLocked returns the sandbox whose workspace a new sandbox of o
// must start from, or "" if o's thread is no branch or no thread it descends
// from has a workspace in a VM. known is false if the snapshot does not list
// the thread, so nobody can tell.
func (m *Manager) branchSourceLocked(o Owner) (id string, known bool) {
	byID := make(map[string]Thread, len(m.threads[o.ServerID]))
	for _, t := range m.threads[o.ServerID] {
		byID[t.ThreadID] = t
	}
	t, known := byID[o.ThreadID]
	// A thread that never had a workspace of its own passes on its parent's.
	for range len(byID) {
		if t.BranchOf == "" {
			break
		}
		parent, listed := byID[t.BranchOf]
		if !listed {
			parent = Thread{AgentID: o.AgentID, ThreadID: t.BranchOf}
		}
		owners := []Owner{{ServerID: o.ServerID, AgentID: parent.AgentID, ThreadID: parent.ThreadID}}
		if po, ok := m.cfg.agent(parent.AgentID).owner(o.ServerID, parent.AgentID, parent.ThreadID, parent.Main); ok {
			owners = append(owners, po)
		}
		for _, po := range owners {
			if sb := m.findLocked(po); sb != nil && sb.rec.State.hasWorkspace() {
				return sb.id, true
			}
		}
		t = parent
	}
	return "", known
}

// awaitBranchSource is branchSourceLocked for a thread that may be so new
// that the snapshot listing it is still on the way. Without that snapshot it
// fails: the thread could be a branch, and an empty workspace would hide it.
func (m *Manager) awaitBranchSource(ctx context.Context, o Owner) (string, error) {
	timeout := time.NewTimer(m.snapshotWait)
	defer timeout.Stop()
	for {
		m.mu.Lock()
		id, known := m.branchSourceLocked(o)
		published := m.published
		m.mu.Unlock()
		if known {
			return id, nil
		}
		select {
		case <-published:
		case <-timeout.C:
			return "", apiErrorf(http.StatusServiceUnavailable, "no thread snapshot from server %s lists thread %s after %s, so it may be a branch of another thread; no VM was created", o.ServerID, o.ThreadID, m.snapshotWait)
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// copyLease starts the ids of the leases that keep a source up during a copy.
// Clients cannot use it: ":" is not allowed in their lease ids.
const copyLease = "copy:"

// copyWorkspace streams the workspace of sandbox from into sb's empty one.
func (m *Manager) copyWorkspace(ctx context.Context, sb *sandbox, from string) error {
	giveBack, err := m.borrow(ctx, from, copyLease+sb.id)
	if err != nil {
		return err
	}
	defer giveBack()
	return m.pipe(ctx, GuestArgs(from, packCommand), GuestArgs(sb.id, unpackCommand))
}

// borrow waits until no client works in sandbox id, makes sure it runs and
// keeps it running under leaseID. The returned function ends that and stops
// the sandbox again if borrow had to start it.
func (m *Manager) borrow(ctx context.Context, id, leaseID string) (giveBack func(), err error) {
	wctx, cancel := context.WithTimeout(ctx, m.branchWait)
	defer cancel()
	var sb *sandbox
	for {
		sb, err = m.lockID(wctx, id)
		var ae *apiError
		switch {
		case errors.As(err, &ae) && ae.status == http.StatusNotFound:
			return nil, fmt.Errorf("the source sandbox no longer exists; delete this sandbox to start with an empty workspace")
		case err == nil && !m.busy(sb):
		case err == nil:
			sb.release()
			err = m.sleep(wctx)
			if err == nil {
				continue
			}
			fallthrough
		default:
			if ctx.Err() == nil {
				err = apiErrorf(http.StatusServiceUnavailable, "the source thread is still working after %s; try again when it is done", m.branchWait)
			}
			return nil, err
		}
		break
	}
	defer sb.release()
	rec := m.record(sb)
	if !rec.State.hasWorkspace() {
		return nil, fmt.Errorf("the source sandbox is %s", rec.State)
	}
	if err := m.resume(ctx, sb); err != nil {
		return nil, fmt.Errorf("starting the source: %w", err)
	}
	err = m.update(sb, func(r *Record) error {
		r.Leases = maps.Clone(r.Leases)
		if r.Leases == nil {
			r.Leases = map[string]time.Time{}
		}
		r.Leases[leaseID] = m.now().UTC().Add(setupTimeout)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return func() {
		m.background(func() {
			err := m.update(sb, func(r *Record) error {
				r.Leases = maps.Clone(r.Leases)
				delete(r.Leases, leaseID)
				return nil
			})
			if err == nil && rec.State != Ready {
				err = m.stopAgain(sb, rec.LastActiveAt)
			}
			if err != nil && !errors.Is(err, errNotDue) {
				m.log.Error("returning a branch source", "id", id, "error", err)
			}
		})
	}, nil
}

// busy reports whether a client holds a lease. Copies only read, so they do
// not exclude each other.
func (m *Manager) busy(sb *sandbox) bool {
	rec := m.record(sb)
	now := m.now()
	for id, expiry := range rec.Leases {
		if now.Before(expiry) && !strings.HasPrefix(id, copyLease) {
			return true
		}
	}
	return false
}

// stopAgain stops sb unless someone used it since lastActive.
func (m *Manager) stopAgain(sb *sandbox, lastActive time.Time) error {
	if err := sb.acquire(m.ctx); err != nil {
		return err
	}
	defer sb.release()
	return m.stop(sb, func(r *Record) error {
		if r.State != Ready || r.leased(m.now()) || !r.LastActiveAt.Equal(lastActive) {
			return errNotDue
		}
		return nil
	})
}

// Pipe runs `ssh from... | ssh to...` and fails unless both succeed.
type Pipe func(ctx context.Context, from, to []string) error

// ExecPipe is a Pipe over os/exec. The data never passes through this
// process.
func ExecPipe(ctx context.Context, from, to []string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	var srcErr, dstErr bytes.Buffer
	src, dst := exec.CommandContext(ctx, "ssh", from...), exec.CommandContext(ctx, "ssh", to...)
	src.Stdout, src.Stderr = w, &srcErr
	dst.Stdin, dst.Stderr = r, &dstErr
	err = src.Start()
	if err == nil {
		if err = dst.Start(); err != nil {
			cancel()
			src.Wait()
		}
	}
	// Only the children may hold the pipe, or neither sees the other exit.
	r.Close()
	w.Close()
	if err != nil {
		return err
	}
	result := func(what string, stderr *bytes.Buffer, err error) error {
		if err == nil {
			return nil
		}
		return brief(what, &srv.CommandError{Stderr: stderr.String(), Err: err})
	}
	srcResult, dstResult := src.Wait(), dst.Wait()
	return errors.Join(result("reading the source", &srcErr, srcResult), result("writing the copy", &dstErr, dstResult))
}
