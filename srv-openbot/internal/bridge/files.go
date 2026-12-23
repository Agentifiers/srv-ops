package bridge

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

var errChanged = errors.New("a file changed while it was copied")

// resultWait is how long a tool result may wait for the files it names.
const resultWait = time.Minute

// syncer copies this host's files to the same paths in the VM. What it has to
// send follows from what the VM has, so bridges to one VM can share the
// copies. It never deletes a file only because the host has it no more.
type syncer struct {
	// roots are copied whole. shared hold files of all agents: an entry of
	// theirs is copied when a message names it, and nothing else in them
	// reaches the VM, not even by name.
	roots, shared []string
	guest         guest
	log           io.Writer
	// lock is held while files are copied, and guards sent.
	lock chan struct{}
	// sent is the fingerprint of each root and entry as the VM last had it.
	sent map[string]string
}

// checkRoots makes sure that copying a root whole cannot copy a shared one.
func (s *syncer) checkRoots() error {
	real := func(path string) string {
		if r, err := filepath.EvalSymlinks(path); err == nil {
			return r
		}
		return path
	}
	for _, root := range s.roots {
		for _, shared := range s.shared {
			if within(root, shared) || within(real(root), real(shared)) {
				return fmt.Errorf("read root %s holds the shared root %s", root, shared)
			}
		}
	}
	return nil
}

// entry describes a file ('f'), a directory ('d') or a symlink ('l').
type entry struct {
	kind  byte
	mode  fs.FileMode
	size  int64
	mtime int64 // nanoseconds; not compared for a symlink
	link  string
}

func (e entry) same(o entry) bool {
	if e.kind != o.kind {
		return false
	}
	if e.kind == 'l' {
		return e.link == o.link
	}
	return e.mode == o.mode && e.size == o.size && e.mtime == o.mtime
}

const (
	// listScript ROOT prints kind, mode, size, mtime, link and path of
	// everything below ROOT, each ended by a NUL.
	listScript = `cd -- "$1" 2>/dev/null || exit 0
exec find . -ignore_readdir_race -mindepth 1 \( -type f -o -type d -o -type l \) -printf '%y\0%m\0%s\0%T@\0%l\0%P\0'
`
	// unpackScript ROOT OBSTACLE... unpacks the archive on stdin below ROOT,
	// one bridge at a time.
	unpackScript = `set -eu
exec 9>/run/srv-openbot/files.lock
flock 9
mkdir -p -- "$1"
cd -- "$1"
shift
[ $# = 0 ] || rm -rf -- "$@"
exec tar --no-same-owner -xpf -
`
)

// sync copies every root, and the shared entries that message names.
func (s *syncer) sync(ctx context.Context, message []byte) error {
	var refs []reference
	for _, root := range s.roots {
		refs = append(refs, reference{root: root})
	}
	for _, r := range s.named(message) {
		if r.entry != "" {
			refs = append(refs, r)
		}
	}
	return s.copy(ctx, refs)
}

// syncResult copies what a line of a tool result names. The result matters
// more than its files, so a failure is only logged.
func (s *syncer) syncResult(ctx context.Context, line []byte) {
	refs := s.named(line)
	if len(refs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, resultWait)
	defer cancel()
	if err := s.copy(ctx, refs); err != nil {
		fmt.Fprintf(s.log, "srv-openbot: a tool result names files the VM does not have: %v\n", err)
	}
}

