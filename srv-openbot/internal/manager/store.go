package manager

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Owner is who a sandbox belongs to. ThreadID is empty for a VM shared by an
// agent's threads; a spare VM has no owner at all.
type Owner struct {
	ServerID string `json:"server_id,omitempty"`
	AgentID  string `json:"agent_id,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
}

// Record is what the registry keeps about one sandbox.
type Record struct {
	// ID is also the VM's srv and tailnet name.
	ID string `json:"id"`
	// Host is the srv-front host the VM was placed on; empty with a single
	// backend, or until srv-front lists the new VM.
	Host  string `json:"host,omitempty"`
	State State  `json:"state"`
	// Error says why the state is failed or setup-failed.
	Error string `json:"error,omitempty"`
	Owner
	Shape
	// OMP is the checksum of the omp binary installed in the VM.
	OMP string `json:"omp,omitempty"`
	// BranchFrom is the sandbox whose workspace this one starts from.
	BranchFrom   string     `json:"branch_from,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	LastActiveAt time.Time  `json:"last_active_at"`
	DeleteAfter  *time.Time `json:"delete_after,omitempty"`
	// Leases maps lease ids to their expiry. The map is replaced, never
	// changed in place.
	Leases map[string]time.Time `json:"leases,omitempty"`
}

func (r *Record) leased(now time.Time) bool {
	for _, expiry := range r.Leases {
		if now.Before(expiry) {
			return true
		}
	}
	return false
}

var sandboxIDRE = regexp.MustCompile(`^ob-[0-9a-f]{16}$`)

// store keeps one <id>.json per sandbox in a directory. Files are replaced
// atomically by rename. The daemon is the only writer: it holds the
// directory's flock while it lives.
type store struct {
	dir  string
	lock *os.File
}

// openStore creates dir (0700) if needed and locks it. It fails if another
// daemon holds the lock.
func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating state dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another srv-openbot is using %s", dir)
		}
		return nil, fmt.Errorf("locking %s: %w", dir, err)
	}
	return &store{dir: dir, lock: f}, nil
}

func (s *store) close() { s.lock.Close() }

func (s *store) put(r *Record) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, "."+r.ID+".json.tmp-*")
	if err != nil {
		return fmt.Errorf("writing state record: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(data, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.path(r.ID))
	}
	if err != nil {
		return fmt.Errorf("writing state record: %w", err)
	}
	return nil
}

func (s *store) path(id string) string { return filepath.Join(s.dir, id+".json") }

func (s *store) delete(id string) error {
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing state record: %w", err)
	}
	return nil
}

// list reads every record. One that cannot be read is an error: ignoring it
// would orphan its VM.
func (s *store) list() ([]Record, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("reading state dir: %w", err)
	}
	var recs []Record
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !sandboxIDRE.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(s.path(id))
		if err != nil {
			return nil, fmt.Errorf("reading state record: %w", err)
		}
		var r Record
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, fmt.Errorf("decoding state record %s: %w", id, err)
		}
		if _, known := transitions[r.State]; r.ID != id || !known {
			return nil, fmt.Errorf("%s is not a valid state record", s.path(id))
		}
		recs = append(recs, r)
	}
	return recs, nil
}
