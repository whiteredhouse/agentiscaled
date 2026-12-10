package node

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// claudeResultWithUsage is a result event as Claude Code 2.1 prints it,
// cut to the fields the node reads and a few it does not.
const claudeResultWithUsage = `{"type":"result","subtype":"success","is_error":false,"duration_ms":5120,"num_turns":3,"result":"","structured_output":{"status":"done","text":"No findings"},"total_cost_usd":0.3125,` +
	`"usage":{"input_tokens":12,"cache_creation_input_tokens":2000,"cache_read_input_tokens":40000,"output_tokens":1800,"output_tokens_details":{"thinking_tokens":600},"server_tool_use":{"web_search_requests":0},"service_tier":"standard"},` +
	`"modelUsage":{"claude-opus-5-5":{"inputTokens":12,"outputTokens":1800,"cacheReadInputTokens":40000,"cacheCreationInputTokens":2000,"webSearchRequests":0,"costUSD":0.3,"contextWindow":200000},` +
	`"claude-haiku-5-5":{"inputTokens":500,"outputTokens":40,"cacheReadInputTokens":0,"cacheCreationInputTokens":0,"costUSD":0.0125}}}`

func TestClaudeRuntimeReportsTokens(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, _ := fakeClaude(t, dir, fakeOutput{Out: claudeResultWithUsage})
	out, err := (&claudeRuntime{command: command, policy: agentPolicy{OwnerConfig: true}}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review"})
	if err != nil || out.Text != "No findings" {
		t.Fatalf("run: %+v %v", out, err)
	}
	want := &turnUsage{Input: 42512, Output: 1840, CacheRead: 40000, CacheWrite: 2000, Reasoning: 600,
		Models: []string{"claude-haiku-5-5", "claude-opus-5-5"}}
	got := out.Usage
	if got == nil || got.CostUSD == nil || *got.CostUSD != 0.3125 {
		t.Fatalf("usage: %+v", got)
	}
	got.CostUSD = nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("usage: %+v, want %+v", got, want)
	}
}

// A run that failed after it used tokens reports them with its error.
func TestClaudeRuntimeReportsTokensOfAFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, _ := fakeClaude(t, dir, fakeOutput{Out: `{"type":"result","is_error":true,"result":"overloaded","total_cost_usd":0.01,"usage":{"input_tokens":30,"output_tokens":4}}`})
	out, err := (&claudeRuntime{command: command, policy: agentPolicy{OwnerConfig: true}}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review"})
	if err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("err: %v", err)
	}
	if u := out.Usage; u == nil || u.Input != 30 || u.Output != 4 || u.CostUSD == nil || u.Models != nil {
		t.Fatalf("usage: %+v", u)
	}
}

func TestClaudeUsageWithoutCounts(t *testing.T) {
	if u := claudeUsage([]byte(`{"type":"result","result":"ok"}`)); u != nil {
		t.Fatalf("usage of a result without counts: %+v", u)
	}
}

func TestCodexRuntimeReportsTokens(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	events := codexThreadStarted + "\n" + `{"type":"turn.started"}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":24763,"cached_input_tokens":24448,"cache_write_input_tokens":0,"output_tokens":122,"reasoning_output_tokens":64}}`
	codex, _ := fakeCodex(t, dir, fakeOutput{Out: events, Final: "No findings"})
	out, err := (&codexRuntime{command: codex, home: filepath.Join(dir, "agent-codex")}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review"})
	if err != nil || out.Text != "No findings" {
		t.Fatalf("run: %+v %v", out, err)
	}
	want := &turnUsage{Input: 24763, Output: 122, CacheRead: 24448, Reasoning: 64, Total: true}
	if !reflect.DeepEqual(out.Usage, want) {
		t.Fatalf("usage: %+v, want %+v", out.Usage, want)
	}
}

// An older Codex leaves out the counts it did not have yet.
func TestCodexUsageOfAnOlderCodex(t *testing.T) {
	u := codexUsage([]byte(`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":7}}`))
	if !reflect.DeepEqual(u, &turnUsage{Input: 100, Output: 7, CacheRead: 20, Total: true}) {
		t.Fatalf("usage: %+v", u)
	}
	if u := codexUsage([]byte(`{"type":"turn.failed","error":{"message":"x"}}`)); u != nil {
		t.Fatalf("usage of a failed turn: %+v", u)
	}
}

func TestAgyRuntimeReportsTokens(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, _ := fakeAgy(t, dir, fakeOutput{Out: agyTurn(`{"event":"result","result":{"status":"SUCCESS","response":"done","duration_seconds":4.2,"num_turns":2,` +
		`"usage":{"input_tokens":9000,"output_tokens":300,"thinking_tokens":120,"cache_read_tokens":4000,"total_tokens":9420}}}`)})
	out, err := (&agyRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (&turnUsage{Input: 13000, Output: 420, CacheRead: 4000, Reasoning: 120}); !reflect.DeepEqual(out.Usage, want) {
		t.Fatalf("usage: %+v, want %+v", out.Usage, want)
	}
}

// agy's documented results: input leaves out cache reads, and output
// holds thinking (total_tokens is input and output).
func TestAgyUsageOfTheDocumentedResults(t *testing.T) {
	for result, want := range map[string]turnUsage{
		`{"usage":{"input_tokens":10415,"output_tokens":657,"thinking_tokens":616,"cache_read_tokens":8113,"total_tokens":11072}}`: {Input: 18528, Output: 657, CacheRead: 8113, Reasoning: 616},
		`{"usage":{"input_tokens":30662,"output_tokens":8,"thinking_tokens":0,"cache_read_tokens":30214,"total_tokens":30670}}`:    {Input: 60876, Output: 8, CacheRead: 30214},
	} {
		if u := agyUsage([]byte(result)); u == nil || !reflect.DeepEqual(*u, want) {
			t.Errorf("%s: got %+v, want %+v", result, u, want)
		}
	}
}

// agy's output counts thinking apart from output, unless its total says
// output holds it already.
func TestAgyUsageCountsThinkingOnce(t *testing.T) {
	u := agyUsage([]byte(`{"usage":{"input_tokens":10,"output_tokens":8,"thinking_tokens":3,"total_tokens":18}}`))
	if u == nil || u.Output != 8 || u.Reasoning != 3 {
		t.Fatalf("usage: %+v", u)
	}
	if u := agyUsage([]byte(`{"status":"SUCCESS"}`)); u != nil {
		t.Fatalf("usage of a result without counts: %+v", u)
	}
}
