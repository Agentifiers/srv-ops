package manager

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// socketPath returns a path short enough for a Unix socket.
func socketPath(t *testing.T) string {
	dir, err := os.MkdirTemp("/tmp", "ob")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "sub", "api.sock")
}

func TestListen(t *testing.T) {
	path := socketPath(t)
	first, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 || fi.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket = %v, %v", fi.Mode(), err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("left beside the socket: %v", entries)
	}
	if _, err := Listen(path); err == nil {
		t.Fatal("replaced a socket that answers")
	}
	first.Close() // leaves the file, like a crash
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	second, err := Listen(path)
	if err != nil {
		t.Fatalf("stale socket was not replaced: %v", err)
	}
	defer second.Close()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	file := filepath.Join(t.TempDir(), "f")
	write(t, file, "data")
	if _, err := Listen(file); err == nil || read(file) != "data" {
		t.Fatalf("Listen over a regular file = %v, file %q", err, read(file))
	}
}

func TestServeStopsWithItsContext(t *testing.T) {
	e := newEnv(t, nil)
	path := socketPath(t)
	l, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- e.m.Serve(ctx, l) }()
	client := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return net.Dial("unix", path)
	}}}
	resp, err := client.Get("http://x/healthz")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthz = %v, %v", resp, err)
	}
	resp.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}

func TestExecPipe(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexec sh -c \"$1\"\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	out := filepath.Join(t.TempDir(), "out")
	for _, tt := range []struct{ from, to, want string }{
		{"echo data", "cat >" + out, ""},
		{"echo data; echo lost >&2; exit 255", "cat >" + out, "lost"},
		{"echo data", "cat >/dev/null; echo full >&2; exit 2", "full"},
		// The reader dies first; the writer must not hang.
		{"yes", "echo full >&2; exit 2", "full"},
	} {
		err := ExecPipe(t.Context(), []string{tt.from}, []string{tt.to})
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s | %s = %v, want %q", tt.from, tt.to, err, tt.want)
		}
	}
	if got := read(out); got != "data\n" {
		t.Errorf("copied %q", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := ExecPipe(ctx, []string{"exec sleep 60"}, []string{"exec cat"}); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("cancelled pipe = %v", err)
	}
}

func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	write(t, path, `
srv_host = "front"
[agents."agent-1"]
mode = "hybrid"
repo = "https://example.invalid/r.git"
ram = "16G"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultMode != ModeLocal || cfg.CPUs != 4 || cfg.RAM.String() != "8G" || cfg.Disk.String() != "40G" ||
		cfg.IdleTimeout.Duration != 2*time.Hour || cfg.Retention.Duration != 168*time.Hour || cfg.MaxRunning != 60 || cfg.WarmPool != 0 ||
		cfg.OMPVersion != "19.8.9" || cfg.ModelUpstream != "http://127.0.0.1:8318" || cfg.ModelProvider != "tokens" || !filepath.IsAbs(cfg.ModelKeyFile) {
		t.Fatalf("defaults = %+v", cfg)
	}
	if a := cfg.agent("agent-1"); a.Mode != ModeHybrid || a.RAM.String() != "16G" || a.CPUs != 4 {
		t.Fatalf("agent = %+v", a)
	}
	for _, bad := range []string{
		"idle = \"2h\"", "[agents.x]\nmod = \"agent\"", "[agents.x]\nmode = \"vm\"", "ram = 8", "ram = \"8\"", "idle_timeout = \"0s\"",
		"state_dir = \"state\"", "image = \"Bad_Image\"", "[agents.x]\nsetup_script = \"setup.sh\"", "[agents.x]\nrepo = \"--upload-pack=x\"",
		"warm_pool = 60", "omp_version = \"latest\"", "omp_sha256 = \"abc\"", "model_key_file = \"key\"", "model_provider = \"\"",
		"model_upstream = \"127.0.0.1:8318\"", "model_upstream = \"http://127.0.0.1:8318/v0\"", "model_upstream = \"http://u:p@127.0.0.1:8318\"",
	} {
		write(t, path, bad)
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestLoadServices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const good = `
default_mode = "hybrid"
connect_url = "https://connect.example"
[services.git_hub]
url = "https://api.example/v3"
secret = "op://My vault/i/f"
[services.other]
url = "https://other.example"
secret = "op://v/i/s/f"
header = "X-Key"
[agents.x]
services = ["git_hub"]
`
	write(t, path, good)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if s := cfg.Service("git_hub"); s.Header != "Authorization" || s.Format != "Bearer {value}" || s.Ref != (SecretRef{Vault: "My vault", Item: "i", Field: "f"}) {
		t.Errorf("service = %+v", s)
	}
	if s := cfg.Service("other"); s.Header != "X-Key" || s.Format != "{value}" || s.Ref != (SecretRef{"v", "i", "s", "f"}) {
		t.Errorf("service = %+v", s)
	}
	for _, change := range [][2]string{
		{`connect_url = "https://connect.example"`, ``},
		{`https://connect.example`, `http://connect.example`},
		{`https://connect.example`, `https://connect.example/v1`},
		{`https://api.example/v3`, `http://api.example`},
		{`https://api.example/v3`, `https://u:p@api.example`},
		{`https://api.example/v3`, `https://api.example?key=x`},
		{`git_hub`, `Git-Hub`},
		{`op://My vault/i/f`, `op://My vault/i`},
		{`op://My vault/i/f`, `op://My vault//f`},
		{`op://My vault/i/f`, `plain-key`},
		{`header = "X-Key"`, `header = "X Key"`},
		{`header = "X-Key"`, `format = "Bearer"`},
		{`services = ["git_hub"]`, `services = ["github"]`},
		{`services = ["git_hub"]`, `services = ["other", "other"]`},
		{`services = ["git_hub"]`, "services = [\"other\"]\nmode = \"local\""},
	} {
		write(t, path, strings.ReplaceAll(good, change[0], change[1]))
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("accepted %q", change[1])
		}
	}
}
