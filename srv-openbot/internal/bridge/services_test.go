package bridge

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
)

const connectToken = "connect-token-of-the-mac"

// fakeConnect is a 1Password Connect server with one vault.
type fakeConnect struct {
	value atomic.Value
	reads atomic.Int32
	down  atomic.Bool
}

func (c *fakeConnect) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Header.Get("Authorization") != "Bearer "+connectToken:
		w.WriteHeader(401)
	case c.down.Load():
		w.WriteHeader(503)
	case r.URL.Path == "/v1/vaults":
		io.WriteString(w, `[{"id":"v0","name":"Other"},{"id":"v1","name":"Lex"}]`)
	case r.URL.Path == "/v1/vaults/v1/items":
		io.WriteString(w, `[{"id":"i1","title":"API token"},{"id":"i2","title":"Twin"},{"id":"i3","title":"Twin"}]`)
	case r.URL.Path == "/v1/vaults/v1/items/i1":
		c.reads.Add(1)
		fmt.Fprintf(w, `{"sections":[{"id":"s1","label":"Old"},{"id":"s2","label":"New"}],"fields":[
			{"id":"credential","label":"credential","value":%q},{"id":"notes","label":"notes"},
			{"id":"f1","label":"key","value":"old-key","section":{"id":"s1"}},{"id":"f2","label":"key","value":"new-key","section":{"id":"s2"}}]}`, c.value.Load())
	default:
		w.WriteHeader(404)
	}
}

type serviceEnv struct {
	*env
	connect *fakeConnect
	base    string
}

// withService starts a bridge whose agent has the service "api" at
// api.URL+path.
func withService(t *testing.T, api http.Handler, path, extra string) *serviceEnv {
	t.Helper()
	e := &serviceEnv{env: newEnv(t, nil), connect: &fakeConnect{}}
	e.connect.value.Store("real-key-1")
	connect, server := httptest.NewServer(e.connect), httptest.NewServer(api)
	t.Cleanup(connect.Close)
	t.Cleanup(server.Close)
	if !strings.Contains(extra, "secret") {
		extra += "\nsecret = \"op://Lex/API token/credential\""
	}
	e.write("connect-token", connectToken+"\n")
	config, _ := os.ReadFile(e.opts.Config)
	e.write("config.toml", string(config)+fmt.Sprintf(`
default_mode = "hybrid"
connect_url = %q
connect_token_file = %q
[services.api]
url = %q
%s
[services.other]
url = "https://other.example"
secret = "op://Lex/Twin/credential"
[agents.a]
services = ["api"]
[agents.b]
services = ["other"]
`, connect.URL, filepath.Join(e.home, "connect-token"), server.URL+path, extra))
	command := e.start()
	m := regexp.MustCompile(`'SERVICE_API_URL=(http://127\.0\.0\.1:\d+)'`).FindStringSubmatch(command)
	if m == nil {
		t.Fatalf("no address in %s", command)
	}
	if strings.Contains(command, "SERVICE_OTHER") {
		t.Errorf("the agent got another agent's service: %s", command)
	}
	e.base = m[1]
	return e
}

func (e *serviceEnv) call(method, path string, header ...string) (int, string, http.Header) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.base, strings.NewReader("body"))
	if err != nil {
		e.t.Fatal(err)
	}
	req.URL.Opaque = path // sent as it is
	for i := 0; i < len(header); i += 2 {
		req.Header.Add(header[i], header[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req) // follows no redirect
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header
}

func TestServiceAddsTheKey(t *testing.T) {
	var got atomic.Value
	e := withService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.Store(fmt.Sprintf("%s %s host=%t auth=%q key=%q cookie=%q x=%q %s", r.Method, r.RequestURI, strings.HasPrefix(r.Host, "127."),
			r.Header.Values("Authorization"), r.Header.Get("X-Api-Key"), r.Header.Get("Cookie"), r.Header.Get("X-Other"), body))
		w.WriteHeader(201)
	}), "/v2", "")
	status, _, _ := e.call("POST", "/projects/a%2Fb?q=1&q=%20", "Authorization", "Bearer mine", "X-Api-Key", "mine", "Cookie", "mine", "X-Other", "kept", "Connection", "Authorization")
	want := `POST /v2/projects/a%2Fb?q=1&q=%20 host=true auth=["Bearer real-key-1"] key="" cookie="" x="kept" body`
	if status != 201 || got.Load() != want {
		t.Errorf("%d\ngot  %s\nwant %s", status, got.Load(), want)
	}
	about, err := os.ReadFile(filepath.Join(e.guest.root, "run/srv-openbot", regexp.MustCompile(`/run/srv-openbot/([0-9a-f]+)`).FindStringSubmatch(e.guest.got.String())[1], "services.md"))
	if err != nil || !strings.Contains(string(about), "SERVICE_API_URL") || strings.Contains(string(about), "OTHER") {
		t.Errorf("services.md = %s, %v", about, err)
	}
	for _, s := range []string{"real-key-1", connectToken} {
		if strings.Contains(e.guest.got.String(), s) || strings.Contains(e.stderr.String(), s) {
			t.Errorf("%s left the bridge", s)
		}
	}
}

func TestServiceHeaderAndSection(t *testing.T) {
	e := withService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%q %q", r.Header.Get("X-Token"), r.Header.Get("Authorization"))
	}), "", "header = \"X-Token\"\nsecret = \"op://v1/i1/New/key\"")
	if _, body, _ := e.call("GET", "/", "X-Token", "mine"); body != `"new-key" ""` {
		t.Errorf("got %s", body)
	}
}

