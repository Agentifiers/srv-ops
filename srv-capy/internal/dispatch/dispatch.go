// Package dispatch implements Capy's dock script contract
// (https://docs.capy.ai/docks/custom) on srv microVMs.
//
// A sandbox is one VM, named after a hash of the sandbox ID, that runs Capy's
// sandbox image in one container. The VM's disk is the sandbox's disk: a pause
// stops the VM, a wake starts it on the same host.
package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
)

var (
	// ErrAbsent reports that srv confirmed the sandbox does not exist.
	ErrAbsent = errors.New("sandbox does not exist")
	// ErrUnsupported reports an optional operation this dock does not have.
	ErrUnsupported = errors.New("operation not supported")
)

const (
	guestCommand = "/usr/local/lib/srv-capy/sandbox start"
	// guestStopping is the exit status of guestCommand in a VM that is
	// already powering off.
	guestStopping = 75
	// sshFailed is ssh's own exit status when it cannot reach the guest.
	sshFailed = 255

	// vmOverheadMiB is what a VM gets on top of the sandbox's memory, for the
	// guest's own kernel, dockerd and tailscaled.
	vmOverheadMiB = 512

	defaultCPUs      = 4
	defaultMemoryMiB = 16384

	spawnTimeout = 5 * time.Minute
	pauseTimeout = 110 * time.Second // Capy allows 120 s
	otherTimeout = time.Minute
)

// Config is the dock's own configuration.
type Config struct {
	Host     string // ssh destination of srv-front
	Image    string // srv image of the sandbox VMs
	Disk     string // root disk of a new VM, e.g. 60G
	StateDir string
	// Poll is the wait between looks at a VM that is changing state.
	Poll time.Duration
}

// ConfigFromEnv reads the SRV_CAPY_* variables.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{Poll: time.Second}
	for _, v := range []struct {
		name string
		dst  *string
	}{
		{"SRV_CAPY_FRONT_HOST", &cfg.Host},
		{"SRV_CAPY_IMAGE", &cfg.Image},
		{"SRV_CAPY_DISK", &cfg.Disk},
		{"SRV_CAPY_STATE_DIR", &cfg.StateDir},
	} {
		if *v.dst = getenv(v.name); *v.dst == "" {
			return Config{}, fmt.Errorf("%s is not set", v.name)
		}
	}
	return cfg, nil
}

// Request is one operation of the connector.
type Request struct {
	Operation string
	Dock      string
	Sandbox   string
	CPUs      string
	MemoryMB  string
	Docker    string
	// Guest is what the VM needs to run the sandbox and its agent.
	Guest []Var
}

// Var is one environment variable passed into the VM.
type Var struct{ Name, Value string }

// guestVars are the spawn variables the guest needs. They hold credentials, so
// they travel on ssh's stdin and never on a command line.
var guestVars = []string{
	"CAPY_DOCK_IMAGE",
	"CAPY_DOCK_MEMORY_MB",
	"CAPY_DOCK_DESKTOP",
	"CAPY_GATEWAY",
	"CAPY_SANDBOX_TOKEN",
	"CAPY_DOCK_AUTHORITY_KEY",
	"CAPY_GIT_PROXY_HOST",
}

// RequestFromEnv reads the CAPY_* variables the connector sets.
func RequestFromEnv(getenv func(string) string) Request {
	req := Request{
		Operation: getenv("CAPY_DOCK_OPERATION"),
		Dock:      getenv("CAPY_DOCK_ID"),
		Sandbox:   getenv("CAPY_SANDBOX_ID"),
		CPUs:      getenv("CAPY_DOCK_CPUS"),
		MemoryMB:  getenv("CAPY_DOCK_MEMORY_MB"),
		Docker:    getenv("CAPY_DOCK_DOCKER"),
	}
	for _, name := range guestVars {
		if v := getenv(name); v != "" {
			req.Guest = append(req.Guest, Var{name, v})
		}
	}
	return req
}

