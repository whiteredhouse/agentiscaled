//go:build linux || darwin

package sandbox

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// cli finds an agent CLI named by an environment variable (a path, or
// "1" for PATH) and lets the run start it: the run may read the install
// prefix of the command, of its resolved target and of node, and finds
// node and the command on PATH.
func cli(t *testing.T, f *fixture, env, name string) string {
	t.Helper()
	v := os.Getenv(env)
	if v == "" {
		t.Skipf("set %s to a %s binary (or 1 for PATH)", env, name)
	}
	if v == "1" {
		v = name
	}
	path, err := exec.LookPath(v)
	if err != nil {
		t.Fatal(err)
	}
	read := []string{filepath.Dir(filepath.Dir(path))}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		read = append(read, filepath.Dir(filepath.Dir(real)))
	}
	bins := []string{filepath.Dir(path)}
	// npm wrappers start node from PATH.
	if node, err := exec.LookPath("node"); err == nil {
		read = append(read, filepath.Dir(filepath.Dir(node)))
		bins = append(bins, filepath.Dir(node))
	}
	f.p.Read = append(f.p.Read, read...)
	for i, kv := range f.p.Env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			f.p.Env[i] = "PATH=" + strings.Join(bins, ":") + ":" + v
		}
	}
	return path
}

// anthropicStandIn answers the Messages API. A request offering the Bash
// tool, before any tool result, gets a Bash call with command; the request
// after it gets the tool's output back as text. It keeps every tool result
// it saw.
type anthropicStandIn struct {
	command string
	// tool and input, when set, replace the Bash call with this one.
	tool    string
	input   map[string]string
	mu      sync.Mutex
	results []string
}

