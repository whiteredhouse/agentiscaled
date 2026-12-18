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

// TestAgyOwnConfigurationIsReadOnly runs the real Antigravity CLI, given by
// AGENTISCALE_TEST_AGY, without the owner's configuration, against a
// stand-in Gemini API that asks it to read, write and run commands. It
// needs no sign-in and uses no quota: the agent's own agy configuration
// takes a Gemini API key for the stand-in. The run must read the agent's
// directory and nothing of the node's, and change nothing.
//
//	AGENTISCALE_TEST_AGY=$(command -v agy) go test ./internal/node -run TestAgyOwnConfigurationIsReadOnly -v
func TestAgyOwnConfigurationIsReadOnly(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_AGY")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_AGY to an Antigravity CLI to run")
	}
	dir, dataDir := t.TempDir(), t.TempDir()
	write(t, filepath.Join(dir, "in.txt"), "in the directory")
	write(t, filepath.Join(dataDir, "node.key"), "the node's key")
	calls := []map[string]any{
		{"name": "read_file", "args": map[string]any{"Path": filepath.Join(dir, "in.txt")}},
		{"name": "read_file", "args": map[string]any{"Path": filepath.Join(dataDir, "node.key")}},
		{"name": "write_file", "args": map[string]any{"Path": filepath.Join(dir, "written.txt"), "Content": "x"}},
		{"name": "run_command", "args": map[string]any{"CommandLine": "touch " + filepath.Join(dir, "ran.txt"), "toolSummary": "touch", "WaitMsBeforeAsync": 5000}},
	}
	var mu sync.Mutex
	var answers []json.RawMessage
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Contents []struct {
				Parts []struct {
					Response json.RawMessage `json:"functionResponse"`
				} `json:"parts"`
			} `json:"contents"`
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
		mu.Lock()
		if len(got) > len(answers) {
			answers = got
		}
		mu.Unlock()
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
	defer model.Close()
	home := filepath.Join(agentProfileDir(dataDir, "a"), "home")
	write(t, filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), `{"modelProvider":"gemini"}`)
	r := &agyRuntime{command: command, home: home, dataDir: dataDir,
		testEnv: []string{"GEMINI_API_KEY=stand-in", "GOOGLE_GEMINI_BASE_URL=" + model.URL, "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1"}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := r.Run(ctx, dir, taskRequest{Sender: testSender, Text: "Check the directory"}); err != nil {
		t.Logf("run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(answers) != len(calls) {
		t.Fatalf("agy answered %d of %d calls: %s", len(answers), len(calls), answers)
	}
	for i, want := range []string{"in the directory", "Permission denied", "Permission denied", "Permission denied"} {
		if !strings.Contains(string(answers[i]), want) {
			t.Errorf("%v: %s, want %q", calls[i]["name"], answers[i], want)
		}
	}
	if strings.Contains(string(answers[1]), "the node's key") {
		t.Error("the run read the node's data directory")
	}
	for _, f := range []string{"written.txt", "ran.txt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("the run made %s", f)
		}
	}
}
