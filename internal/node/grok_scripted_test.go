package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestGrokWithAScriptedModel runs the real Grok Build CLI, given by
// AGENTISCALE_TEST_GROK, with a scripted model of the test's own
// (scriptedGrokModel) in place of a real one: no key, no quota, and the
// same answers every run. It checks what TestGrokCallsTheNetwork checks
// with a real model, but of grok and the node alone: that grok runs the
// network commands the prompt names with no approval prompt, that they
// reach the node with the turn's token, that their output reaches the
// model, and that the node reads the answer grok ends with. It also checks
// that a command the allow rule does not name is refused, which ends the
// turn. grok runs with --permission-mode default, as in
// TestGrokCallsTheNetwork.
//
//	AGENTISCALE_TEST_GROK=$(command -v grok) go test ./internal/node -run TestGrokWithAScriptedModel -v
func TestGrokWithAScriptedModel(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_GROK")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_GROK to a Grok Build CLI to run")
	}
	cli := filepath.Join(t.TempDir(), "agentiscale")
	if out, err := exec.Command("go", "build", "-o", cli, "../../cmd/agentiscale").CombinedOutput(); err != nil {
		t.Fatalf("build agentiscale: %v\n%s", err, out)
	}
	model := scriptedGrokModel(t)
	rt, err := newGrokRuntime(context.Background(), command, t.TempDir(), agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true}, true,
		grokModelHome(t, "scripted", model.url, `api_key = "scripted"`, "chat_completions"))
	if err != nil {
		t.Fatal(err)
	}
	grok := rt.(*grokRuntime)
	grok.cli = cli
	grok.extra = []string{"--permission-mode", "default", "--tools", "run_terminal_cmd"}

	run := func(t *testing.T, script string) (turnResult, string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		network, calls := fakeNodeNetworkServer(t)
		access, closeGrant := network.open("turn-token", "caller", network.sentBy("t-grok"), time.Now().Add(2*time.Minute))
		defer closeGrant()
		var steps []string
		out, err := grok.Run(ctx, t.TempDir(), taskRequest{Sender: testSender, Network: access, Text: "Follow script " + script + ".",
			Progress: func(s string) { steps = append(steps, s) }})
		t.Logf("steps %q, answer %+v, error %v", steps, out, err)
		return out, calls(), err
	}

	t.Run("list", func(t *testing.T) {
		out, calls, err := run(t, "SCRIPT:list")
		if err != nil {
			t.Fatal(err)
		}
		if out.Text != "helper" {
			t.Errorf("answer %q: the command's output did not reach the model", out.Text)
		}
		if !strings.Contains(calls, "GET /info Bearer turn-token") {
			t.Errorf("the node got %q", calls)
		}
	})

	t.Run("send", func(t *testing.T) {
		out, calls, err := run(t, "SCRIPT:send")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(calls, "POST /a2a/"+testSender+"/helper Bearer turn-token") {
			t.Errorf("the node got %q", calls)
		}
		// The stand-in node refuses the task (503), and the command says
		// so; the model asks about it.
		if !out.Question || !strings.Contains(out.Text, "503") {
			t.Errorf("answer %+v is not a question about the command's 503", out)
		}
	})

	t.Run("owner command", func(t *testing.T) {
		_, calls, err := run(t, "SCRIPT:owner")
		if err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Errorf("error %v: agentiscale network tool find must not run in a turn", err)
		}
		if calls != "" {
			t.Errorf("the node got %q", calls)
		}
		if model.sawRefusedOutput() {
			t.Error("the refused command's output reached the model")
		}
	})

	t.Run("refused", func(t *testing.T) {
		_, calls, err := run(t, "SCRIPT:refused")
		if err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Errorf("error %v: a command the allow rule does not name must end the turn", err)
		}
		if calls != "" {
			t.Errorf("the node got %q", calls)
		}
		if model.sawRefusedOutput() {
			t.Error("the refused command's output reached the model")
		}
	})
}

// grokScriptedModel is an OpenAI-compatible endpoint (chat completions,
// streamed) whose model follows the script the task names: SCRIPT:list
// runs the network's agent list, SCRIPT:send sends helper a task, and
// SCRIPT:refused runs the agent list by a path the allow rule does not
// name, and SCRIPT:owner an agentiscale command the rules do not name.
// SCRIPT:card reads helper's card and answers with it. SCRIPT:mesh sends helper a task as SCRIPT:send does, and answers
// with what the command printed; SCRIPT:relay sends helper a task that asks
// a question, answers it, and answers with the result; SCRIPT:cancel sends
// helper a task that never ends, then runs sleep for as long as SLEEP:N
// says; SCRIPT:ask asks the
// sender a question, and answers "resumed: X" in a later turn whose
// request holds both SCRIPT:ask and the answer ANSWER:X. It takes the command's path from the prompt's network
// instructions, runs the one command (grok's run_terminal_command), and
// then answers with a JSON object made from its output. grok's side
// requests (a session title, a status line) get a plain answer.
type grokScriptedModel struct {
	url     string
	mu      sync.Mutex
	refused bool
}

func (m *grokScriptedModel) sawRefusedOutput() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refused
}

// grokScriptedCLI finds the network command's path in the prompt.
var grokScriptedCLI = regexp.MustCompile(`(/[A-Za-z0-9_./+@%,=:-]*/agentiscale) network agent list -json`)

// grokScriptedAnswerRef finds the task a question came from in task send's
// output; grokScriptedSleep finds how long SCRIPT:cancel sleeps;
// grokScriptedAnswer finds the sender's answer to SCRIPT:ask.
var (
	grokScriptedAnswerRef = regexp.MustCompile(`-task (\S+) --`)
	grokScriptedSleep     = regexp.MustCompile(`SLEEP:([0-9.]+[0-9])`)
	grokScriptedAnswer    = regexp.MustCompile(`ANSWER:(\w+)`)
)