func (s *syncer) copy(ctx context.Context, refs []reference) error {
	select {
	case s.lock <- struct{}{}:
		defer func() { <-s.lock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	var failed error
	for _, r := range refs {
		var err error
		for range 3 {
			if err = s.copyOne(ctx, r); !errors.Is(err, errChanged) {
				break
			}
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("copying %s: %w", filepath.Join(r.root, r.entry), err))
		}
	}
	return failed
}

// copyOne copies a root, or an entry of a shared one. A missing one is
// skipped, and so is an entry that is a symlink: it leads to another entry or
// out of the root.
func (s *syncer) copyOne(ctx context.Context, r reference) error {
	root, err := os.OpenRoot(r.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	dir := r.root
	if r.entry != "" {
		info, err := root.Lstat(r.entry)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case info.Mode().IsRegular():
			return s.push(ctx, root, dir, filepath.Join(dir, r.entry), map[string]entry{r.entry: fileEntry(info)})
		case !info.IsDir():
			fmt.Fprintf(s.log, "srv-openbot: not copied: %s is no file or directory\n", filepath.Join(dir, r.entry))
			return nil
		}
		if root, err = root.OpenRoot(r.entry); err != nil {
			return err
		}
		defer root.Close()
		dir = filepath.Join(dir, r.entry)
	}
	local, err := s.scan(root, dir)
	if err != nil {
		return err
	}
	return s.push(ctx, root, dir, dir, local)
}

// push sends what the VM lacks of local, which lists files of root, the
// directory dir. key names the set in sent.
func (s *syncer) push(ctx context.Context, root *os.Root, dir, key string, local map[string]entry) error {
	names := make([]string, 0, len(local))
	for name := range local {
		names = append(names, name)
	}
	slices.Sort(names)
	sum := sha256.New()
	for _, name := range names {
		fmt.Fprintf(sum, "%q %+v\n", name, local[name])
	}
	print := string(sum.Sum(nil))
	if len(local) == 0 || s.sent[key] == print {
		return nil
	}
	out, err := s.guest.run(ctx, script(listScript, dir), nil)
	if err != nil {
		return err
	}
	remote, err := parseList(out)
	if err != nil {
		return err
	}
	var send, obstacles []string
	for _, name := range names {
		have, ok := remote[name]
		if ok && local[name].same(have) {
			continue
		}
		send = append(send, name)
		if ok && have.kind == 'd' {
			obstacles = append(obstacles, name)
		}
		for up := path.Dir(name); up != "."; up = path.Dir(up) {
			if have, ok := remote[up]; ok && have.kind != 'd' && !slices.Contains(obstacles, up) {
				obstacles = append(obstacles, up)
			}
		}
	}
	if len(send) > 0 {
		if err := s.send(ctx, root, dir, local, send, obstacles); err != nil {
			return err
		}
	}
	s.sent[key] = print
	return nil
}

func (s *syncer) send(ctx context.Context, root *os.Root, dir string, local map[string]entry, names, obstacles []string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r, w := io.Pipe()
	packed := make(chan error, 1)
	go func() {
		err := pack(w, root, local, names)
		if err != nil {
			cancel() // the VM must not take a cut archive for a whole one
		}
		w.CloseWithError(err)
		packed <- err
	}()
	_, err := s.guest.run(ctx, script(unpackScript, append([]string{dir}, obstacles...)...), r)
	r.CloseWithError(io.ErrClosedPipe)
	if perr := <-packed; perr != nil && !errors.Is(perr, io.ErrClosedPipe) {
		return perr
	}
	return err
}

// scan lists the files of root, the directory dir, and its symlinks to places
// inside it.
func (s *syncer) scan(root *os.Root, dir string) (map[string]entry, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	found := map[string]entry{}
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			if name == "." {
				return err
			}
			if !errors.Is(err, fs.ErrNotExist) {
				fmt.Fprintf(s.log, "srv-openbot: not copied: %v\n", err)
			}
			return nil
		}
		switch {
		case d.Type().IsRegular():
			info, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			found[name] = fileEntry(info)
		case d.Type() == fs.ModeSymlink:
			if link, ok := innerLink(root, real, name); ok {
				found[name] = entry{kind: 'l', link: link}
			}
		}
		return nil
	})
	return found, err
}

func fileEntry(info fs.FileInfo) entry {
	return entry{kind: 'f', mode: info.Mode().Perm(), size: info.Size(), mtime: info.ModTime().UnixNano()}
}

// innerLink returns the target of a symlink relative to it, or false if it
// leads out of root or nowhere. real is root without symlinks.
func innerLink(root *os.Root, real, name string) (string, bool) {
	link, err := root.Readlink(name)
	if err != nil {
		return "", false
	}
	target, err := filepath.EvalSymlinks(filepath.Join(real, name))
	if err != nil {
		return "", false
	}
	inner, err := filepath.Rel(real, target)
	if err != nil || !filepath.IsLocal(inner) {
		return "", false
	}
	if filepath.IsAbs(link) {
		if link, err = filepath.Rel(filepath.Dir(name), inner); err != nil {
			return "", false
		}
	}
	return link, true
}

// pack writes the named entries as a tar archive. It opens files through
// root, which refuses to follow a symlink out of it.
func pack(w io.Writer, root *os.Root, local map[string]entry, names []string) error {
	tw := tar.NewWriter(w)
	for _, name := range names {
		e := local[name]
		if e.kind == 'l' {
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: e.link, Mode: 0o777, Format: tar.FormatPAX}); err != nil {
				return err
			}
			continue
		}
		if err := packFile(tw, root, name, e); err != nil {
			return err
		}
	}
	return tw.Close()
}

func packFile(tw *tar.Writer, root *os.Root, name string, e entry) error {
	f, err := root.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return errChanged
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !fileEntry(info).same(e) {
		return errChanged
	}
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg, Name: name, Mode: int64(e.mode), Size: e.size, ModTime: time.Unix(0, e.mtime), Format: tar.FormatPAX,
	}); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, f, e.size); err == io.EOF {
		return errChanged
	} else if err != nil {
		return err
	}
	return nil
}

func parseList(out []byte) (map[string]entry, error) {
	fields := bytes.Split(out, []byte{0})
	found := make(map[string]entry, len(fields)/6)
	for ; len(fields) > 6; fields = fields[6:] {
		mode, err1 := strconv.ParseUint(string(fields[1]), 8, 32)
		size, err2 := strconv.ParseInt(string(fields[2]), 10, 64)
		seconds, fraction, _ := strings.Cut(string(fields[3]), ".")
		mtime, err3 := strconv.ParseInt(seconds+(fraction + "000000000")[:9], 10, 64)
		if err := errors.Join(err1, err2, err3); err != nil || len(fields[0]) != 1 {
			return nil, errors.New("the VM's file list is malformed")
		}
		found[string(fields[5])] = entry{kind: fields[0][0], mode: fs.FileMode(mode), size: size, mtime: mtime, link: string(fields[4])}
	}
	if len(fields) != 1 || len(fields[0]) != 0 {
		return nil, errors.New("the VM's file list is malformed")
	}
	return found, nil
}
