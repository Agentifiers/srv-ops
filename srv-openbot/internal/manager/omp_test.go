package manager

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// release makes e's guests download content as every omp release, and returns
// its checksum.
func (e *env) release(content string) string {
	write(e.t, filepath.Join(e.root, "release"), content)
	curl := "#!/bin/sh\nfor url; do :; done\necho \"$url\" >>'" + e.root + "/downloads'\nwhile [ \"$1\" != -o ]; do shift; done\ncp '" + e.root + "/release' \"$2\"\n"
	if err := os.WriteFile(filepath.Join(e.root, "bin", "curl"), []byte(curl), 0o755); err != nil {
		e.t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func (e *env) downloads() []string { return strings.Fields(read(filepath.Join(e.root, "downloads"))) }

func TestOMPInstall(t *testing.T) {
	e := newEnv(t, nil)
	v := e.ensure("a", "t1") // a VM from before the daemon installed omp

	e.cfg.OMPVersion, e.cfg.OMPSHA256 = "1.2.3", e.release("omp 1.2.3")
	for range 2 {
		if got := e.ensure("a", "t1"); got.ID != v.ID {
			t.Fatalf("ensure moved the thread to %s", got.ID)
		}
	}
	omp := e.path(v.VM, "bin", "omp")
	if got := read(omp); got != "omp 1.2.3" {
		t.Fatalf("omp = %q", got)
	}
	if fi, err := os.Stat(omp); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("omp = %v, %v", fi, err)
	}
	if d := e.downloads(); len(d) != 1 || d[0] != "https://github.com/can1357/oh-my-pi/releases/download/v1.2.3/omp-linux-x64" {
		t.Fatalf("downloads = %q", d)
	}

	// A release that is not what the config pins never takes the old one's
	// place.
	good := e.release("omp 2.0.0")
	e.release("tampered")
	e.cfg.OMPVersion, e.cfg.OMPSHA256 = "2.0.0", good
	if _, status, msg := e.tryEnsure("a", "t1", false); status != 500 || !strings.Contains(msg, "checksum") {
		t.Fatalf("ensure with a tampered release = %d %s", status, msg)
	}
	files, _ := os.ReadDir(e.path(v.VM, "lib"))
	if got := read(omp); got != "omp 1.2.3" || len(files) != 1 {
		t.Fatalf("omp = %q beside %v", got, files)
	}
	e.release("omp 2.0.0")
	e.ensure("a", "t1")
	files, _ = os.ReadDir(e.path(v.VM, "lib"))
	if got := read(omp); got != "omp 2.0.0" || len(files) != 1 {
		t.Fatalf("after the upgrade: omp = %q beside %v", got, files)
	}
}

func TestSparesHaveOMP(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.WarmPool = 1 })
	e.cfg.OMPVersion, e.cfg.OMPSHA256 = "1.2.3", e.release("omp")
	e.m.refill()
	e.eventually("a spare is up", func() bool {
		l := e.list()
		return len(l) == 1 && e.m.record(e.m.all()[0]).State == Spare
	})
	if n := len(e.downloads()); n != 1 {
		t.Fatalf("%d downloads for a spare", n)
	}
	v := e.ensure("a", "t1")
	if n := len(e.downloads()); n != 1 || read(e.path(v.VM, "bin", "omp")) != "omp" {
		t.Fatalf("claiming a spare took %d downloads", n)
	}
}