func scriptedGrokModel(t *testing.T) *grokScriptedModel {
	m := &grokScriptedModel{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model      string          `json:"model"`
			ToolChoice json.RawMessage `json:"tool_choice"`
			Tools      []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		shell := false
		for _, tool := range req.Tools {
			shell = shell || tool.Function.Name == "run_terminal_command"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !shell || strings.Contains(string(req.ToolChoice), "session_title") {
			grokScriptedStream(w, req.Model, map[string]any{"content": "Scripted turn"}, "stop")
			return
		}
		text := string(body)
		last := req.Messages[len(req.Messages)-1]
		cli := ""
		if found := grokScriptedCLI.FindStringSubmatch(text); found != nil {
			cli = found[1]
		}
		call := func(run string) {
			args, _ := json.Marshal(map[string]string{"command": run, "description": "Run the scripted command"})
			grokScriptedStream(w, req.Model, map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": fmt.Sprintf("call_%d", len(req.Messages)), "type": "function",
				"function": map[string]any{"name": "run_terminal_command", "arguments": string(args)},
			}}}, "tool_calls")
		}
		answer := func(status, text string) {
			b, _ := json.Marshal(map[string]string{"status": status, "text": text})
			grokScriptedStream(w, req.Model, map[string]any{"content": string(b)}, "stop")
		}
		if last.Role == "tool" {
			var output string
			if json.Unmarshal(last.Content, &output) != nil {
				output = string(last.Content)
			}
			t.Logf("scripted model: the command printed %q", output)
			// SCRIPT:relay answers the question helper asks; SCRIPT:cancel
			// waits for the task it sent.
			if found := grokScriptedAnswerRef.FindStringSubmatch(output); found != nil && strings.Contains(text, "SCRIPT:relay") {
				call(cli + " task send -timeout 1m -task " + found[1] + ` -- "blue"`)
				return
			}
			tools := 0
			for _, msg := range req.Messages {
				if msg.Role == "tool" {
					tools++
				}
			}
			if found := grokScriptedSleep.FindStringSubmatch(text); found != nil && strings.Contains(text, "SCRIPT:cancel") && tools == 1 {
				call("sleep " + found[1])
				return
			}
			var answer map[string]string
			switch {
			case strings.Contains(text, "SCRIPT:refused"), strings.Contains(text, "SCRIPT:owner"):
				m.mu.Lock()
				m.refused = true
				m.mu.Unlock()
				answer = map[string]string{"status": "done", "text": "ran"}
			case strings.Contains(text, "SCRIPT:mesh"), strings.Contains(text, "SCRIPT:relay"), strings.Contains(text, "SCRIPT:cancel"), strings.Contains(text, "SCRIPT:card"):
				answer = map[string]string{"status": "done", "text": strings.TrimSpace(output)}
			case strings.Contains(text, "SCRIPT:send"):
				answer = map[string]string{"status": "needs_input", "text": "The command printed: " + strings.Join(strings.Fields(output), " ")}
			case strings.Contains(output, "helper"):
				answer = map[string]string{"status": "done", "text": "helper"}
			default:
				answer = map[string]string{"status": "done", "text": "no helper in " + output}
			}
			b, _ := json.Marshal(answer)
			grokScriptedStream(w, req.Model, map[string]any{"content": string(b)}, "stop")
			return
		}
		// SCRIPT:ask asks the sender a question, and answers once a later
		// turn of the same session brings the answer.
		if strings.Contains(text, "SCRIPT:ask") {
			if found := grokScriptedAnswer.FindStringSubmatch(text); found != nil {
				answer("done", "resumed: "+found[1])
			} else {
				answer("needs_input", "Which colour?")
			}
			return
		}
		var run string
		switch {
		case cli == "":
			http.Error(w, "the prompt names no network command", http.StatusBadRequest)
			return
		case strings.Contains(text, "SCRIPT:refused"):
			// The same program by another path, which the allow rule
			// does not name. (grok runs commands it takes as harmless,
			// such as ls or sleep, whatever the rules.)
			run = "/" + cli + " network agent list -json"
		case strings.Contains(text, "SCRIPT:owner"):
			// agentiscale's own path, but a command that acts with the
			// node owner's credential, which no allow rule names.
			run = cli + " network tool find"
		case strings.Contains(text, "SCRIPT:send"), strings.Contains(text, "SCRIPT:mesh"):
			run = cli + ` task send -timeout 1m helper "say hello"`
		case strings.Contains(text, "SCRIPT:card"):
			run = cli + " network agent card helper"
		case strings.Contains(text, "SCRIPT:relay"):
			run = cli + ` task send -timeout 1m helper "STUB-ASK"`
		case strings.Contains(text, "SCRIPT:cancel"):
			run = cli + ` task send -no-wait helper "STUB-HANG"`
		default:
			run = cli + " network agent list -json"
		}
		call(run)
	}))
	t.Cleanup(srv.Close)
	m.url = srv.URL + "/v1"
	return m
}

// grokScriptedStream writes one streamed chat completion: delta, then the
// finish reason, then usage.
func grokScriptedStream(w http.ResponseWriter, model string, delta map[string]any, finish string) {
	delta["role"] = "assistant"
	chunk := func(v map[string]any) {
		v["id"], v["object"], v["created"], v["model"] = "scripted", "chat.completion.chunk", time.Now().Unix(), model
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	chunk(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}})
	chunk(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}})
	chunk(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}
