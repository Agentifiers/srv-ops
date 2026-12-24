package bridge

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// placeholderKey is what the VM has for an API key.
const placeholderKey = "added-on-the-mac"

// readKey returns the key in the file at path, which setting names.
func readKey(setting, path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", setting, err)
	}
	key := strings.TrimSpace(string(data))
	if key == "" || strings.ContainsAny(key, " \t\r\n") {
		return "", fmt.Errorf("%s: want one key on one line", setting)
	}
	return key, nil
}

// providerKeys are the settings of a provider that describe its models. The
// rest, such as headers, can hold secrets or lead omp elsewhere.
var providerKeys = []string{"type", "api", "auth", "authHeader", "compat", "disableStrictTools", "discovery", "models", "modelOverrides", "remoteCompaction"}

// renderModels returns an omp models.yml with provider only, reached at
// baseURL.
func renderModels(source []byte, provider, baseURL string) ([]byte, error) {
	var file struct {
		Providers map[string]map[string]any `yaml:"providers"`
	}
	if err := yaml.Unmarshal(source, &file); err != nil {
		// yaml's own message can quote the file, keys included.
		return nil, errors.New("not a valid models.yml")
	}
	from, ok := file.Providers[provider]
	if !ok {
		return nil, fmt.Errorf("no provider %q", provider)
	}
	to := map[string]any{"baseUrl": baseURL, "apiKey": placeholderKey}
	for _, k := range providerKeys {
		if v, ok := from[k]; ok {
			to[k] = withoutEndpoints(v)
		}
	}
	return yaml.Marshal(map[string]any{"providers": map[string]any{provider: to}})
}

// withoutEndpoints drops what a model may set to leave its provider: another
// address, or credentials for one.
func withoutEndpoints(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			switch strings.ToLower(k) {
			case "baseurl", "apikey", "headers", "endpoint", "v2endpoint", "streamingendpoint":
			default:
				out[k] = withoutEndpoints(e)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = withoutEndpoints(e)
		}
		return out
	}
	return v
}
