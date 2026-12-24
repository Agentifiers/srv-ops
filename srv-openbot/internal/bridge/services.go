package bridge

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/Agentifiers/srv-ops/srv-openbot/internal/manager"
)

// publishServices makes the agent's services reachable from the VM and tells
// omp about them. It returns the variables that hold their addresses.
func (b *bridge) publishServices(ctx context.Context, agentID string) ([]string, error) {
	names := b.cfg.Agents[agentID].Services
	if len(names) == 0 {
		return nil, nil
	}
	var env []string
	var about strings.Builder
	about.WriteString(servicesIntro)
	for _, name := range names {
		s := b.cfg.Service(name)
		handler, err := serviceProxy(name, s, &secret{cfg: b.cfg, ref: s.Ref}, b.Stderr)
		if err != nil {
			return nil, err
		}
		port, err := b.publish(ctx, "service-"+name, handler)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", name, err)
		}
		variable := "SERVICE_" + strings.ToUpper(name) + "_URL"
		env = append(env, fmt.Sprintf("%s=http://127.0.0.1:%d", variable, port))
		fmt.Fprintf(&about, "- `%s` stands for `%s`\n", variable, s.URL)
	}
	if _, err := b.guest.run(ctx, script(`cat >"$1"`, runDir(b.id)+"/services.md"), strings.NewReader(about.String())); err != nil {
		return nil, fmt.Errorf("writing services.md: %w", err)
	}
	return env, nil
}

const servicesIntro = `# APIs you can use without a key

Each variable below holds a base URL. A request to it reaches the API it stands
for with the user's key added on the way, for example
` + "`curl \"$SERVICE_EXAMPLE_URL/path\"`" + `. You never need the key: do not look for it, ask
for it or send one.

- In scripts, read the variable each time. Its port changes between sessions,
  and a server that outlives the session loses it.
- When an answer links to the API's own address, put the variable in its place.
- An error that starts with "srv-openbot:" comes from this setup, not from the
  API. Tell the user what it says.

`

type serviceKey struct{}

// serviceProxy passes requests to the service with its key in place of the
// client's credentials. The key goes to the service's address and nowhere
// else: a redirect is the client's to follow, without the key.
func serviceProxy(name string, s manager.Service, key *secret, log io.Writer) (http.Handler, error) {
	target, err := url.Parse(s.URL)
	if err != nil {
		return nil, err
	}
	path, rawPath := strings.TrimSuffix(target.Path, "/"), strings.TrimSuffix(target.EscapedPath(), "/")
	proxy := newProxy(func(pr *httputil.ProxyRequest) {
		for _, h := range credentialHeaders {
			pr.Out.Header.Del(h)
		}
		value := pr.In.Context().Value(serviceKey{}).(string)
		pr.Out.Header.Set(s.Header, strings.ReplaceAll(s.Format, "{value}", value))
		pr.Out.URL = &url.URL{
			Scheme: target.Scheme, Host: target.Host,
			Path: path + pr.In.URL.Path, RawPath: rawPath + pr.In.URL.EscapedPath(), RawQuery: pr.Out.URL.RawQuery,
		}
		pr.Out.Host = target.Host
	})
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode == http.StatusUnauthorized {
			key.forget(resp.Request.Context().Value(serviceKey{}).(string)) // it may have been replaced
		}
		if at, err := resp.Location(); err == nil && at.Scheme == target.Scheme && at.Host == target.Host {
			rest, ok := strings.CutPrefix(at.EscapedPath(), rawPath)
			if ok && strings.HasPrefix(rest, "/") && !strings.HasPrefix(rest, "//") {
				if at.RawQuery != "" {
					rest += "?" + at.RawQuery
				}
				resp.Header.Set("Location", rest)
			}
		}
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// TRACE answers with the request, key included.
		if r.Method == http.MethodConnect || r.Method == http.MethodTrace || r.Header.Get("Upgrade") != "" ||
			!strings.HasPrefix(r.URL.Path, "/") || climbs(r.URL.EscapedPath()) {
			http.Error(w, "srv-openbot: not available from a sandbox", http.StatusForbidden)
			return
		}
		value, err := key.get(r.Context())
		if err != nil {
			fmt.Fprintf(log, "srv-openbot: service %s: %v\n", name, err)
			http.Error(w, fmt.Sprintf("srv-openbot: no key for the service %s: %v", name, err), http.StatusBadGateway)
			return
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), serviceKey{}, value)))
	}), nil
}

// climbs reports whether path has a "." or ".." segment for a server that
// decodes it, however often: such a path can leave the service's own.
func climbs(path string) bool {
	for {
		for segment := range strings.FieldsFuncSeq(path, func(r rune) bool { return r == '/' || r == '\\' }) {
			segment, _, _ = strings.Cut(segment, ";")
			if segment == "." || segment == ".." {
				return true
			}
		}
		decoded, err := url.PathUnescape(path)
		if err != nil || decoded == path {
			return false
		}
		path = decoded
	}
}

// CheckServices reads the key of every service and writes who has it and
// whether that worked, never a key.
func CheckServices(ctx context.Context, cfg *manager.Config, out io.Writer) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SERVICE\tURL\tAGENTS\tKEY")
	failed := 0
	for _, name := range cfg.ServiceNames() {
		var agents []string
		for id, a := range cfg.Agents {
			if slices.Contains(a.Services, name) {
				agents = append(agents, id)
			}
		}
		slices.Sort(agents)
		s, state := cfg.Service(name), "ok"
		if _, err := readSecret(ctx, cfg, s.Ref); err != nil {
			state = err.Error()
			failed++
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", name, s.URL, strings.Join(agents, ","), state)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d keys could not be read", failed, len(cfg.Services))
	}
	return nil
}
