package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Agentifiers/srv-ops/srv-openbot/internal/manager"
)

const (
	// secretTTL is how long a key is used before it is read again.
	secretTTL      = 5 * time.Minute
	connectTimeout = 15 * time.Second
)

// connectClient follows no redirect: the token is for one server.
var connectClient = &http.Client{
	Transport:     upstreamTransport,
	Timeout:       connectTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// secret is a field in 1Password, read through Connect when it is needed.
type secret struct {
	cfg *manager.Config
	ref manager.SecretRef

	mu    sync.Mutex
	value string
	until time.Time
}

func (s *secret) get(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.value != "" && time.Now().Before(s.until) {
		return s.value, nil
	}
	value, err := readSecret(ctx, s.cfg, s.ref)
	if err != nil {
		return "", err
	}
	s.value, s.until = value, time.Now().Add(secretTTL)
	return value, nil
}

// forget makes the next get read the field again, unless it already did.
func (s *secret) forget(value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.value == value {
		s.value = ""
	}
}

// readSecret finds the vault, the item and the field by id or name. Its errors
// name them and never hold a value.
func readSecret(ctx context.Context, cfg *manager.Config, ref manager.SecretRef) (string, error) {
	token, err := readKey("connect_token_file", cfg.ConnectTokenFile)
	if err != nil {
		return "", err
	}
	get := func(path string, result any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.ConnectURL+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := connectClient.Do(req)
		if err != nil {
			return fmt.Errorf("1Password Connect did not answer: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("1Password Connect answered %s", resp.Status)
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(result); err != nil {
			return errors.New("1Password Connect sent a malformed answer")
		}
		return nil
	}

	var vaults []struct{ ID, Name string }
	if err := get("/v1/vaults", &vaults); err != nil {
		return "", err
	}
	var ids []string
	for _, v := range vaults {
		if v.ID == ref.Vault || v.Name == ref.Vault {
			ids = append(ids, v.ID)
		}
	}
	vault, err := only(ids, "vault", ref.Vault)
	if err != nil {
		return "", err
	}

	items := "/v1/vaults/" + url.PathEscape(vault) + "/items"
	var list []struct{ ID, Title string }
	if err := get(items, &list); err != nil {
		return "", err
	}
	ids = nil
	for _, i := range list {
		if i.ID == ref.Item || i.Title == ref.Item {
			ids = append(ids, i.ID)
		}
	}
	id, err := only(ids, "item", ref.Item)
	if err != nil {
		return "", err
	}

	var item struct {
		Sections []struct{ ID, Label string }
		Fields   []struct {
			ID, Label, Value string
			Section          struct{ ID string }
		}
	}
	if err := get(items+"/"+url.PathEscape(id), &item); err != nil {
		return "", err
	}
	sections := map[string]bool{}
	for _, s := range item.Sections {
		sections[s.ID] = s.ID == ref.Section || s.Label == ref.Section
	}
	var values []string
	for _, f := range item.Fields {
		if (f.ID == ref.Field || f.Label == ref.Field) && (ref.Section == "" || sections[f.Section.ID]) {
			values = append(values, f.Value)
		}
	}
	value, err := only(values, "field", ref.Field)
	if err != nil {
		return "", err
	}
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", fmt.Errorf("the field %q in 1Password is empty or has more than one line", ref.Field)
	}
	return value, nil
}

func only(found []string, kind, name string) (string, error) {
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("the Connect token sees no %s %q in 1Password", kind, name)
	}
	return "", fmt.Errorf("1Password has %d %ss %q; use its id, or name the section of a field", len(found), kind, name)
}
