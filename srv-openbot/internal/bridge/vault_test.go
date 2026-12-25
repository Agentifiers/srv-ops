package bridge

import (
	"bytes"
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

	"github.com/Agentifiers/srv-ops/srv-openbot/internal/manager"
)

const connectToken = "connect-token-of-the-mac"

// fakeConnect is a 1Password Connect server whose token sees four vaults.
type fakeConnect struct {
	requests atomic.Int32
	down     atomic.Bool
}

func (c *fakeConnect) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.requests.Add(1)
	answers := map[string]string{
		"/v1/vaults":                              `[{"id":"v0","name":"Other"},{"id":"v1","name":"Lex"},{"id":"v2","name":"Twin"},{"id":"v3","name":"Twin"}]`,
		"/v1/vaults/v0/items":                     `[{"id":"o1","title":"Other key"}]`,
		"/v1/vaults/v0/items/o1":                  `{"value":"other-secret"}`,
		"/v1/vaults/v1/items":                     `[{"id":"i1","title":"API token"},{"id":"i2","title":"Card"}]`,
		"/v1/vaults/v1/items/i1":                  `{"fields":[{"label":"credential","value":"line 1\nline 2"}]}`,
		"/v1/vaults/v1/items/i1/files":            `[{"id":"f1"}]`,
		"/v1/vaults/v1/items/i1/files/f1/content": "\x00raw",
	}
	answer, ok := answers[r.RequestURI]
	switch {
	case r.Header.Get("Authorization") != "Bearer "+connectToken:
		w.WriteHeader(401)
	case c.down.Load():
		w.WriteHeader(503)
	case !ok:
		w.WriteHeader(404)
	default:
		io.WriteString(w, answer)
	}
}

type vaultEnv struct {
	*env
	connect *fakeConnect
	base    string
}

// withVault starts a bridge whose agent has the vault name.
func withVault(t *testing.T, name string) *vaultEnv {
	t.Helper()
	e := &vaultEnv{env: newEnv(t, nil), connect: &fakeConnect{}}
	server := httptest.NewServer(e.connect)
	t.Cleanup(server.Close)
	e.write("connect-token", connectToken+"\n")
	config, _ := os.ReadFile(e.opts.Config)
	e.write("config.toml", string(config)+fmt.Sprintf(`
default_mode = "hybrid"
connect_url = %q
connect_token_file = %q
[agents.a]
vault = %q
[agents.b]
vault = "Other"
[agents.c]
cpus = 2
`, server.URL, filepath.Join(e.home, "connect-token"), name))
	command := e.start()
	m := regexp.MustCompile(`'VAULT_URL=(http://127\.0\.0\.1:\d+)'`).FindStringSubmatch(command)
	if m == nil {
		t.Fatalf("no address in %s", command)
	}
	e.base = m[1]
	return e
}

