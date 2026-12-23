package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// put writes files, given as path and content, below dir.
func put(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNamed(t *testing.T) {
	base := t.TempDir()
	T, G, L := base+"/Transfers", base+"/Transfers/generated", base+"/skills"
	put(t, T, map[string]string{
		"ab": "", "ab-2": "", "ab c.png": "", "dir/f": "", "é#1?.txt": "", "100%": "", `q"q`: "", "group/mine/f": "", "generated/ab": "", "generated/g.png": "",
	})
	s := &syncer{roots: []string{L, T + "/group/mine"}, shared: []string{T, G, base + "/missing"}}
	for text, want := range map[string][]string{
		"see " + T + "/ab":                       {"/ab"},
		"see " + T + "/ab.":                      {"/ab"},
		"see " + T + "/ab... and " + T + "/ab,":  {"/ab"},
		"[x](" + T + "/ab)":                      {"/ab"},
		"`" + T + "/ab`:3":                       {"/ab"},
		T + "/ab/x":                              {"/ab"},
		T + "/ab-2":                              {"/ab-2"},
		T + "/ab-23":                             nil,
		T + "/abc":                               nil,
		T + "/ab_":                               nil,
		T + "/ab.png":                            nil,
		T + "/abé":                               nil,
		T + "/ab c.png and more":                 {"/ab c.png"},
		T + "/dir/f " + T + "/ab":                {"/dir", "/ab"},
		T + `/q"q`:                               {`/q"q`},
		T:                                        nil,
		T + "/":                                  nil,
		T + "/other":                             nil,
		T + "/../Transfers":                      nil,
		T + "/generated":                         nil, // a root of its own
		T + "/generated/":                        nil,
		T + "/group/x":                           nil, // holds a root
		T + "/generated/g.png":                   {"/generated/g.png"},
		T + "/generated/ab":                      {"/generated/ab"},
		base + "/missing/ab":                     nil,
		"file://" + T + "/ab%20c.png":            {"/ab c.png"},
		"<file://localhost" + T + "/ab%20c.png>": {"/ab c.png"},
		"file://" + T + "/%C3%A9%231%3F.txt":     {"/é#1?.txt"},
		"file://" + T + "/100%25":                {"/100%"},
		"file://" + T + "/%61b":                  {"/ab"},
		"file://" + T + "/ab#L3":                 {"/ab"},
		"file://" + T + "/ab%20d":                nil,
		"file://" + T + "/ab%2Fx":                nil,
		"file://" + strings.ReplaceAll(T, "Transfers", "%54ransfers") + "/ab": {"/ab"},
		L:              {"skills"},
		L + "/x/y.md":  {"skills"},
		L + "-of-mine": nil,
	} {
		line, _ := json.Marshal(map[string]any{"a": []any{1, map[string]string{"b": text}}})
		unicode := strings.ReplaceAll(string(line), "/", `\u002f`)
		for form, line := range map[string]string{"json": string(line), "escaped": unicode, "event": "data: " + string(line) + "\r\n", "part": `  "x": ` + string(line[5:len(line)-2]) + ",\n"} {
			var got []string
			for _, r := range s.named([]byte(line)) {
				if r.entry == "" {
					got = append(got, filepath.Base(r.root))
				} else {
					got = append(got, strings.TrimPrefix(filepath.Join(r.root, r.entry), T))
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s %s names %q, want %q", form, line, got, want)
			}
		}
	}
}

func TestLineReader(t *testing.T) {
	for _, data := range []string{"", "x", "a\nb", "a\r\n\r\nb\rc\n", strings.Repeat("long", 50_000) + "\nend"} {
		for name, wrap := range map[string]func(io.Reader) io.Reader{"whole": func(r io.Reader) io.Reader { return r }, "bytes": iotest.OneByteReader, "eof": iotest.DataErrReader} {
			var out, seen strings.Builder
			r := &lineReader{body: io.NopCloser(wrap(strings.NewReader(data)))}
			r.before = func(line []byte) {
				if seen.String() != out.String() {
					t.Errorf("%s: a line was checked before the last one was passed on", name)
				}
				seen.Write(line)
			}
			buf := make([]byte, 7000)
			for {
				n, err := r.Read(buf)
				out.Write(buf[:n])
				if out.Len() > seen.Len() {
					t.Fatalf("%s: data was passed on unchecked", name)
				}
				if err != nil {
					if err != io.EOF {
						t.Fatal(err)
					}
					break
				}
			}
			if out.String() != data || seen.String() != data {
				t.Errorf("%s: %d bytes became %d, %d checked", name, len(data), out.Len(), seen.Len())
			}
		}
	}
	r := &lineReader{body: io.NopCloser(io.MultiReader(strings.NewReader("part"), iotest.ErrReader(errors.New("cut")))), before: func([]byte) {}}
	if data, err := io.ReadAll(r); string(data) != "part" || err == nil || err.Error() != "cut" {
		t.Errorf("a broken body = %q, %v", data, err)
	}
}

// sharedEnv has a shared root with this agent's files, in transfer-1 and
// generated, and another agent's.
func sharedEnv(t *testing.T) (e *env, shared string, inVM func(string) string) {
	base := t.TempDir()
	shared = filepath.Join(base, "Transfers")
	put(t, shared, map[string]string{
		"transfer-1/a b.txt": "mine", "transfer-1/sub/c": "mine too", "transfer-11/x": "foreign-content", "foreign-name/f": "foreign-content",
		"my file.txt": "mine", "generated/img-1.png": "mine", "generated/foreign-img.png": "foreign-content",
	})
	for name, target := range map[string]string{"transfer-1/link": "../foreign-name/f", "alias": "foreign-name"} {
		if err := os.Symlink(target, filepath.Join(shared, name)); err != nil {
			t.Fatal(err)
		}
	}
	e = newEnv(t, nil)
	roots, _ := json.Marshal([]string{shared, shared + "/generated", base + "/webhook-events"})
	e.vars["OPENBOT_SANDBOX_SHARED_READ_ROOTS"] = string(roots)
	return e, shared, func(name string) string {
		data, err := os.ReadFile(filepath.Join(e.guest.root, shared, name))
		if err != nil {
			return "<none>"
		}
		return string(data)
	}
}

func TestSharedRoots(t *testing.T) {
	e, shared, inVM := sharedEnv(t)
	e.start()
	check := func(want map[string]string) {
		t.Helper()
		for name, content := range want {
			if got := inVM(name); got != content {
				t.Errorf("%s in the VM = %q, want %q", name, got, content)
			}
		}
		if got := e.guest.got.String(); strings.Contains(got, "foreign") || strings.Contains(got, "transfer-11") {
			t.Fatal("another agent's file, or its name, went to the VM")
		}
	}
	prompt := func(method, text string) {
		t.Helper()
		block, _ := json.Marshal(text)
		e.ask(`{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{"sessionId":"s","prompt":[{"type":"text","text":` + string(block) + `}]}}`)
	}
	e.ask(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/x","_meta":{"file":"` + shared + `/generated/img-1.png"}}}`)
	check(map[string]string{"generated/img-1.png": "mine", "transfer-1/a b.txt": "<none>"})
	prompt("session/prompt", "nothing in "+shared+" or "+shared+"/generated/ or "+shared+"/transfer")
	check(map[string]string{"transfer-1/a b.txt": "<none>"})
	prompt("session/prompt", "read '"+shared+"/transfer-1/a b.txt'.")
	check(map[string]string{"transfer-1/a b.txt": "mine", "transfer-1/sub/c": "mine too", "transfer-1/link": "<none>", "my file.txt": "<none>"})
	put(t, shared, map[string]string{"transfer-1/new": "later"})
	prompt("_session/steering", "[f](file://"+shared+"/my%20file.txt) and file://"+shared+"/transfer-1/")
	check(map[string]string{"my file.txt": "mine", "transfer-1/new": "later"})
	uploads := e.guest.uploads
	prompt("session/prompt", shared+"/transfer-1 "+shared+"/gone "+shared+"/alias")
	if check(nil); e.guest.uploads != uploads {
		t.Error("copied again without a change")
	}
}

// post calls the MCP server at url through the bridge.
func post(t *testing.T, url string) io.ReadCloser {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp.Body
}

func (e *env) openWith(server string) string {
	e.t.Helper()
	line := e.ask(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/x","mcpServers":[{"type":"http","name":"h","url":"` + server + `","headers":[]}]}}`)
	_, url, _ := strings.Cut(line, `"url":"`)
	url, _, _ = strings.Cut(url, `"`)
	return url
}

func TestToolResultsNameNewFiles(t *testing.T) {
	e, shared, inVM := sharedEnv(t)
	local := filepath.Join(t.TempDir(), "browser-screenshots")
	e.vars["OPENBOT_SANDBOX_LOCAL_READ_ROOTS"] = `["` + local + `"]`
	// serve starts an MCP server that answers with what next yields, as the
	// events of a stream or as one JSON body.
	serve := func(kind string, next chan string) string {
		mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if enc := r.Header.Get("Accept-Encoding"); enc != "" {
				t.Errorf("Accept-Encoding = %q", enc)
			}
			w.Header().Set("Content-Type", kind)
			w.(http.Flusher).Flush()
			for data := range next {
				io.WriteString(w, data)
				w.(http.Flusher).Flush()
				if kind == "application/json" {
					return
				}
			}
		}))
		t.Cleanup(mcp.Close)
		return e.openWith(mcp.URL)
	}
	e.start()
	event := func(text string) string {
		return fmt.Sprintf("event: message\ndata: {\"jsonrpc\":\"2.0\",\"result\":{\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n\n", text)
	}
	expect := func(body io.Reader, want string) {
		t.Helper()
		got := make(chan string, 1)
		go func() {
			buf := make([]byte, len(want))
			n, _ := io.ReadFull(body, buf)
			got <- string(buf[:n])
		}()
		select {
		case s := <-got:
			if s != want {
				t.Fatalf("got %q, want %q", s, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%q was held back", want)
		}
	}

	next := make(chan string)
	stream := post(t, serve("text/event-stream", next))
	// The VM takes no files now, and data that names none does not mind.
	hold := make(chan struct{})
	e.guest.hold(hold)
	next <- event("progress in " + shared)
	expect(stream, event("progress in "+shared))
	put(t, local, map[string]string{"shot.png": "pixels"})
	put(t, shared, map[string]string{"generated/img-2.png": "drawn"})
	result := event("saved " + local + "/shot.png and " + shared + "/generated/img-2.png")
	next <- result
	early := make(chan struct{})
	head := strings.Index(result, "data:")
	expect(stream, result[:head])
	go func() {
		defer close(early)
		expect(stream, result[head:])
	}()
	select {
	case <-early:
		t.Fatal("a result arrived before its files")
	case <-time.After(50 * time.Millisecond):
	}
	close(hold)
	<-early
	screenshot, _ := os.ReadFile(filepath.Join(e.guest.root, local, "shot.png"))
	if string(screenshot) != "pixels" || inVM("generated/img-2.png") != "drawn" {
		t.Fatalf("screenshot %q, image %q", screenshot, inVM("generated/img-2.png"))
	}
	close(next)

	// Plain JSON without a line end.
	next = make(chan string, 2)
	url := serve("application/json", next)
	put(t, shared, map[string]string{"generated/img-3.png": "drawn"})
	body := `{"result":{"path":"` + shared + `/generated/img-3.png"}}`
	next <- body
	if got, err := io.ReadAll(post(t, url)); err != nil || string(got) != body || inVM("generated/img-3.png") != "drawn" {
		t.Fatalf("result %q, %v; image %q", got, err, inVM("generated/img-3.png"))
	}

	// The result arrives even if its file cannot be copied.
	e.guest.failSend = errors.New("no space left on device")
	put(t, shared, map[string]string{"generated/img-4.png": "drawn"})
	body = strings.Replace(body, "img-3", "img-4", 1)
	next <- body
	if got, err := io.ReadAll(post(t, url)); err != nil || string(got) != body || !strings.Contains(e.stderr.String(), "no space left on device") {
		t.Fatalf("result %q, %v; log %q", got, err, e.stderr.String())
	}
	if got := e.guest.got.String(); strings.Contains(got, "foreign") {
		t.Error("another agent's file, or its name, went to the VM")
	}
}
