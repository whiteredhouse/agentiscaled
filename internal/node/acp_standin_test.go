package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/checkprompt"
)

// anthropicStandIn stands in for the Anthropic Messages API, so that an
// ACP agent built on Claude Code (such as claude-agent-acp) can run
// TestACPRealAgent with no key. It answers runtime check's prompts
// (checkprompt) as a model that follows them would: a word for Done, a
// question for Question, both words once the answer comes, and a slow,
// endless count for Long. Anything else, such as a title request, gets
// "ok". Each request for Long sends its context to longs (when set) once
// its count starts, so a test can see the agent's request end when the task
// is cancelled.
type anthropicStandIn struct {
	longs chan context.Context
}

func (m anthropicStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method != http.MethodPost:
		io.WriteString(w, `{"data":[]}`)
		return
	case strings.HasSuffix(r.URL.Path, "/count_tokens"):
		io.WriteString(w, `{"input_tokens":1}`)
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
		if m.Role != "user" {
			continue
		}
		last = anthropicText(m.Content)
		all += last
	}

	reply, slow := "ok", false
	switch {
	case strings.Contains(last, checkprompt.Answer) && strings.Contains(all, checkprompt.Question):
		reply = `{"status":"done","text":"lantern, blue"}`
	case strings.Contains(last, checkprompt.Question):
		reply = `{"status":"needs_input","text":"Which color do you like?"}`
	case strings.Contains(last, checkprompt.Long):
		slow = true
	case strings.Contains(last, checkprompt.Done):
		reply = "ready"
	}

	message := map[string]any{"id": "msg_standin", "type": "message", "role": "assistant", "model": "stand-in",
		"content": []any{}, "stop_reason": nil, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}
	if !req.Stream && !slow {
		message["content"] = []any{map[string]any{"type": "text", "text": reply}}
		message["stop_reason"] = "end_turn"
		json.NewEncoder(w).Encode(message)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	event := func(kind string, data map[string]any) {
		data["type"] = kind
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	text := func(s string) {
		event("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": s}})
	}
	event("message_start", map[string]any{"message": message})
	event("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
	if slow {
		if m.longs != nil {
			select {
			case m.longs <- r.Context():
			default:
			}
		}
		// Count until the agent is cancelled and hangs up, or for long
		// enough that a test fails if it is not.
		for n := 1; n <= 3000; n++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			text(fmt.Sprintf("%d\n", n))
		}
	} else {
		text(reply)
	}
	event("content_block_stop", map[string]any{"index": 0})
	event("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "end_turn"}, "usage": map[string]any{"output_tokens": 1}})
	event("message_stop", map[string]any{})
}

// anthropicText is the text of a Messages API message's content: a
// string, or the text blocks of a list.
func anthropicText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type, Text string
	}
	_ = json.Unmarshal(content, &blocks)
	var b strings.Builder
	for _, block := range blocks {
		if block.Type == "text" {
			b.WriteString(block.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// The stand-in answers each of runtime check's prompts as TestACPRealAgent
// needs, streamed or not.
func TestAnthropicStandIn(t *testing.T) {
	t.Parallel()
	longs := make(chan context.Context, 1)
	ms := httptest.NewServer(anthropicStandIn{longs: longs})
	defer ms.Close()
	ask := func(stream bool, texts ...string) string {
		t.Helper()
		var messages []map[string]any
		for i, text := range texts {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			messages = append(messages, map[string]any{"role": role, "content": []map[string]any{{"type": "text", "text": "<request>\n" + text + "\n</request>"}}})
		}
		body, _ := json.Marshal(map[string]any{"stream": stream, "messages": messages})
		resp, err := http.Post(ms.URL+"/v1/messages", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	for _, tc := range []struct {
		texts []string
		want  string
	}{
		{[]string{checkprompt.Done}, "ready"},
		{[]string{checkprompt.Question}, `needs_input`},
		{[]string{checkprompt.Question, "Which color?", checkprompt.Answer}, `lantern, blue`},
		{[]string{"Write a title"}, `"ok"`},
	} {
		for _, stream := range []bool{false, true} {
			if got := ask(stream, tc.texts...); !strings.Contains(got, tc.want) {
				t.Errorf("stream=%v %q: %s, want %q", stream, tc.texts, got, tc.want)
			}
		}
	}
	// Long counts until the agent hangs up.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"stream": true, "messages": []map[string]any{{"role": "user", "content": checkprompt.Long}}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ms.URL+"/v1/messages", bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), `"text":"1\n"`) || strings.Contains(string(b), "message_stop") {
		t.Errorf("Long: %s", b)
	}
	// It said when the count started, and its request ended with the
	// client's.
	select {
	case request := <-longs:
		select {
		case <-request.Done():
		case <-time.After(5 * time.Second):
			t.Error("Long's request went on after the client hung up")
		}
	default:
		t.Error("Long did not say its count started")
	}
}
