package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
)

var discardLog = log.New(io.Discard, "", 0)

// upstreamTransport ignores proxy settings: everything it reaches is named
// explicitly, and most of it is on this host.
var upstreamTransport = &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 8}

// allowed lists every request a VM may make to the model API. The same port
// serves the API's management, which must stay out of reach.
var allowed = map[string]bool{
	"POST /v1/messages":              true,
	"POST /v1/messages/count_tokens": true,
	"POST /v1/responses":             true,
	"POST /v1/responses/compact":     true,
	"POST /v1/chat/completions":      true,
	"GET /v1/models":                 true,
}

// credentialHeaders are the headers a client can authenticate with.
var credentialHeaders = []string{"Authorization", "Proxy-Authorization", "X-Api-Key", "X-Goog-Api-Key", "X-Management-Key", "Cookie"}

// modelProxy passes the allowed requests to upstream with key in place of the
// client's credentials.
func modelProxy(upstream *url.URL, key string) http.Handler {
	proxy := newProxy(func(pr *httputil.ProxyRequest) {
		for _, h := range credentialHeaders {
			pr.Out.Header.Del(h)
		}
		pr.Out.Header.Set("Authorization", "Bearer "+key)
		query := pr.In.URL.Query()
		query.Del("key")
		query.Del("auth_token")
		// The path is one of the constants in allowed.
		pr.Out.URL = &url.URL{Scheme: upstream.Scheme, Host: upstream.Host, Path: pr.In.URL.Path, RawQuery: query.Encode()}
		pr.Out.Host = upstream.Host
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The request line as sent, before any decoding or cleaning: an
		// encoded, unclean or absolute path matches nothing.
		path, _, _ := strings.Cut(r.RequestURI, "?")
		if !allowed[r.Method+" "+path] || r.Header.Get("Upgrade") != "" {
			http.Error(w, "srv-openbot: not available from a sandbox", http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// newProxy returns a proxy that streams and that cancels the upstream request
// when the client goes away.
func newProxy(rewrite func(*httputil.ProxyRequest)) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:       rewrite,
		Transport:     upstreamTransport,
		FlushInterval: -1,
		ErrorLog:      discardLog,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "srv-openbot: the server on the host did not answer", http.StatusBadGateway)
		},
	}
}

// bridgeMCP makes one of the client's MCP servers reachable from the VM and
// points its entry there. The server's address and headers, which can hold
// tokens, stay on this host.
func (b *bridge) bridgeMCP(ctx context.Context, server message) error {
	var name, kind, address string
	json.Unmarshal(server["name"], &name)
	json.Unmarshal(server["type"], &kind)
	json.Unmarshal(server["url"], &address)
	if kind != "http" && kind != "sse" {
		return fmt.Errorf("MCP server %q is not an http or sse server; a command would have to run on the host", name)
	}
	target, err := url.Parse(address)
	if err != nil || target.Scheme != "http" && target.Scheme != "https" || !isLoopback(target.Hostname()) {
		return fmt.Errorf("MCP server %q is not on a loopback address of the host", name)
	}
	if upstream, err := url.Parse(b.cfg.ModelUpstream); err != nil || isLoopback(upstream.Hostname()) && portOf(upstream) == portOf(target) {
		return fmt.Errorf("MCP server %q is on the model API's port, which sandboxes reach only through its allowlist", name)
	}
	var headers []struct{ Name, Value string }
	if raw := server["headers"]; raw != nil {
		if err := json.Unmarshal(raw, &headers); err != nil {
			return fmt.Errorf("MCP server %q: headers: malformed", name)
		}
	}
	id := kind + " " + address + " " + string(server["headers"])
	guestURL, ok := b.mcp[id]
	if !ok {
		port, err := b.publish(ctx, "mcp"+strconv.Itoa(len(b.mcp)), mcpProxy(target, kind == "sse", headers, b.files))
		if err != nil {
			return fmt.Errorf("MCP server %q: %w", name, err)
		}
		at := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Path: mcpPath}
		if kind == "sse" {
			at.Path, at.RawPath, at.RawQuery = target.Path, target.RawPath, target.RawQuery
		}
		guestURL = at.String()
		b.mcp[id] = guestURL
	}
	server["url"] = encode(guestURL)
	server["headers"] = encode([]any{})
	return nil
}

// mcpPath is where the VM finds an http MCP server, whatever its path is on
// this host.
const mcpPath = "/mcp"

// mcpProxy passes requests to target, with headers added. An http server has
// one address, and only that is reachable. An sse server names a second one
// at run time, so all of its origin is. A file that a response names, such as
// a screenshot a tool just saved, is in the VM before the response.
func mcpProxy(target *url.URL, sse bool, headers []struct{ Name, Value string }, files *syncer) http.Handler {
	proxy := newProxy(func(pr *httputil.ProxyRequest) {
		out := *target
		out.User = nil
		if sse {
			out.Path, out.RawPath, out.RawQuery = pr.In.URL.Path, pr.In.URL.RawPath, pr.In.URL.RawQuery
		}
		pr.Out.URL = &out
		pr.Out.Host = target.Host            // servers check it against DNS rebinding
		pr.Out.Header.Del("Accept-Encoding") // responses are searched for paths
		for _, h := range headers {
			pr.Out.Header.Set(h.Name, h.Value)
		}
	})
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode == http.StatusSwitchingProtocols {
			return nil
		}
		if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
			fmt.Fprintf(files.log, "srv-openbot: an MCP server compressed a response unasked (%s); files it names may be missing in the VM\n", enc)
			return nil
		}
		ctx := resp.Request.Context()
		resp.Body = &lineReader{body: resp.Body, before: func(line []byte) { files.syncResult(ctx, line) }}
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sse && r.URL.Path != mcpPath {
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	return map[string]string{"http": "80", "https": "443"}[u.Scheme]
}
