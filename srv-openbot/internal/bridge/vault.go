package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Agentifiers/srv-ops/srv-openbot/internal/manager"
)

const connectTimeout = 30 * time.Second

// connectClient follows no redirect: the token is for one server.
var connectClient = &http.Client{
	Transport:     upstreamTransport,
	Timeout:       connectTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var errNotInVault = errors.New("the vault has no such item or file")

// connectGet asks 1Password Connect for path. Its errors never hold the token
// or a value.
func connectGet(ctx context.Context, cfg *manager.Config, path string) (*http.Response, error) {
	token, err := readKey("connect_token_file", cfg.ConnectTokenFile)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.ConnectURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := connectClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("1Password Connect did not answer: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotInVault
	}
	return nil, fmt.Errorf("1Password Connect answered %s", resp.Status)
}

func connectList(ctx context.Context, cfg *manager.Config, path string, result any) error {
	resp, err := connectGet(ctx, cfg, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(result); err != nil {
		return errors.New("1Password Connect sent a malformed answer")
	}
	return nil
}

// vault is the one 1Password vault an agent reads. Requests name items in it
// and cannot name a vault, so no request reaches another one.
type vault struct {
	cfg  *manager.Config
	name string // or its id
	log  io.Writer

	mu sync.Mutex
	id string
}

// path returns the vault's path at Connect.
func (v *vault) path(ctx context.Context) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.id == "" {
		var vaults []struct{ ID, Name string }
		if err := connectList(ctx, v.cfg, "/v1/vaults", &vaults); err != nil {
			return "", err
		}
		var ids []string
		for _, found := range vaults {
			if found.ID != "" && (found.ID == v.name || found.Name == v.name) {
				ids = append(ids, found.ID)
			}
		}
		switch len(ids) {
		case 0:
			return "", fmt.Errorf("the Connect token sees no vault %q", v.name)
		case 1:
			v.id = ids[0]
		default:
			return "", fmt.Errorf("the Connect token sees %d vaults %q; use the id", len(ids), v.name)
		}
	}
	return "/v1/vaults/" + url.PathEscape(v.id), nil
}

// vaultPath is every path a VM may read, below the vault.
var vaultPath = regexp.MustCompile(`^/items(/[A-Za-z0-9]+(/files(/[A-Za-z0-9]+/content)?)?)?$`)

func (v *vault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The request line as sent, before any decoding or cleaning.
	path, _, _ := strings.Cut(r.RequestURI, "?")
	if r.Method != http.MethodGet || !vaultPath.MatchString(path) {
		http.Error(w, "srv-openbot: the vault answers only GET /items, /items/ID, /items/ID/files and /items/ID/files/FILE_ID/content", http.StatusForbidden)
		return
	}
	resp, err := v.get(r.Context(), path)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errNotInVault) {
			status = http.StatusNotFound
		} else {
			fmt.Fprintf(v.log, "srv-openbot: vault %q: %v\n", v.name, err)
		}
		http.Error(w, "srv-openbot: "+err.Error(), status)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Cache-Control", "no-store")
	if _, err := io.Copy(w, resp.Body); err != nil {
		panic(http.ErrAbortHandler) // or the VM takes half an answer for all of it
	}
}

func (v *vault) get(ctx context.Context, path string) (*http.Response, error) {
	base, err := v.path(ctx)
	if err != nil {
		return nil, err
	}
	return connectGet(ctx, v.cfg, base+path)
}

// publishVault makes the agent's vault readable from the VM and tells omp
// about it. It returns the variable that holds its address.
func (b *bridge) publishVault(ctx context.Context, agentID string) (env []string, err error) {
	name := b.cfg.Agents[agentID].Vault
	if name == "" {
		return nil, nil
	}
	port, err := b.publish(ctx, "vault", &vault{cfg: b.cfg, name: name, log: b.Stderr})
	if err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}
	if _, err := b.guest.run(ctx, script(`cat >"$1"`, runDir(b.id)+"/vault.md"), strings.NewReader(vaultIntro)); err != nil {
		return nil, fmt.Errorf("writing vault.md: %w", err)
	}
	return []string{fmt.Sprintf("VAULT_URL=http://127.0.0.1:%d", port)}, nil
}

const vaultIntro = `# Your 1Password vault

The user gave you a 1Password vault of your own. You may read and use everything
in it: passwords, API keys, notes and files. Look there before you ask the user
for a credential. $VAULT_URL needs no token:

- ` + "`curl -s \"$VAULT_URL/items\"`" + ` lists the items: id, title and category, no values.
- ` + "`curl -s \"$VAULT_URL/items/ID\"`" + ` is one item with its fields and their values. A
  one-time password field has the current code in ` + "`totp`" + `.
- ` + "`curl -s \"$VAULT_URL/items/ID/files/FILE_ID/content\"`" + ` is a file of an item.

Rules:

- Pass a value straight to the command that needs it, for example
  ` + "`KEY=$(curl -s \"$VAULT_URL/items/ID\" | jq -r '.fields[] | select(.label == \"credential\").value')`" + `.
  Do not print values, and keep them out of replies, commits and logs.
- Read the variable each time. Its port changes between sessions, and a server
  that outlives the session loses it.
- The vault is read-only. Ask the user to add or change an item.
- An error that starts with "srv-openbot:" comes from this setup. Tell the user
  what it says.

`

// CheckVaults writes which vault each agent has and whether it can be read,
// never what is in it.
func CheckVaults(ctx context.Context, cfg *manager.Config, out io.Writer) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "AGENT\tVAULT\tSTATE")
	failed := 0
	for _, id := range slices.Sorted(maps.Keys(cfg.Agents)) {
		name := cfg.Agents[id].Vault
		if name == "" {
			continue
		}
		var items []struct{}
		v := &vault{cfg: cfg, name: name}
		path, err := v.path(ctx)
		if err == nil {
			err = connectList(ctx, cfg, path+"/items", &items)
		}
		state := fmt.Sprintf("ok, %d items", len(items))
		if err != nil {
			state = err.Error()
			failed++
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", id, name, state)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d vaults could not be read", failed)
	}
	return nil
}
