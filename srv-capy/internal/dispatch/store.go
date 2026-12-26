package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Record is what srv cannot hold for us about a sandbox.
type Record struct {
	Sandbox string `json:"sandbox"`
	Dock    string `json:"dock"`
	VM      string `json:"vm"`
	// Host is the srv-front host of the VM; empty until srv-front lists it.
	Host      string    `json:"host,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// store keeps one <vm>.json per sandbox. The connector runs operations as
// separate processes: a record changes only under its VM's flock (<vm>.lock)
// and is replaced by rename, so readers need no lock.
type store struct{ dir string }

// lock blocks until this process holds vm's lock or ctx is done. Lock files
// are never removed, so holding one always means holding the current one.
func (s store) lock(ctx context.Context, vm string) (unlock func(), err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating state dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(s.dir, vm+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening lock file: %w", err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("locking %s: %w", f.Name(), err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("another operation on %s is still running: %w", vm, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s store) path(vm string) string { return filepath.Join(s.dir, vm+".json") }

func (s store) get(vm string) (rec Record, ok bool, err error) {
	data, err := os.ReadFile(s.path(vm))
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("reading state record: %w", err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return Record{}, false, fmt.Errorf("decoding state record %s: %w", s.path(vm), err)
	}
	return rec, true, nil
}

func (s store) put(rec Record) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "."+rec.VM+".json.new")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("writing state record: %w", err)
	}
	if err := os.Rename(tmp, s.path(rec.VM)); err != nil {
		return fmt.Errorf("installing state record: %w", err)
	}
	return nil
}

func (s store) remove(vm string) error {
	if err := os.Remove(s.path(vm)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing state record: %w", err)
	}
	return nil
}

func (s store) list() ([]Record, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading state dir: %w", err)
	}
	var recs []Record
	for _, e := range entries {
		vm, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || strings.HasPrefix(vm, ".") {
			continue
		}
		rec, ok, err := s.get(vm)
		if err != nil {
			return nil, err
		}
		if ok {
			recs = append(recs, rec)
		}
	}
	return recs, nil
}