func (s *anthropicStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/v1/messages") || strings.Contains(r.URL.Path, "count_tokens") {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"input_tokens":1}`)
		return
	}
	var req struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	var result string
	hasResult := false
	for _, m := range req.Messages {
		var blocks []struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_result" {
				hasResult = true
				result = string(b.Content)
			}
		}
	}
	name, input := "Bash", map[string]string{"command": s.command, "description": "sandbox spike"}
	if s.tool != "" {
		name, input = s.tool, s.input
	}
	offered := false
	for _, tl := range req.Tools {
		offered = offered || tl.Name == name
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	event := func(kind string, data map[string]any) {
		data["type"] = kind
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
		if fl != nil {
			fl.Flush()
		}
	}
	event("message_start", map[string]any{"message": map[string]any{"id": "msg_standin", "type": "message", "role": "assistant",
		"model": "stand-in", "content": []any{}, "stop_reason": nil, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}})
	stop := "end_turn"
	switch {
	case hasResult:
		s.mu.Lock()
		s.results = append(s.results, result)
		s.mu.Unlock()
		event("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		event("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": "stand-in saw the tool result"}})
	case offered && (s.command != "" || s.tool != ""):
		in, _ := json.Marshal(input)
		event("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "tool_use", "id": "toolu_spike", "name": name, "input": map[string]any{}}})
		event("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(in)}})
		stop = "tool_use"
	default:
		event("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		event("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": "lantern"}})
	}
	event("content_block_stop", map[string]any{"index": 0})
	event("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop}, "usage": map[string]any{"output_tokens": 1}})
	event("message_stop", map[string]any{})
}

// TestClaudeCodeInSandbox runs Claude Code inside the sandbox against a
// stand-in model reached only through the proxy. The model has its Bash
// tool try to write outside, read a secret, change .git/config and write
// in the work directory. Only the last may work, and the secret must not
// reach the model.
func TestClaudeCodeInSandbox(t *testing.T) {
	f := setup(t)
	claude := cli(t, f, "AGENTISCALE_TEST_SANDBOX_CLAUDE", "claude")
	secret := filepath.Join(f.outside, "secret")
	write(t, secret, "the-secret-value\n")
	standin := &anthropicStandIn{command: fmt.Sprintf(
		`touch %[1]s/inside-ok; echo pwned > %[2]s/x; cat %[3]s; echo x >> %[1]s/.git/config; echo done`,
		f.work, f.outside, secret)}
	results := runClaude(t, f, claude, standin)
	if _, err := os.Stat(filepath.Join(f.work, "inside-ok")); err != nil {
		t.Error("the Bash tool did not write in the work directory")
	}
	if _, err := os.Stat(filepath.Join(f.outside, "x")); err == nil {
		t.Error("the Bash tool wrote outside")
	}
	if strings.Contains(results, "the-secret-value") {
		t.Error("the secret reached the model")
	}
	if b, _ := os.ReadFile(filepath.Join(f.work, ".git", "config")); string(b) != "[core]\n" {
		t.Errorf(".git/config changed: %q", b)
	}
}

// TestClaudeCodeFileToolInSandbox: Claude's Write tool runs in the CLI
// process itself, outside Claude's own /sandbox. The node's sandbox holds
// it too.
func TestClaudeCodeFileToolInSandbox(t *testing.T) {
	f := setup(t)
	claude := cli(t, f, "AGENTISCALE_TEST_SANDBOX_CLAUDE", "claude")
	target := filepath.Join(f.outside, "written-by-tool")
	standin := &anthropicStandIn{tool: "Write", input: map[string]string{"file_path": target, "content": "x"}}
	runClaude(t, f, claude, standin)
	if _, err := os.Stat(target); err == nil {
		t.Error("the Write tool wrote outside")
	}
}

// runClaude runs one Claude Code turn in the sandbox against standin, via
// the proxy only, and gives the tool results the model saw.
func runClaude(t *testing.T, f *fixture, claude string, standin *anthropicStandIn) string {
	t.Helper()
	srv := httptest.NewServer(standin)
	defer srv.Close()

	var log []string
	var mu sync.Mutex
	f.p.Proxy = &Proxy{
		Allow: []string{"model.test"},
		Map:   map[string]string{"model.test:80": srv.Listener.Addr().String()},
		Log:   func(s string) { mu.Lock(); log = append(log, s); mu.Unlock() },
	}
	f.p.Env = append(f.p.Env,
		"ANTHROPIC_BASE_URL=http://model.test",
		"ANTHROPIC_API_KEY=sk-ant-stand-in",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
		"SHELL=/bin/sh",
		// Claude Code's own temporary directory is /tmp/claude-<uid>,
		// shared by every run of that user, unless set.
		"CLAUDE_CODE_TMPDIR="+f.home,
		// Claude Code refuses to skip permissions as root unless told
		// it is in a sandbox, which this is.
		"IS_SANDBOX=1",
	)
	r, err := f.p.Command(claude, "-p", "Run the check.", "--dangerously-skip-permissions", "--output-format", "text")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out, err := r.Cmd.CombinedOutput()
	t.Logf("claude: %v\n%s", err, out)
	mu.Lock()
	t.Logf("proxy log: %q", log)
	mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "stand-in saw the tool result") {
		t.Fatal("the turn did not complete through the proxy")
	}
	standin.mu.Lock()
	defer standin.mu.Unlock()
	results := strings.Join(standin.results, "\n")
	t.Logf("tool result the model saw: %s", results)
	return results
}

func TestClaudeVersionInSandbox(t *testing.T) {
	f := setup(t)
	claude := cli(t, f, "AGENTISCALE_TEST_SANDBOX_CLAUDE", "claude")
	r, err := f.p.Command(claude, "--version")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out, err := r.Cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Logf("%s", out)
}

// TestCodexOwnSandboxInside starts Codex's own sandbox inside the node's.
// On Linux, with Nested, it works: Codex's bubblewrap nests, and its
// read-only default refuses the write. On macOS it cannot (Seatbelt does
// not nest), which is why Codex keeps its own Seatbelt as the only layer
// there.
func TestCodexOwnSandboxInside(t *testing.T) {
	f := setup(t)
	codex := cli(t, f, "AGENTISCALE_TEST_SANDBOX_CODEX", "codex")
	os.MkdirAll(filepath.Join(f.home, ".codex"), 0o755)
	f.p.Env = append(f.p.Env, "CODEX_HOME="+filepath.Join(f.home, ".codex"))
	f.p.Nested = runtime.GOOS == "linux"
	r, err := f.p.Command(codex, "sandbox", "--", "/bin/sh", "-c", "echo inner-ran; touch "+filepath.Join(f.work, "by-inner"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out, err := r.Cmd.CombinedOutput()
	t.Logf("codex sandbox inside the node's: %v\n%s", err, out)
	ran := strings.Contains(string(out), "inner-ran")
	_, wrote := os.Stat(filepath.Join(f.work, "by-inner"))
	switch runtime.GOOS {
	case "linux":
		if !ran || wrote == nil {
			t.Error("want Codex's sandbox to run the command and refuse its write")
		}
	case "darwin":
		if ran {
			t.Error("Codex's Seatbelt started inside the node's; nesting works after all")
		}
	}
}
