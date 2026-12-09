package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestOpencodeWithAStandInModel runs the real OpenCode CLI, given by
// AGENTISCALE_TEST_OPENCODE, in a home of its own whose configuration names
// one provider: openAIStandIn, an OpenAI-compatible stand-in, so no key or
// sign-in is needed. A turn answers in turnSchema; a plain answer is the
// result; and a question resumes its session (-s) with the caller's answer.
//
//	AGENTISCALE_TEST_OPENCODE=$(command -v opencode) go test ./internal/node -run TestOpencodeWithAStandInModel -v
func TestOpencodeWithAStandInModel(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_OPENCODE")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_OPENCODE to an OpenCode CLI to run")
	}
	var requests atomic.Int64
	model := httptest.NewServer(openAIStandIn{requests: &requests})
	t.Cleanup(model.Close)
	home := t.TempDir()
	for k, v := range map[string]string{
		"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_DATA_HOME": filepath.Join(home, ".local", "share"),
		"XDG_CACHE_HOME": filepath.Join(home, ".cache"), "XDG_STATE_HOME": filepath.Join(home, ".local", "state"),
		"OPENCODE_DISABLE_AUTOUPDATE": "1",
		// The fixture, also by name, so that no inherited OPENCODE_CONFIG
		// takes its place.
		"OPENCODE_CONFIG": filepath.Join(home, ".config", "opencode", "opencode.json"),
	} {
		t.Setenv(k, v)
	}
	config, _ := json.Marshal(map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{"standin": map[string]any{
			"npm":     "@ai-sdk/openai-compatible",
			"name":    "Stand-in",
			"options": map[string]any{"baseURL": model.URL + "/v1", "apiKey": "standin"},
			"models":  map[string]any{"m": map[string]any{"name": "Stand-in"}},
		}},
		"model":       "standin/m",
		"small_model": "standin/m",
		"autoupdate":  false,
		"share":       "disabled",
	})
	dir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	work := t.TempDir()
	// OpenCode runs through a wrapper that keeps what it prints in events,
	// so a turn's session can be read from OpenCode's own events, not
	// only from what the runtime reports.
	events := filepath.Join(t.TempDir(), "events")
	wrapper := filepath.Join(t.TempDir(), "opencode")
	script := "#!/bin/sh\nout=$(" + shellQuote(command) + " \"$@\")\nstatus=$?\nprintf '%s\\n' \"$out\" >> " + shellQuote(events) +
		"\nprintf '%s\\n' \"$out\"\nexit $status\n"
	if err := writeExecutable(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt, err := newOpencodeRuntime(ctx, wrapper, work, agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	// turn runs one turn, which must reach the stand-in, not a model of
	// some other configuration, and in one session of OpenCode's, which it
	// returns as OpenCode's events name it.
	turn := func(t *testing.T, text, session string) (turnResult, string) {
		t.Helper()
		if err := os.Remove(events); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		before := requests.Load()
		out, err := rt.Run(ctx, work, taskRequest{Sender: testSender, Text: text, Task: "opencode-standin", Session: session})
		if err != nil {
			t.Fatal(err)
		}
		if requests.Load() == before {
			t.Fatalf("turn %+v did not reach the stand-in model", out)
		}
		return out, eventSession(t, events)
	}

	t.Run("RT-TURN-3/json", func(t *testing.T) {
		out, session := turn(t, "Check main.go", "")
		if out.Question || out.Text != "All good." || out.Session == "" || session != out.Session {
			t.Fatalf("turn %+v in OpenCode's session %s", out, session)
		}
	})
	t.Run("RT-TURN-3/plain", func(t *testing.T) {
		if out, _ := turn(t, "Check main.go "+standInPlain, ""); out.Question || out.Text != "Plain text." {
			t.Fatalf("turn %+v", out)
		}
	})
	t.Run("RT-TURN-2", func(t *testing.T) {
		asked, first := turn(t, "Check a file "+standInAsk, "")
		if !asked.Question || asked.Text != "Which file?" || asked.Session == "" || first != asked.Session {
			t.Fatalf("first turn %+v in OpenCode's session %s", asked, first)
		}
		// The runtime reports the session it was asked to continue, so
		// only OpenCode's own events show that the answer ran there.
		answered, second := turn(t, "main.go", asked.Session)
		if answered.Question || answered.Text != "Checked main.go." || answered.Session != asked.Session || second != first {
			t.Fatalf("answer %+v in OpenCode's session %s, want the result in session %s", answered, second, first)
		}
	})
}

// eventSession returns the one session that the OpenCode events in path
// name, and fails the test if they name none or more than one.
func eventSession(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sessions := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		var ev struct {
			SessionID string `json:"sessionID"`
			Part      struct {
				SessionID string `json:"sessionID"`
			} `json:"part"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		for _, id := range []string{ev.SessionID, ev.Part.SessionID} {
			if id != "" {
				sessions[id] = true
			}
		}
	}
	if len(sessions) != 1 {
		t.Fatalf("OpenCode's events name sessions %v, want one:\n%s", sessions, data)
	}
	for id := range sessions {
		return id
	}
	return ""
}

// Markers in a task that tell openAIStandIn how to answer.
const (
	standInAsk   = "STANDIN-ASK"
	standInPlain = "STANDIN-PLAIN"
)

// openAIStandIn stands in for an OpenAI-compatible chat completions API.
// It answers the last user message: the answer main.go (in an <answer>
// block) to its question completes with "Checked main.go." when the
// question is in the conversation; another answer, or one whose question
// is lost, gets "Which question?"; a task with standInAsk asks "Which
// file?"; one with standInPlain answers "Plain text." in plain text; any
// other completes with "All good." in turnSchema. Requests that are not a
// turn, such as a title, get the same rules and do no harm. It counts the
// requests for a turn (whose last message holds a <request> or <answer>
// block) in requests, when set.
type openAIStandIn struct {
	requests *atomic.Int64
}

func (m openAIStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		io.WriteString(w, `{"object":"list","data":[{"id":"m","object":"model"}]}`)
		return
	}
	var req struct {
		Stream   bool `json:"stream"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var all, last string
	for _, m := range req.Messages {
		if m.Role == "user" {
			last = openAIText(m.Content)
			all += last
		}
	}
	if m.requests != nil && (strings.Contains(last, "<request>") || strings.Contains(last, "<answer>")) {
		m.requests.Add(1)
	}
	reply := `{"status":"done","text":"All good."}`
	switch {
	case strings.Contains(last, "<answer>\nmain.go\n</answer>") && strings.Contains(all, standInAsk):
		reply = `{"status":"done","text":"Checked main.go."}`
	case strings.Contains(last, "<answer>"):
		// The answer was lost or changed, or so was the conversation it
		// continues.
		reply = `{"status":"done","text":"Which question?"}`
	case strings.Contains(last, standInAsk):
		reply = `{"status":"needs_input","text":"Which file?"}`
	case strings.Contains(last, standInPlain):
		reply = "Plain text."
	}
	if !req.Stream {
		json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl-standin", "object": "chat.completion", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := func(delta map[string]any, finish any, usage any) {
		c := map[string]any{"id": "chatcmpl-standin", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		if usage != nil {
			c["usage"] = usage
		}
		b, _ := json.Marshal(c)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
	chunk(map[string]any{"content": reply}, nil, nil)
	chunk(map[string]any{}, "stop", map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2})
	io.WriteString(w, "data: [DONE]\n\n")
}

// openAIText is the text of a chat message's content: a string, or the
// text parts of a list.
func openAIText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var parts []struct {
		Type, Text string
	}
	_ = json.Unmarshal(content, &parts)
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// The stand-in answers each kind of turn, streamed or not.
func TestOpenAIStandIn(t *testing.T) {
	ms := httptest.NewServer(openAIStandIn{})
	defer ms.Close()
	answer := "<answer>\nmain.go\n</answer>"
	for _, tc := range []struct {
		texts []string
		want  string
	}{
		{[]string{"Check main.go"}, `{\"status\":\"done\",\"text\":\"All good.\"}`},
		{[]string{"Check " + standInAsk}, `needs_input`},
		{[]string{"Check " + standInPlain}, `"Plain text."`},
		{[]string{"Check " + standInAsk, "Which file?", answer}, `Checked main.go.`},
		{[]string{answer}, `Which question?`},
		{[]string{"Check " + standInAsk, "Which file?", "<answer>\n\n</answer>"}, `Which question?`},
	} {
		var messages []any
		for i, text := range tc.texts {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			messages = append(messages, map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": text}}})
		}
		for _, stream := range []bool{false, true} {
			body, _ := json.Marshal(map[string]any{"stream": stream, "messages": messages})
			resp, err := http.Post(ms.URL+"/v1/chat/completions", "application/json", strings.NewReader(string(body)))
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.Contains(string(b), tc.want) || stream && !strings.HasSuffix(string(b), "data: [DONE]\n\n") {
				t.Errorf("stream=%v %q: %s, want %q", stream, tc.texts, b, tc.want)
			}
		}
	}
}
