package bridge

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// reference is a path below a root that a message names. entry is empty for a
// local root, which is copied whole.
type reference struct{ root, entry string }

// text is a string in which paths are looked for. escaped marks the bytes that
// a URI wrote as %XX; nil means none.
type text struct {
	s       string
	escaped []bool
}

// texts returns every string in line: the strings of a JSON message, or for
// other lines, such as one of an indented JSON document, the line itself too.
// A file URI in a string is a further text, decoded.
func texts(line []byte) []text {
	line = bytes.TrimSpace(line)
	line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))) // server-sent event
	var out []text
	add := func(s string) {
		out = append(out, text{s: s})
		for rest := s; ; {
			_, uri, ok := strings.Cut(rest, "file://")
			if !ok {
				return
			}
			out = append(out, decodeURI(uri))
			rest = uri
		}
	}
	if !json.Valid(line) {
		add(string(line))
	}
	for i := 0; i < len(line); i++ {
		if line[i] != '"' {
			continue
		}
		start, plain := i, true
		for i++; i < len(line) && line[i] != '"'; i++ {
			if line[i] == '\\' {
				plain = false
				i++
			}
		}
		if i >= len(line) {
			break
		}
		if s := ""; plain {
			add(string(line[start+1 : i]))
		} else if json.Unmarshal(line[start:i+1], &s) == nil {
			add(s)
		}
	}
	return out
}

// decodeURI returns the path of the file URI that s, what follows "file://",
// begins with.
func decodeURI(s string) text {
	if end := strings.IndexFunc(s, func(r rune) bool {
		return r <= ' ' || strings.ContainsRune("\"<>\\`?#", r)
	}); end >= 0 {
		s = s[:end]
	}
	s = s[max(0, strings.IndexByte(s, '/')):] // the host, if any
	var b strings.Builder
	escaped := make([]bool, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				escaped = append(escaped, true)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
		escaped = append(escaped, false)
	}
	return text{b.String(), escaped}
}

// ends reports whether a name that reaches up to i ends there, rather than
// being the beginning of a longer one.
func (t text) ends(i int) bool {
	if i == len(t.s) {
		return true
	}
	if t.escaped != nil && t.escaped[i] {
		return false
	}
	r, size := utf8.DecodeRuneInString(t.s[i:])
	if r == '.' {
		return t.ends(i + size) // the end of a sentence, or of "name.txt"
	}
	return r != utf8.RuneError && !unicode.In(r, unicode.L, unicode.N, unicode.M) && !strings.ContainsRune("_-~%@+=$", r)
}

// after returns the places in t that follow dir.
func (t text) after(dir string) []int {
	var at []int
	for i := 0; ; {
		n := strings.Index(t.s[i:], dir)
		if n < 0 {
			return at
		}
		i += n + len(dir)
		at = append(at, i)
	}
}

// named returns what line names below the roots, each once. An entry of a
// shared root counts only if it exists; the longest name that fits wins.
func (s *syncer) named(line []byte) []reference {
	var found []reference
	seen := map[reference]bool{}
	add := func(r reference) {
		if !seen[r] {
			seen[r] = true
			found = append(found, r)
		}
	}
	entries := map[string][]os.DirEntry{}
	for _, t := range texts(line) {
		for _, root := range s.roots {
			for _, i := range t.after(root) {
				if t.ends(i) {
					add(reference{root: root})
				}
			}
		}
		for _, root := range s.shared {
			for _, i := range t.after(root + "/") {
				list, read := entries[root]
				if !read {
					list, _ = os.ReadDir(root) // a missing root has no entries
					entries[root] = list
				}
				best := ""
				for _, e := range list {
					if n := e.Name(); len(n) > len(best) && strings.HasPrefix(t.s[i:], n) && t.ends(i+len(n)) {
						best = n
					}
				}
				if best != "" && !s.holdsRoot(filepath.Join(root, best)) {
					add(reference{root, best})
				}
			}
		}
	}
	return found
}

// holdsRoot reports whether path is a root or contains one. Such an entry of a
// shared root, like "generated", holds more than one agent's files.
func (s *syncer) holdsRoot(path string) bool {
	for _, roots := range [][]string{s.roots, s.shared} {
		for _, root := range roots {
			if within(path, root) {
				return true
			}
		}
	}
	return false
}

// within reports whether path is dir or below it.
func within(dir, path string) bool {
	return path == dir || strings.HasPrefix(path, dir+"/")
}

// lineReader passes body on, calling before with each line, or what is left at
// the end, before anyone can read it. The data does not change.
type lineReader struct {
	body    io.ReadCloser
	before  func(line []byte)
	buf     []byte // read from body
	checked int    // buf up to here may be passed on
	scanned int    // buf up to here holds no further line end
	err     error
}

func (r *lineReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.checked == 0 {
		// A lone CR ends a line of an event stream, too.
		if n := bytes.IndexAny(r.buf[r.scanned:], "\r\n"); n >= 0 {
			r.checked = r.scanned + n + 1
			r.before(r.buf[:r.checked])
			break
		}
		r.scanned = len(r.buf)
		if r.err != nil {
			if len(r.buf) == 0 {
				return 0, r.err
			}
			r.checked = len(r.buf)
			r.before(r.buf)
			break
		}
		chunk := make([]byte, 32<<10)
		var n int
		n, r.err = r.body.Read(chunk)
		r.buf = append(r.buf, chunk[:n]...)
	}
	n := copy(p, r.buf[:r.checked])
	r.buf = r.buf[n:]
	r.checked -= n
	r.scanned = 0
	return n, nil
}

func (r *lineReader) Close() error { return r.body.Close() }