// Nothing that could show the key to the VM or leave the service's path goes
// through.
func TestServiceRefuses(t *testing.T) {
	var reached atomic.Int32
	e := withService(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }), "/repos/acme", "")
	for _, path := range []string{"/../x", "/a/../../x", "/%2e%2e/x", "/%2E./x", "/..%2fx", "/%252e%252e/x", "/..%5cx", "/..;a/x", "/./x"} {
		if status, _, _ := e.call("GET", path); status != 403 {
			t.Errorf("%s = %d", path, status)
		}
	}
	if status, _, _ := e.call("TRACE", "/"); status != 403 {
		t.Errorf("TRACE = %d", status)
	}
	if status, _, _ := e.call("GET", "/", "Connection", "Upgrade", "Upgrade", "websocket"); status != 403 {
		t.Errorf("an upgrade = %d", status)
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d requests reached the service", n)
	}
	if status, _, _ := e.call("GET", "/v1..v2/.github/a...b"); status != 200 {
		t.Errorf("a path with dots = %d", status)
	}
}

// The bridge follows no redirect, so the key stays with the service.
func TestServiceRedirects(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	e := withService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/away":
			w.Header().Set("Location", other.URL+"/x")
		case "/v2/moved":
			w.Header().Set("Location", "http://"+r.Host+"/v2/new?a=1")
		case "/v2/out":
			w.Header().Set("Location", "/v3/new")
		}
		w.WriteHeader(302)
	}), "/v2", "")
	for path, want := range map[string]string{"/away": other.URL + "/x", "/moved": "/new?a=1", "/out": "/v3/new"} {
		if status, _, header := e.call("GET", path); status != 302 || header.Get("Location") != want {
			t.Errorf("%s = %d %q, want %q", path, status, header.Get("Location"), want)
		}
	}
	if elsewhere.Load() != 0 {
		t.Error("the bridge followed a redirect")
	}
}

func TestServiceKeepsTheKeyForAWhile(t *testing.T) {
	e := withService(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), "", "")
	for range 3 {
		if status, _, _ := e.call("GET", "/"); status != 200 {
			t.Fatalf("status = %d", status)
		}
	}
	if n := e.connect.reads.Load(); n != 1 {
		t.Errorf("the key was read %d times", n)
	}
}

func TestServiceForgetsARefusedKey(t *testing.T) {
	e := withService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer real-key-2" {
			w.WriteHeader(401)
		}
	}), "", "")
	if status, _, _ := e.call("GET", "/"); status != 401 {
		t.Fatalf("status = %d with the old key", status)
	}
	e.connect.value.Store("real-key-2")
	if status, _, _ := e.call("GET", "/"); status != 200 {
		t.Errorf("status = %d after the key was replaced", status)
	}
}

// A service without its key fails with the reason; the session goes on.
func TestServiceWithoutKey(t *testing.T) {
	for name, tt := range map[string]struct {
		extra string
		edit  func(*serviceEnv)
		want  string
	}{
		"no token":     {"", func(e *serviceEnv) { os.Remove(filepath.Join(e.home, "connect-token")) }, "connect_token_file"},
		"bad token":    {"", func(e *serviceEnv) { e.write("connect-token", "wrong") }, "answered 401"},
		"connect down": {"", func(e *serviceEnv) { e.connect.down.Store(true) }, "answered 503"},
		"no vault":     {`secret = "op://Nope/API token/credential"`, nil, `no vault "Nope"`},
		"no item":      {`secret = "op://Lex/Nope/credential"`, nil, `no item "Nope"`},
		"two items":    {`secret = "op://Lex/Twin/credential"`, nil, `2 items "Twin"`},
		"no field":     {`secret = "op://Lex/API token/nope"`, nil, `no field "nope"`},
		"two fields":   {`secret = "op://Lex/API token/key"`, nil, `2 fields "key"`},
		"empty field":  {`secret = "op://Lex/API token/notes"`, nil, "is empty"},
		"two lines":    {"", func(e *serviceEnv) { e.connect.value.Store("a\nsecret-b") }, "more than one line"},
	} {
		t.Run(name, func(t *testing.T) {
			var reached atomic.Int32
			e := withService(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }), "", tt.extra)
			if tt.edit != nil {
				tt.edit(e)
			}
			status, body, _ := e.call("GET", "/")
			if status != 502 || !strings.HasPrefix(body, "srv-openbot: no key for the service api") || !strings.Contains(body, tt.want) {
				t.Errorf("%d %s, want %q", status, body, tt.want)
			}
			if reached.Load() != 0 {
				t.Error("the request reached the service without a key")
			}
			if strings.Contains(body, "secret-b") || strings.Contains(body, connectToken) {
				t.Errorf("a secret is in %s", body)
			}
			line := `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{}}`
			if got := e.ask(line); got != line {
				t.Errorf("the session stopped: %s", got)
			}
		})
	}
}

func TestAgentWithoutServices(t *testing.T) {
	e := newEnv(t, nil)
	if command := e.start(); strings.Contains(command, "SERVICE_") {
		t.Errorf("command = %s", command)
	}
	if strings.Contains(e.guest.got.String(), "APIs you can use") {
		t.Error("omp was told about services")
	}
}
