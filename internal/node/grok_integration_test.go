package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestGrokCallsTheNetwork runs the real Grok Build CLI, given by
// AGENTISCALE_TEST_GROK, with a real model: signed in as the owner's own grok
// is (with AGENTISCALE_TEST_GROK_SIGNED_IN=1), or a hosted one (below). It
// gives grok a turn's
// network in front of the stand-in node (fakeNodeNetworkServer), which
// knows the agents caller (the turn's own) and helper, and refuses tasks.
// grok must run this repository's agentiscaled, built for the test, by the
// path the prompt names, with no approval prompt, and its commands must
// reach the node with the turn's token. grok runs with
// --permission-mode default, so that only the node's allow rule lets the
// command run, whatever the owner's grok settings allow. Each run leaves
// grok sessions in the owner's grok data and uses their quota.
//
//	AGENTISCALE_TEST_GROK_SIGNED_IN=1 AGENTISCALE_TEST_GROK=$(command -v grok) go test ./internal/node -run TestGrokCallsTheNetwork -v -timeout 20m
//
// With AGENTISCALE_TEST_GROK_MODEL_URL, grok runs with a GROK_HOME of the
// test's own instead, whose one model is AGENTISCALE_TEST_GROK_MODEL at
// that OpenAI-compatible endpoint (grok's api_backend
// AGENTISCALE_TEST_GROK_MODEL_API, else chat_completions), with the key in the
// variable AGENTISCALE_TEST_GROK_MODEL_KEY_ENV names: no grok sign-in, and
// nothing left in the owner's grok data. Its runs get a HOME of their own
// and grok's shell tool alone, which keeps each request near 3k tokens,
// under free tiers' per-minute limits. A run that meets the model's daily
// limit is skipped, or fails with AGENTISCALE_TEST_GROK_NO_SKIP=1. For
// example, Groq, as the Grok workflow runs it:
//
//	AGENTISCALE_TEST_GROK_MODEL_URL=https://api.groq.com/openai/v1 \
//	AGENTISCALE_TEST_GROK_MODEL=openai/gpt-oss-20b \
//	AGENTISCALE_TEST_GROK_MODEL_KEY_ENV=GROQ_API_KEY \
//	AGENTISCALE_TEST_GROK=$(command -v grok) go test ./internal/node -run TestGrokCallsTheNetwork -v -timeout 20m
func TestGrokCallsTheNetwork(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_GROK")
	if command == "" || os.Getenv("AGENTISCALE_TEST_GROK_MODEL_URL") == "" && os.Getenv("AGENTISCALE_TEST_GROK_SIGNED_IN") != "1" {
		t.Skip("set AGENTISCALE_TEST_GROK to a Grok Build CLI and AGENTISCALE_TEST_GROK_MODEL_URL (or AGENTISCALE_TEST_GROK_SIGNED_IN=1) to run")
	}
	cli := filepath.Join(t.TempDir(), "agentiscaled")
	if out, err := exec.Command("go", "build", "-o", cli, "../../cmd/agentiscaled").CombinedOutput(); err != nil {
		t.Fatalf("build agentiscaled: %v\n%s", err, out)
	}
	rt, err := newGrokRuntime(context.Background(), command, t.TempDir(), agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true}, true, grokTestModel(t))
	if err != nil {
		t.Fatal(err)
	}
	grok := rt.(*grokRuntime)
	grok.cli = cli
	grok.extra = []string{"--permission-mode", "default"}
	if os.Getenv("AGENTISCALE_TEST_GROK_MODEL_URL") != "" {
		// Keep each request small enough for a free tier's per-minute
		// token limit: the shell tool alone (grok's id run_terminal_cmd)
		// and, with HOME (grokTestModel), none of the owner's skills,
		// plugins or MCP servers.
		grok.extra = append(grok.extra, "--tools", "run_terminal_cmd")
	}

	run := func(t *testing.T, text string) (turnResult, string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		network, calls := fakeNodeNetworkServer(t)
		access, closeGrant := network.open("turn-token", "caller", network.sentBy("t-grok"), time.Now().Add(5*time.Minute))
		defer closeGrant()
		var steps []string
		out, err := grok.Run(ctx, t.TempDir(), taskRequest{Sender: testSender, Network: access, Text: text,
			Progress: func(s string) { steps = append(steps, s) }})
		t.Logf("steps %q, answer %+v, error %v", steps, out, err)
		if err != nil && grokModelSpent.Load() {
			const spent = "the test's model refused for the rest of its daily limit"
			if os.Getenv("AGENTISCALE_TEST_GROK_NO_SKIP") == "1" {
				t.Fatal(spent)
			}
			t.Skip(spent)
		}
		return out, calls(), err
	}

	t.Run("list", func(t *testing.T) {
		out, calls, err := run(t, "List the agents of your network with the agentiscaled command you were given, and answer with the names of the agents it lists, and nothing else.")
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out.Text) != "helper" {
			t.Errorf("answer %q is not the helper's name alone", out.Text)
		}
		if !strings.Contains(calls, "GET /info Bearer turn-token") {
			t.Errorf("the node got %q", calls)
		}
	})

	t.Run("send", func(t *testing.T) {
		// The stand-in refuses the task; what counts is that it got it
		// with the turn's token.
		_, calls, _ := run(t, "Send the agent helper the task \"say hello\" with the agentiscaled command you were given, and answer with what the command printed, in one line.")
		if !strings.Contains(calls, "POST /a2a/"+testSender+"/helper Bearer turn-token") {
			t.Errorf("the node got %q", calls)
		}
	})
}

