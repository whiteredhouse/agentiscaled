package node

import (
	"bytes"
	"context"
	"log"
	"os"
	"strings"
	"testing"
)

// An acp agent's model is set in every session it runs a task in: a new
// one, and one a new process loads for an answer, which may not restore
// it; the process that asked keeps it.
func TestACPRuntimeModel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		reload bool
	}{{"kept", false}, {"loaded", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newFakeACP(t, ownerPolicy, "-load", "-status", "-models", "fast,smart")
			r.setModel("smart")
			var stderr strings.Builder
			r.stderr = func(s string) { stderr.WriteString(s) }
			dir := t.TempDir()
			res, err := r.Run(context.Background(), dir, taskRequest{Text: "do it"})
			if err != nil || !strings.Contains(res.Text, "model=smart ") {
				t.Fatalf("new session: %q, %v", res.Text, err)
			}
			q, err := r.Run(context.Background(), dir, taskRequest{Text: "ASK-ME", Task: "task-1"})
			if err != nil || !q.Question {
				t.Fatalf("question: %+v, %v", q, err)
			}
			if tc.reload {
				r.release("task-1")
			}
			a, err := r.Run(context.Background(), dir, taskRequest{Text: "blue", Task: "task-1", Session: q.Session})
			if err != nil || !strings.Contains(a.Text, "model=smart ") {
				t.Fatalf("answer: %q, %v", a.Text, err)
			}
			// A new process starts with the first model, so the answer's
			// shows that the loaded session was set too. The stderr of
			// the first task and of the answering process is reported (a
			// released process's is not): the kept process was set once.
			if got := strings.Count(stderr.String(), "set model=smart"); got != 2 {
				t.Errorf("the model was set %d times, want 2:\n%s", got, stderr.String())
			}
		})
	}
}

// A model the agent already runs with is not set again.
func TestACPRuntimeModelAlreadyCurrent(t *testing.T) {
	t.Parallel()
	r := newFakeACP(t, ownerPolicy, "-status", "-models", "fast,smart")
	r.setModel("fast")
	var stderr strings.Builder
	r.stderr = func(s string) { stderr.WriteString(s) }
	res, err := r.Run(context.Background(), t.TempDir(), taskRequest{Text: "do it"})
	if err != nil || !strings.Contains(res.Text, "model=fast ") {
		t.Fatalf("%q, %v", res.Text, err)
	}
	if strings.Contains(stderr.String(), "set model=") {
		t.Errorf("the current model was set again:\n%s", stderr.String())
	}
}

// An agent that lists no options is asked for the option model, which
// opencode and Grok Build take without listing it.
func TestACPRuntimeModelWithoutOptions(t *testing.T) {
	t.Parallel()
	r := newFakeACP(t, ownerPolicy, "-status", "-blind-model")
	r.setModel("grok-code")
	res, err := r.Run(context.Background(), t.TempDir(), taskRequest{Text: "do it"})
	if err != nil || !strings.Contains(res.Text, "model=grok-code ") {
		t.Fatalf("%q, %v", res.Text, err)
	}
}

// A turn fails, before its prompt, rather than run with another model
// than the owner chose. The caller learns no more than that; the node's
// log says why.
func TestACPRuntimeModelRefused(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for _, tc := range []struct {
		name, model, log string
		flags            []string
	}{
		{"not offered", "huge", "it does not offer the model huge; it offers fast, smart", []string{"-models", "fast,smart"}},
		{"no model option", "fast", "its session lists no model option", []string{"-models", "fast,smart", "-model-option", "effort"}},
		{"refused by the agent", "fast", "session/set_config_option: agent error -32602", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			r := newFakeACP(t, ownerPolicy, append([]string{"-status"}, tc.flags...)...)
			r.setModel(tc.model)
			prompted := false
			r.prompted = func(*acpSession, bool) { prompted = true }
			_, err := r.Run(context.Background(), t.TempDir(), taskRequest{Text: "do it"})
			if err == nil {
				t.Fatal("the turn ran")
			}
			if prompted {
				t.Error("the prompt went out")
			}
			if strings.Contains(err.Error(), "fast, smart") {
				t.Errorf("the caller's error %q lists the agent's models", err)
			}
			if !strings.Contains(logs.String(), tc.log) {
				t.Errorf("log %q lacks %q", logs.String(), tc.log)
			}
		})
	}
}

func TestACPModelOption(t *testing.T) {
	t.Parallel()
	options := []acpConfigOption{
		{ID: "model", Type: "select"},
		{ID: "llm", Category: "model", Type: "select", Options: []acpConfigValue{{Value: "a"}, {Options: []acpConfigValue{{Value: "b"}, {Value: "c"}}}}},
	}
	o := acpModelOption(options)
	if o == nil || o.ID != "llm" {
		t.Fatalf("the option of category model was not chosen over the one named model: %+v", o)
	}
	if got := strings.Join(o.values(), ","); got != "a,b,c" {
		t.Errorf("values %q", got)
	}
	if o := acpModelOption(options[:1]); o == nil || o.ID != "model" {
		t.Errorf("the option named model was not chosen: %+v", o)
	}
	if o := acpModelOption([]acpConfigOption{{ID: "model", Category: "model", Type: "boolean"}}); o != nil {
		t.Errorf("a boolean option was chosen: %+v", o)
	}
}

func TestCheckModelOption(t *testing.T) {
	t.Parallel()
	options := []acpConfigOption{{ID: "model", Category: "model", CurrentValue: []byte(`"fast"`), Options: []acpConfigValue{{Value: "fast"}, {Value: "smart"}}}}
	for _, tc := range []struct {
		options      []acpConfigOption
		model, want  string
		detailPrefix string
	}{
		{options, "", "INFO", "option model, current fast, offers fast, smart"},
		{options, "smart", "PASS", "the turns run with smart"},
		{options, "huge", "FAIL", "model does not offer huge"},
		{nil, "", "INFO", "session/new lists no configuration options"},
		{[]acpConfigOption{}, "x", "FAIL", "no model option"},
	} {
		result, detail := checkModelOption(tc.options, tc.model)
		if result != tc.want || !strings.HasPrefix(detail, tc.detailPrefix) {
			t.Errorf("%v %q: %s %q, want %s %q…", tc.options != nil, tc.model, result, detail, tc.want, tc.detailPrefix)
		}
	}
}

// -model wins over a definition's model on the runtimes that take one.
func TestRunModel(t *testing.T) {
	t.Parallel()
	d := &agentDefinition{WrittenFor: "claude", Model: "sonnet"}
	for _, tc := range []struct {
		model, rt, want string
		def             *agentDefinition
	}{
		{"", "claude", "sonnet", d}, {"opus", "claude", "opus", d},
		{"", "acp", "", d}, {"grok-4", "acp", "grok-4", d}, {"x", "codex", "x", nil},
	} {
		if got := runModel(tc.model, tc.def, tc.rt); got != tc.want {
			t.Errorf("runModel(%q, %s): %q, want %q", tc.model, tc.rt, got, tc.want)
		}
	}
	if err := checkModel("agy", "x"); err == nil {
		t.Error("agy took a model")
	}
	if err := checkModel("claude", "son net"); err == nil {
		t.Error("an invalid model was taken")
	}
	for _, rt := range []string{"acp", "claude", "codex", "opencode"} {
		if err := checkModel(rt, "x"); err != nil {
			t.Errorf("%s: %v", rt, err)
		}
	}
}