// Status is the contract's description of one sandbox.
type Status struct {
	Sandbox    string     `json:"sandbox,omitempty"`
	Exists     bool       `json:"exists"`
	Running    bool       `json:"running"`
	Created    *bool      `json:"created,omitempty"`
	Isolated   bool       `json:"isolated,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// List is the output of the list operation.
type List struct {
	Sandboxes []Status `json:"sandboxes"`
}

// Dispatcher runs operations.
type Dispatcher struct {
	cfg   Config
	run   srv.Runner
	srv   *srv.Client
	store store
}

// New returns a dispatcher that runs its commands with run.
func New(cfg Config, run srv.Runner) *Dispatcher {
	return &Dispatcher{cfg: cfg, run: run, srv: srv.NewClient(cfg.Host, run, nil), store: store{cfg.StateDir}}
}

// Run performs req and returns the JSON value to print, if any.
func (d *Dispatcher) Run(ctx context.Context, req Request) (any, error) {
	timeout := otherTimeout
	switch req.Operation {
	case "spawn":
		timeout = spawnTimeout
	case "pause":
		timeout = pauseTimeout
	case "list":
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return d.list(ctx, req.Dock)
	case "renew":
		return nil, nil // srv has no time limit
	case "commit", "image_list", "image_delete":
		return nil, ErrUnsupported
	case "delete", "status":
	default:
		return nil, fmt.Errorf("unknown CAPY_DOCK_OPERATION %q", req.Operation)
	}
	if req.Sandbox == "" {
		return nil, errors.New("CAPY_SANDBOX_ID is not set")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if req.Operation == "status" {
		return d.status(ctx, req)
	}
	unlock, err := d.store.lock(ctx, vmName(req.Sandbox))
	if err != nil {
		return nil, err
	}
	defer unlock()
	switch req.Operation {
	case "spawn":
		return d.spawn(ctx, req)
	case "pause":
		return d.pause(ctx, req)
	default:
		return d.delete(ctx, req)
	}
}

// vmName derives a VM's name from its sandbox ID alone, so a sandbox whose
// record was lost is found again and never replaced by an empty one.
func vmName(sandbox string) string {
	return fmt.Sprintf("capy-%x", sha256.Sum256([]byte(sandbox)))[:len("capy-")+16]
}

// record returns the sandbox's record, or a new one that is not stored yet.
func (d *Dispatcher) record(req Request) (Record, error) {
	vm := vmName(req.Sandbox)
	rec, ok, err := d.store.get(vm)
	if err != nil || ok {
		return rec, err
	}
	return Record{Sandbox: req.Sandbox, Dock: req.Dock, VM: vm, CreatedAt: time.Now().UTC()}, nil
}

// find returns rec's VM and sets rec.Host. It returns ErrAbsent only when every
// host answered and none has the VM: an unreachable host is an error, because
// calling its sandboxes gone would make Capy replace them with empty ones.
func (d *Dispatcher) find(ctx context.Context, rec *Record) (srv.Instance, error) {
	if rec.Host != "" {
		inst, err := d.srv.Inspect(ctx, srv.Target(rec.VM, rec.Host))
		if err == nil && inst.State != srv.StateDeleted {
			return inst, nil
		}
		if err != nil && !errors.Is(err, srv.ErrNotFound) {
			return srv.Instance{}, err
		}
		// Not on that host anymore: `srv-front migrate` may have moved it.
	}
	host, err := d.srv.Locate(ctx, rec.VM)
	if err != nil {
		return srv.Instance{}, err
	}
	if host == "" {
		return srv.Instance{}, ErrAbsent
	}
	inst, err := d.srv.Inspect(ctx, srv.Target(rec.VM, host))
	if err != nil {
		return srv.Instance{}, err
	}
	rec.Host = host
	return inst, nil
}

func (d *Dispatcher) spawn(ctx context.Context, req Request) (any, error) {
	if req.Docker != "" && req.Docker != "off" {
		return nil, fmt.Errorf("this dock does not support Docker inside sandboxes (%s): set it to Off in the dock's policy", req.Docker)
	}
	size, err := vmSize(req)
	if err != nil {
		return nil, err
	}
	stdin, err := guestInput(req.Guest)
	if err != nil {
		return nil, err
	}
	rec, err := d.record(req)
	if err != nil {
		return nil, err
	}

	inst, err := d.find(ctx, &rec)
	switch {
	case errors.Is(err, ErrAbsent):
		rec.Host = ""
		// Stored first: if this process dies while srv creates the VM, list
		// still reports it and Capy can delete it.
		if err := d.store.put(rec); err != nil {
			return nil, err
		}
		inst, err = d.create(ctx, &rec, size)
		if err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	}
	if err := d.store.put(rec); err != nil {
		return nil, err
	}

	created, err := d.up(ctx, rec, inst, stdin)
	if err != nil {
		return nil, err
	}
	return Status{Exists: true, Running: true, Created: &created, Isolated: true}, nil
}

// create makes rec's VM. srv-front chooses the host.
func (d *Dispatcher) create(ctx context.Context, rec *Record, size []string) (srv.Instance, error) {
	newErr := d.srv.New(ctx, rec.VM, d.cfg.Image, append(size, "--rootfs-size", d.cfg.Disk)...)
	inst, err := d.find(ctx, rec)
	switch {
	case errors.Is(err, ErrAbsent) && newErr != nil:
		return srv.Instance{}, errors.Join(newErr, d.store.remove(rec.VM))
	case err != nil:
		return srv.Instance{}, errors.Join(newErr, err)
	case newErr != nil && inst.State == srv.StateFailed:
		// Nothing has run in it yet, so the next spawn may start over.
		if err := d.srv.Delete(ctx, srv.Target(rec.VM, rec.Host)); err != nil {
			return srv.Instance{}, errors.Join(newErr, err)
		}
		return srv.Instance{}, errors.Join(newErr, d.store.remove(rec.VM))
	}
	// Whatever made `new` fail, the VM is there; up decides if it works.
	return inst, nil
}

// up brings the VM from any state to one with a running agent. created reports
// whether the guest had to make the sandbox's container, i.e. it is empty.
//
// The VM powers itself off when its agent exits, so a wake can meet it on its
// way down; up then waits for the stop and starts it again.
func (d *Dispatcher) up(ctx context.Context, rec Record, inst srv.Instance, stdin []byte) (created bool, err error) {
	target := srv.Target(rec.VM, rec.Host)
	var last error
	for {
		switch inst.State {
		case srv.StateReady:
			created, err := d.startGuest(ctx, inst, stdin)
			if err == nil || !retryable(err) {
				return created, err
			}
			last = err
		case srv.StateStopped:
			if err := d.srv.Start(ctx, target); err != nil {
				last = err
				now, ierr := d.srv.Inspect(ctx, target)
				if ierr != nil {
					return false, errors.Join(err, ierr)
				}
				if now.State == srv.StateStopped {
					return false, err // refused, e.g. no memory left on its host
				}
			}
		case srv.StateFailed, srv.StateDeleting, srv.StateDeleted:
			return false, fmt.Errorf("VM %s is %s: %s", target, inst.State, inst.LastError)
		}
		if inst.State != srv.StateStopped {
			select {
			case <-ctx.Done():
				return false, errors.Join(fmt.Errorf("VM %s is still %s: %w", target, inst.State, ctx.Err()), last)
			case <-time.After(d.cfg.Poll):
			}
		}
		if inst, err = d.srv.Inspect(ctx, target); err != nil {
			return false, errors.Join(err, last)
		}
	}
}

func (d *Dispatcher) startGuest(ctx context.Context, inst srv.Instance, stdin []byte) (created bool, err error) {
	// By address: a tailnet name can still belong to an older node.
	out, err := d.run(ctx, stdin, "ssh", srv.GuestSSHArgs(inst.TailscaleIP, guestCommand)...)
	if err != nil {
		return false, err
	}
	switch s := string(bytes.TrimSpace(out)); s {
	case "created":
		return true, nil
	case "existing":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected answer from the guest: %q", s)
	}
}

func retryable(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && (exit.ExitCode() == guestStopping || exit.ExitCode() == sshFailed)
}

func (d *Dispatcher) pause(ctx context.Context, req Request) (any, error) {
	rec, err := d.record(req)
	if err != nil {
		return nil, err
	}
	inst, err := d.find(ctx, &rec)
	if errors.Is(err, ErrAbsent) {
		return Status{}, nil
	}
	if err != nil {
		return nil, err
	}
	target := srv.Target(rec.VM, rec.Host)
	if inst.State != srv.StateStopped {
		if err := d.srv.Stop(ctx, target); err != nil {
			// srv refuses to stop a VM that has just powered itself off.
			now, ierr := d.srv.Inspect(ctx, target)
			if ierr != nil || now.State != srv.StateStopped {
				return nil, errors.Join(err, ierr)
			}
		}
	}
	return Status{Exists: true, Isolated: true}, nil
}

func (d *Dispatcher) delete(ctx context.Context, req Request) (any, error) {
	rec, err := d.record(req)
	if err != nil {
		return nil, err
	}
	_, err = d.find(ctx, &rec)
	if err == nil {
		err = d.srv.Delete(ctx, srv.Target(rec.VM, rec.Host))
	}
	if err != nil && !errors.Is(err, ErrAbsent) && !errors.Is(err, srv.ErrNotFound) {
		return nil, err
	}
	return Status{}, d.store.remove(rec.VM)
}

func (d *Dispatcher) status(ctx context.Context, req Request) (any, error) {
	rec, err := d.record(req)
	if err != nil {
		return nil, err
	}
	inst, err := d.find(ctx, &rec)
	if errors.Is(err, ErrAbsent) {
		return Status{}, ErrAbsent
	}
	if err != nil {
		return nil, err
	}
	st := describe(inst)
	if !st.Running {
		at := inst.UpdatedAt
		if at.IsZero() {
			at = time.Now()
		}
		at = at.UTC()
		st.FinishedAt = &at
	}
	return st, nil
}

// describe calls everything running that may still hold memory: Capy pauses
// only what is reported as running.
func describe(inst srv.Instance) Status {
	return Status{Exists: true, Running: inst.State != srv.StateStopped && inst.State != srv.StateFailed, Isolated: true}
}

func (d *Dispatcher) list(ctx context.Context, dock string) (any, error) {
	recs, err := d.store.list()
	if err != nil {
		return nil, err
	}
	insts, err := d.srv.List(ctx)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]srv.Instance, len(insts))
	for _, inst := range insts {
		byName[inst.Name] = inst
	}
	out := List{Sandboxes: []Status{}}
	for _, rec := range recs {
		inst, ok := byName[rec.VM]
		if !ok || rec.Dock != dock {
			continue
		}
		st := describe(inst)
		st.Sandbox = rec.Sandbox
		out.Sandboxes = append(out.Sandboxes, st)
	}
	return out, nil
}

// vmSize returns the CPU and memory arguments of `srv new` for the thread's
// machine size.
func vmSize(req Request) ([]string, error) {
	cpus, memory := float64(defaultCPUs), float64(defaultMemoryMiB)
	for _, v := range []struct {
		name, value string
		dst         *float64
	}{{"CAPY_DOCK_CPUS", req.CPUs, &cpus}, {"CAPY_DOCK_MEMORY_MB", req.MemoryMB, &memory}} {
		if v.value == "" {
			continue
		}
		n, err := strconv.ParseFloat(v.value, 64)
		if err != nil || !(n > 0 && n < 1<<30) {
			return nil, fmt.Errorf("%s: bad value %q", v.name, v.value)
		}
		*v.dst = n
	}
	return []string{
		"--cpus", strconv.Itoa(int(math.Ceil(cpus))),
		"--ram", fmt.Sprintf("%dMiB", int(math.Ceil(memory))+vmOverheadMiB),
	}, nil
}

// guestInput encodes vars as NAME=value lines.
func guestInput(vars []Var) ([]byte, error) {
	var b bytes.Buffer
	for _, v := range vars {
		if strings.ContainsAny(v.Value, "\r\n\x00") {
			return nil, fmt.Errorf("%s contains a line break", v.Name)
		}
		fmt.Fprintf(&b, "%s=%s\n", v.Name, v.Value)
	}
	return b.Bytes(), nil
}