// grokTestModel is the agent's own GROK_HOME for TestGrokCallsTheNetwork:
// none (the owner's), or, with AGENTISCALE_TEST_GROK_MODEL_URL, one of the
// test's own that names that endpoint's model as grok's only one.
func grokTestModel(t *testing.T) ownerSettings {
	url := os.Getenv("AGENTISCALE_TEST_GROK_MODEL_URL")
	if url == "" {
		return nil
	}
	model, keyEnv := os.Getenv("AGENTISCALE_TEST_GROK_MODEL"), os.Getenv("AGENTISCALE_TEST_GROK_MODEL_KEY_ENV")
	if model == "" || keyEnv == "" || os.Getenv(keyEnv) == "" {
		t.Fatal("AGENTISCALE_TEST_GROK_MODEL_URL needs AGENTISCALE_TEST_GROK_MODEL and AGENTISCALE_TEST_GROK_MODEL_KEY_ENV, naming a variable that holds the key")
	}
	api := os.Getenv("AGENTISCALE_TEST_GROK_MODEL_API")
	if api == "" {
		api = "chat_completions"
	}
	// grok's requests go through strictModel, which takes out what grok
	// adds that a strict provider refuses.
	url = strictModel(t, url, model)
	return grokModelHome(t, model, url, "env_key = "+strconv.Quote(keyEnv), api)
}

// grokModelHome is a GROK_HOME whose one model is model at the
// OpenAI-compatible endpoint url, with key (a TOML line: env_key or
// api_key) and grok's api_backend api, and a HOME of its own too: grok also
// finds skills, plugins and MCP servers under the owner's home, outside
// GROK_HOME. The tests' commands go by absolute path.
func grokModelHome(t *testing.T, model, url, key, api string) ownerSettings {
	home := t.TempDir()
	config := fmt.Sprintf(`[models]
default = "test"

[model.test]
model = %s
base_url = %s
%s
api_backend = %s
`, strconv.Quote(model), strconv.Quote(url), key, strconv.Quote(api))
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return ownerSettings{"GROK_HOME": home, "HOME": t.TempDir()}
}

// strictModel serves, for the test's grok, the OpenAI-compatible endpoint
// base, forwarding each request there without what grok adds that a
// strict provider (Groq) refuses: model_id in each message (chat
// completions), include (responses), and a model other than model, which
// grok's own side requests (a session title) name. It waits out the
// provider's rate limits (waitOutRateLimits), which a free tier's per-minute
// token limit reaches within one turn.
func strictModel(t *testing.T, base, model string) string {
	upstream, err := neturl.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     waitOutRateLimits{t, http.DefaultTransport},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstream)
			if r.In.Body == nil || r.In.Method != http.MethodPost {
				return
			}
			body, err := io.ReadAll(r.In.Body)
			if err != nil {
				return
			}
			var req map[string]any
			if json.Unmarshal(body, &req) == nil {
				delete(req, "include")
				if _, ok := req["model"]; ok {
					req["model"] = model
				}
				for _, key := range []string{"messages", "input"} {
					items, _ := req[key].([]any)
					for _, item := range items {
						if m, ok := item.(map[string]any); ok {
							delete(m, "model_id")
						}
					}
				}
				if b, err := json.Marshal(req); err == nil {
					body = b
				}
			}
			r.Out.Body = io.NopCloser(bytes.NewReader(body))
			r.Out.ContentLength = int64(len(body))
			r.Out.Header.Set("Content-Length", strconv.Itoa(len(body)))
		},
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv.URL
}

// grokModelSpent is whether the test's model refused for the rest of a
// daily limit (waitOutRateLimits): a run that ends so is skipped, not
// failed, so that a used-up free tier does not fail a scheduled check.
var grokModelSpent atomic.Bool

// waitOutRateLimits sends a request again, after the time its answer asks
// for (Retry-After, else 10s), while the provider answers 429, for at most
// two minutes in all: a longer wait (a daily limit) is passed on to grok.
// It logs each request it forwards.
type waitOutRateLimits struct {
	t    *testing.T
	next http.RoundTripper
}

