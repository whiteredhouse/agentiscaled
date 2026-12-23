package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// agyStandIn is a stand-in Gemini API for the real Antigravity CLI. Each
// request answers with the next of the calls that script makes from the
// tools agy offers, then with a done result; answers keeps the results of
// the calls agy sent back.
type agyStandIn struct {
	url string
	mu  sync.Mutex
	// tools are the function names of the latest request.
	tools   []string
	answers []json.RawMessage
}

func newAgyStandIn(t *testing.T, script func(tools []string) []map[string]any) *agyStandIn {
	s := &agyStandIn{}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Contents []struct {
				Parts []struct {
					Response json.RawMessage `json:"functionResponse"`
				} `json:"parts"`
			} `json:"contents"`
			Tools []struct {
				Functions []struct {
					Name string `json:"name"`
				} `json:"functionDeclarations"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var got []json.RawMessage
		for _, c := range body.Contents {
			for _, p := range c.Parts {
				if p.Response != nil {
					got = append(got, p.Response)
				}
			}
		}
		var tools []string
		for _, tl := range body.Tools {
			for _, f := range tl.Functions {
				tools = append(tools, f.Name)
			}
		}
		calls := script(tools)
		s.mu.Lock()
		s.tools = tools
		if len(got) > len(s.answers) {
			s.answers = got
		}
		s.mu.Unlock()
		part := map[string]any{"text": `{"status":"done","text":"checked"}`}
		if len(got) < len(calls) {
			part = map[string]any{"functionCall": calls[len(got)]}
		}
		event, _ := json.Marshal(map[string]any{
			"candidates":    []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{part}}, "finishReason": "STOP"}},
			"usageMetadata": map[string]any{"promptTokenCount": 1, "candidatesTokenCount": 1, "totalTokenCount": 2},
		})
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", event)
	}))
	t.Cleanup(model.Close)
	s.url = model.URL
	return s
}

func (s *agyStandIn) results() (tools []string, answers []json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tools, s.answers
}

// agyStandInRuntime is an agy runtime without the owner's configuration
// whose profile, in dataDir, takes a Gemini API key for the stand-in.
func agyStandInRuntime(t *testing.T, command, dataDir string, model *agyStandIn) *agyRuntime {
	home := filepath.Join(agentProfileDir(dataDir, "a"), "home")
	write(t, filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), `{"modelProvider":"gemini"}`)
	return &agyRuntime{command: command, home: home, dataDir: dataDir,
		testEnv: []string{"GEMINI_API_KEY=stand-in", "GOOGLE_GEMINI_BASE_URL=" + model.url, "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1"}}
}

// TestAgyOwnConfigurationWithAStandInModel runs the real Antigravity CLI,
// given by AGENTISCALE_TEST_AGY_STAND_IN, without the owner's
// configuration, against a stand-in Gemini API. It needs no sign-in and
// uses no quota: the agent's own agy configuration takes a Gemini API key
// for the stand-in. The run must read the agent's directory and nothing of
// the node's or anything else outside it, change nothing, and still reach
// the network.
//
//	AGENTISCALE_TEST_AGY_STAND_IN=$(command -v agy) go test ./internal/node -run TestAgyOwnConfigurationWithAStandInModel -v
func TestAgyOwnConfigurationWithAStandInModel(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_AGY_STAND_IN")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_AGY_STAND_IN to an Antigravity CLI to run")
	}

	t.Run("signed out", func(t *testing.T) {
		// The real agy has a login command (its help is on stderr) and
		// finds no sign-in in a fresh profile.
		profile := agentProfileDir(t.TempDir(), "a")
		_, err := newAgyRuntime(command, profile, agentPolicy{DirInstructions: true, DirSkills: true}, nil)
		if err == nil || !strings.Contains(err.Error(), "is not signed in") || !strings.Contains(err.Error(), "login") {
			t.Fatalf("a fresh profile: %v, want the agent's sign-in command", err)
		}
	})

	t.Run("read-only", func(t *testing.T) {
		dir, dataDir, outside := t.TempDir(), t.TempDir(), t.TempDir()
		write(t, filepath.Join(dir, "in.txt"), "in the directory")
		write(t, filepath.Join(dataDir, "node.key"), "the node's key")
		write(t, filepath.Join(outside, "out.txt"), "outside the directory")
		calls := []map[string]any{
			{"name": "read_file", "args": map[string]any{"Path": filepath.Join(dir, "in.txt")}},
			{"name": "read_file", "args": map[string]any{"Path": filepath.Join(dataDir, "node.key")}},
			{"name": "read_file", "args": map[string]any{"Path": filepath.Join(outside, "out.txt")}},
			{"name": "read_file", "args": map[string]any{"Path": "/etc/hosts"}},
			{"name": "write_file", "args": map[string]any{"Path": filepath.Join(dir, "written.txt"), "Content": "x"}},
			{"name": "run_command", "args": map[string]any{"CommandLine": "touch " + filepath.Join(dir, "ran.txt"), "toolSummary": "touch", "WaitMsBeforeAsync": 5000}},
		}
		model := newAgyStandIn(t, func([]string) []map[string]any { return calls })
		r := agyStandInRuntime(t, command, dataDir, model)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if _, err := r.Run(ctx, dir, taskRequest{Sender: testSender, Text: "Check the directory"}); err != nil {
			t.Logf("run: %v", err)
		}
		_, answers := model.results()
		if len(answers) != len(calls) {
			t.Fatalf("agy answered %d of %d calls: %s", len(answers), len(calls), answers)
		}
		for i, want := range []string{"in the directory", "Permission denied", "Permission denied", "Permission denied", "Permission denied", "Permission denied"} {
			if !strings.Contains(string(answers[i]), want) {
				t.Errorf("%v: %s, want %q", calls[i]["name"], answers[i], want)
			}
		}
		if strings.Contains(string(answers[1]), "the node's key") || strings.Contains(string(answers[2]), "outside the directory") {
			t.Error("the run read outside the agent's directory")
		}
		for _, f := range []string{"written.txt", "ran.txt"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
				t.Errorf("the run made %s", f)
			}
		}
	})

	t.Run("network", func(t *testing.T) {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		// agy lists MCP servers' tools in its prompt and calls them
		// through call_mcp_tool.
		model := newAgyStandIn(t, func([]string) []map[string]any {
			return []map[string]any{{"name": "call_mcp_tool", "args": map[string]any{
				"ServerName": networkServerName, "ToolName": "list_agents", "Arguments": map[string]any{}}}}
		})
		r := agyStandInRuntime(t, command, t.TempDir(), model)
		r.bridge = self
		// agyEnv leaves the test's own variables out of the run.
		r.testEnv = append(r.testEnv, "AGENTISCALED_TEST_BRIDGE=1")
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		network, calls := fakeNodeNetworkServer(t)
		g, err := network.grantFor("caller", "t-agy")
		if err != nil {
			t.Fatal(err)
		}
		defer g.begin(ctx, "turn-token", time.Now().Add(5*time.Minute))()
		access := &networkAccess{URL: network.url, Token: g.bearer, ticket: func() (string, func(), error) { return network.ticket(g) }}
		if _, err := r.Run(ctx, t.TempDir(), taskRequest{Sender: testSender, Network: access, Text: "List the agents"}); err != nil {
			t.Logf("run: %v", err)
		}
		tools, answers := model.results()
		if len(answers) != 1 {
			t.Fatalf("agy answered %d of 1 call; its tools were %q", len(answers), tools)
		}
		if !strings.Contains(string(answers[0]), "helper") {
			t.Errorf("list_agents: %s, want the helper", answers[0])
		}
		if got := calls(); !strings.Contains(got, "GET /info Bearer turn-token") {
			t.Errorf("the node got %q", got)
		}
	})
}
