package manager

import (
	"fmt"
	"slices"
)

// State is where a sandbox is in its life. A record moves only along
// transitions, and only while its sandbox's lock is held.
type State string

const (
	// Creating: the record is written and `srv new` may have run.
	Creating State = "creating"
	// Spare: booted, reachable and owned by nobody.
	Spare State = "spare"
	// Setup: owned, and its workspace is being filled.
	Setup State = "setup"
	// SetupFailed: filling the workspace failed; the next ensure retries.
	SetupFailed State = "setup-failed"
	// Ready: running with a complete workspace.
	Ready State = "ready"
	// Stopping: `srv stop` may have run.
	Stopping State = "stopping"
	// Stopped: shut down with its disk kept.
	Stopped State = "stopped"
	// Starting: `srv start` may have run.
	Starting State = "starting"
	// Failed: the workspace is complete, but its VM did not start or is gone.
	Failed State = "failed"
	// Deleting: `srv delete` may have run; the record goes when srv confirms.
	Deleting State = "deleting"
)

var transitions = map[State][]State{
	Creating:    {Spare, Setup, Deleting},
	Spare:       {Setup, Deleting},
	Setup:       {Ready, SetupFailed, Deleting},
	SetupFailed: {Setup, Deleting},
	Ready:       {Stopping, Starting, Stopped, Failed, Deleting},
	Stopping:    {Stopped, Ready, Starting, Failed, Deleting},
	Stopped:     {Starting, Ready, Failed, Deleting},
	Starting:    {Ready, Stopping, Stopped, Failed, Deleting},
	Failed:      {Starting, Stopping, Stopped, Ready, Deleting},
	Deleting:    {},
}

// check allows a move along transitions, and staying put: work interrupted in
// a state resumes in it.
func (s State) check(to State) error {
	if s != to && !slices.Contains(transitions[s], to) {
		return fmt.Errorf("sandbox cannot go from %s to %s", s, to)
	}
	return nil
}

// running reports whether the VM counts toward max_running.
func (s State) running() bool {
	switch s {
	case Stopped, Failed, Deleting:
		return false
	}
	return true
}

// hasWorkspace reports whether the workspace was ever complete. Only a VM
// without one may be thrown away to recover from an error.
func (s State) hasWorkspace() bool {
	switch s {
	case Ready, Stopping, Stopped, Starting, Failed:
		return true
	}
	return false
}

// api is the state clients see.
func (s State) api() string {
	switch s {
	case Creating, Spare, Setup, Starting:
		return "provisioning"
	case Ready:
		return "ready"
	case Stopping, Stopped, Deleting:
		return "stopped"
	default:
		return "failed"
	}
}