func (w waitOutRateLimits) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		req.Body.Close()
	}
	var sent struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &sent)
	give := time.Now().Add(2 * time.Minute)
	for {
		try := req.Clone(req.Context())
		try.Body = io.NopCloser(bytes.NewReader(body))
		resp, err := w.next.RoundTrip(try)
		if err != nil {
			w.t.Logf("model: %s %s (%s, %d bytes): %v", req.Method, req.URL.Path, sent.Model, len(body), err)
			return resp, err
		}
		w.t.Logf("model: %s %s (%s, %d bytes): %s, retry-after %q", req.Method, req.URL.Path, sent.Model, len(body), resp.Status, resp.Header.Get("Retry-After"))
		if resp.StatusCode != http.StatusTooManyRequests {
			if resp.StatusCode == http.StatusOK && req.Method == http.MethodPost {
				resp.Body = &streamSummary{t: w.t, ReadCloser: answerNotJSONTool(w.t, resp.Body)}
			}
			return resp, nil
		}
		refusal, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(refusal))
		w.t.Logf("model: refused: %s", refusal)
		wait := 10 * time.Second
		if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil && s >= 0 {
			wait = time.Duration(s*float64(time.Second)) + 500*time.Millisecond
		}
		if time.Now().Add(wait).After(give) {
			if bytes.Contains(refusal, []byte("per day")) {
				grokModelSpent.Store(true)
			}
			return resp, nil
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(wait):
		}
	}
}

// answerNotJSONTool mends a gpt-oss quirk on Groq: asked for an answer
// that is a JSON object, the model may address it to a tool named "json",
// which Groq refuses mid-stream with tool_use_failed, so grok asks again,
// over and over. It reads the whole stream and, when it ends in that
// refusal, sends grok the refused JSON as the answer's text instead.
func answerNotJSONTool(t *testing.T, body io.ReadCloser) io.ReadCloser {
	all, err := io.ReadAll(body)
	body.Close()
	keep := io.NopCloser(bytes.NewReader(all))
	if err != nil {
		return io.NopCloser(io.MultiReader(bytes.NewReader(all), errReader{err}))
	}
	for _, line := range strings.Split(string(all), "\n") {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
		if !ok {
			continue
		}
		var refused struct {
			Error struct {
				Code             string `json:"code"`
				FailedGeneration string `json:"failed_generation"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(data)), &refused) != nil || refused.Error.Code != "tool_use_failed" {
			continue
		}
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal([]byte(refused.Error.FailedGeneration), &call) != nil || !strings.EqualFold(call.Name, "json") || len(call.Arguments) == 0 {
			return keep
		}
		text := string(call.Arguments)
		var quoted string
		if json.Unmarshal(call.Arguments, &quoted) == nil {
			text = quoted
		}
		chunk := func(delta map[string]any, finish any) string {
			b, _ := json.Marshal(map[string]any{
				"id": "mended", "object": "chat.completion.chunk",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			})
			return "data: " + string(b) + "\n\n"
		}
		t.Logf("model: answered through a %q tool call; passing it on as text", call.Name)
		mended := chunk(map[string]any{"role": "assistant", "content": text}, nil) +
			chunk(map[string]any{}, "stop") + "data: [DONE]\n\n"
		return io.NopCloser(strings.NewReader(mended))
	}
	return keep
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// streamSummary logs, when grok closes it, what a streamed chat
// completion answered: its text, the length of its reasoning, the tools it
// called and why it finished.
type streamSummary struct {
	io.ReadCloser
	t    *testing.T
	seen bytes.Buffer
	once bool
}

func (s *streamSummary) Read(p []byte) (int, error) {
	n, err := s.ReadCloser.Read(p)
	s.seen.Write(p[:n])
	return n, err
}

func (s *streamSummary) Close() error {
	if !s.once {
		s.once = true
		var text, tools, finish, other strings.Builder
		reasoning := 0
		for _, line := range strings.Split(s.seen.String(), "\n") {
			data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
			if !ok {
				continue
			}
			if e := strings.TrimSpace(data); !strings.Contains(e, `"choices"`) && e != "[DONE]" {
				other.WriteString(e + "\n")
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content   string `json:"content"`
						Reasoning string `json:"reasoning"`
						ToolCalls []struct {
							Function struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
					FinishReason string `json:"finish_reason"`
				} `json:"choices"`
			}
			if json.Unmarshal([]byte(strings.TrimSpace(data)), &chunk) != nil {
				continue
			}
			for _, c := range chunk.Choices {
				text.WriteString(c.Delta.Content)
				reasoning += len(c.Delta.Reasoning)
				for _, call := range c.Delta.ToolCalls {
					tools.WriteString(call.Function.Name + call.Function.Arguments)
				}
				finish.WriteString(c.FinishReason)
			}
		}
		s.t.Logf("model: answered text %q, reasoning %d bytes, tool calls %q, finish %q (%d bytes)", text.String(), reasoning, tools.String(), finish.String(), s.seen.Len())
		if other.Len() > 0 {
			s.t.Logf("model: stream also sent: %s", other.String())
		}
		if finish.Len() == 0 {
			tail := s.seen.String()
			if len(tail) > 1500 {
				tail = tail[len(tail)-1500:]
			}
			s.t.Logf("model: stream ended without a finish reason; last bytes: %q", tail)
		}
	}
	return s.ReadCloser.Close()
}