func (e *vaultEnv) call(method, path string) (int, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.base, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.URL.Opaque = path // sent as it is
	req.Header.Set("Authorization", "Bearer mine")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestVaultGivesEverythingInIt(t *testing.T) {
	for _, name := range []string{"Lex", "v1"} {
		e := withVault(t, name)
		for path, want := range map[string]string{
			"/items":                     `"title":"Card"`,
			"/items?filter=x":            `"title":"Card"`,
			"/items/i1":                  `line 1\nline 2`,
			"/items/i1/files":            `"f1"`,
			"/items/i1/files/f1/content": "\x00raw",
		} {
			if status, body := e.call("GET", path); status != 200 || !strings.Contains(body, want) {
				t.Errorf("%s: %s = %d %q", name, path, status, body)
			}
		}
		run := regexp.MustCompile(`/run/srv-openbot/([0-9a-f]+)`).FindStringSubmatch(e.guest.got.String())[1]
		about, err := os.ReadFile(filepath.Join(e.guest.root, "run/srv-openbot", run, "vault.md"))
		if err != nil || !strings.Contains(string(about), "$VAULT_URL/items") {
			t.Errorf("vault.md = %s, %v", about, err)
		}
		if strings.Contains(e.guest.got.String(), connectToken) || strings.Contains(e.stderr.String(), connectToken) {
			t.Error("the Connect token left the bridge")
		}
	}
}

// The token sees other vaults; the agent must not, and cannot change its own.
func TestVaultIsTheOnlyOne(t *testing.T) {
	e := withVault(t, "Lex")
	if status, body := e.call("GET", "/items/o1"); status != 404 || strings.Contains(body, "other-secret") {
		t.Errorf("an item of another vault = %d %s", status, body)
	}
	before := e.connect.requests.Load()
	for _, path := range []string{
		"/", "/v1/vaults", "/vaults", "/v1/vaults/v0/items", "/v1/vaults/v0/items/o1", "//items", "/items/", "/items//o1",
		"/../v0/items", "/items/../../v0/items/o1", "/items/..", "/items/%2e%2e/%2e%2e/v0/items/o1", "/items/..%2f..%2fv0%2fitems%2fo1",
		"/items/i1%3fx", "/items/i1/../../../v0/items", "/items/i1/files/../../../../v0/items", "/items/i1/files/f1", "/items;/i1", "/activity",
	} {
		if status, body := e.call("GET", path); status != 403 {
			t.Errorf("GET %s = %d %s", path, status, body)
		}
	}
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "HEAD", "TRACE", "OPTIONS"} {
		if status, _ := e.call(method, "/items/i1"); status != 403 {
			t.Errorf("%s = %d", method, status)
		}
	}
	if n := e.connect.requests.Load() - before; n != 0 {
		t.Errorf("%d refused requests reached Connect", n)
	}
}

// A vault that cannot be read says why; the session goes on, and so does the
// vault once the cause is gone.
func TestVaultFails(t *testing.T) {
	for name, tt := range map[string]struct {
		vault string
		edit  func(*vaultEnv)
		want  string
	}{
		"no token":     {"Lex", func(e *vaultEnv) { os.Remove(filepath.Join(e.home, "connect-token")) }, "connect_token_file"},
		"bad token":    {"Lex", func(e *vaultEnv) { e.write("connect-token", "wrong") }, "answered 401"},
		"connect down": {"Lex", func(e *vaultEnv) { e.connect.down.Store(true) }, "answered 503"},
		"no vault":     {"Nope", nil, `no vault "Nope"`},
		"two vaults":   {"Twin", nil, `2 vaults "Twin"`},
	} {
		t.Run(name, func(t *testing.T) {
			e := withVault(t, tt.vault)
			if tt.edit != nil {
				tt.edit(e)
			}
			status, body := e.call("GET", "/items")
			if status != 502 || !strings.HasPrefix(body, "srv-openbot: ") || !strings.Contains(body, tt.want) || strings.Contains(body, connectToken) {
				t.Errorf("%d %s, want %q", status, body, tt.want)
			}
			line := `{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{}}`
			if got := e.ask(line); got != line {
				t.Errorf("the session stopped: %s", got)
			}
			if tt.edit != nil {
				e.connect.down.Store(false)
				e.write("connect-token", connectToken)
				if status, body := e.call("GET", "/items"); status != 200 {
					t.Errorf("afterwards: %d %s", status, body)
				}
			}
		})
	}
}

func TestAgentWithoutVault(t *testing.T) {
	e := newEnv(t, nil)
	if command := e.start(); strings.Contains(command, "VAULT_URL") || strings.Contains(e.guest.got.String(), "1Password") {
		t.Errorf("the agent was told of a vault: %s", command)
	}
}

func TestCheckVaults(t *testing.T) {
	e := withVault(t, "Nope")
	cfg, err := manager.LoadConfig(e.opts.Config)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = CheckVaults(t.Context(), cfg, &out)
	got := regexp.MustCompile(` {2,}`).ReplaceAllString(out.String(), "|")
	want := "AGENT|VAULT|STATE\na|Nope|the Connect token sees no vault \"Nope\"\nb|Other|ok, 1 items\n"
	if err == nil || got != want {
		t.Errorf("%v\ngot  %s\nwant %s", err, got, want)
	}
}
