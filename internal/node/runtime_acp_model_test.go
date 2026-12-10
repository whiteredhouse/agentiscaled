package node

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// An acp agent's model is set in every session it runs a task in: a new
// one, and one a new process loads for an answer, which may not restore
// it; the process that asked keeps it (RT-CFG-4).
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

// An acp agent runs with any model it offers, as it lists it, such as
// Grok Build's review[effort=fast], _review or "review model".
func TestACPRuntimeModelOffered(t *testing.T) {
	t.Parallel()
	for _, model := range []string{"review[effort=fast]", "_review", "review model"} {
		r := newFakeACP(t, ownerPolicy, "-status", "-models", "fast,review[effort=fast],_review,review+model")
		r.setModel(model)
		res, err := r.Run(context.Background(), t.TempDir(), taskRequest{Text: "do it"})
		if err != nil || !strings.Contains(res.Text, "model="+model+" ") {
			t.Fatalf("%s: %q, %v", model, res.Text, err)
		}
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

// An agent that answers session/new with an empty list of options, as
// one that omits it, is asked for the option model.
func TestACPRuntimeModelWithEmptyOptions(t *testing.T) {
	t.Parallel()
	r := newFakeACP(t, ownerPolicy, "-status", "-blind-model", "-empty-options")
	r.setModel("grok-code")
	res, err := r.Run(context.Background(), t.TempDir(), taskRequest{Text: "do it"})
	if err != nil || !strings.Contains(res.Text, "model=grok-code ") {
		t.Fatalf("%q, %v", res.Text, err)
	}
}

// An agent that reports its options in a config_option_update during
// session/load and answers it with an empty result has its model set by
// the option it reported, whatever its ID, in the process that loads the
// session for the answer.
func TestACPRuntimeModelReportedDuringLoad(t *testing.T) {
	t.Parallel()
	r := newFakeACP(t, ownerPolicy, "-load", "-status", "-models", "fast,smart", "-model-option", "provider_model", "-model-category", "model", "-load-report")
	r.setModel("smart")
	dir := t.TempDir()
	q, err := r.Run(context.Background(), dir, taskRequest{Text: "ASK-ME", Task: "task-1"})
	if err != nil || !q.Question {
		t.Fatalf("question: %+v, %v", q, err)
	}
	r.release("task-1")
	a, err := r.Run(context.Background(), dir, taskRequest{Text: "blue", Task: "task-1", Session: q.Session})
	if err != nil || !strings.Contains(a.Text, "model=smart ") {
		t.Fatalf("answer in a new process: %q, %v", a.Text, err)
	}
}

// A config_option_update during session/load that shows the owner's model
// current does not count once the reply lists an explicit empty list: the
// reply is the latest state, so the node asks for the option model rather
// than trust the older report.
func TestACPRuntimeModelEmptyReplyAfterLoadReport(t *testing.T) {
	t.Parallel()
	r := newFakeACP(t, ownerPolicy, "-load", "-status", "-models", "smart,fast", "-load-report", "-empty-options")
	r.setModel("smart")
	dir := t.TempDir()
	q, err := r.Run(context.Background(), dir, taskRequest{Text: "ASK-ME", Task: "task-1"})
	if err != nil || !q.Question {
		t.Fatalf("question: %+v, %v", q, err)
	}
	r.release("task-1")
	var stderr strings.Builder
	r.stderr = func(s string) { stderr.WriteString(s) }
	a, err := r.Run(context.Background(), dir, taskRequest{Text: "blue", Task: "task-1", Session: q.Session})
	if err != nil || !strings.Contains(a.Text, "model=smart ") {
		t.Fatalf("answer in a new process: %q, %v", a.Text, err)
	}
	if !strings.Contains(stderr.String(), "set model=smart") {
		t.Errorf("the loading process was not asked for the model: the node trusted the report before the empty reply\n%s", stderr.String())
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
		{"not taken", "smart", `its answer to session/set_config_option shows the model "fast", not smart`, []string{"-models", "fast,smart", "-ignore-model"}},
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

// An agent may switch the model itself and say so (config_option_update),
// as one that falls back on rate limits does. A turn during which it
// switches fails; a switch between turns, in a kept process, has the node
// set the model again before the next prompt.
func TestACPRuntimeModelFallback(t *testing.T) {
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	t.Run("in turn", func(t *testing.T) {
		logs := &syncBuffer{}
		log.SetOutput(logs)
		r := newFakeACP(t, ownerPolicy, "-status", "-models", "fast,smart", "-fallback", "in-turn")
		r.setModel("smart")
		res, err := r.Run(context.Background(), t.TempDir(), taskRequest{Text: "do it"})
		if err == nil {
			t.Fatalf("the turn passed on the fallback model: %q", res.Text)
		}
		if want := `its session switched to the model "fast" before the turn ended`; !strings.Contains(logs.String(), want) {
			t.Errorf("log %q lacks %q", logs.String(), want)
		}
	})

	t.Run("between turns", func(t *testing.T) {
		logs := &syncBuffer{}
		log.SetOutput(logs)
		r := newFakeACP(t, ownerPolicy, "-status", "-models", "fast,smart", "-fallback", "after-turn")
		r.setModel("smart")
		dir := t.TempDir()
		q, err := r.Run(context.Background(), dir, taskRequest{Text: "ASK-ME", Task: "task-1"})
		if err != nil || !q.Question {
			t.Fatalf("question: %+v, %v", q, err)
		}
		// The agent reports the fallback right after its answer.
		r.sessionsMu.Lock()
		s := r.kept["task-1"].s
		r.sessionsMu.Unlock()
		deadline := time.Now().Add(10 * time.Second)
		for {
			s.mu.Lock()
			o := acpModelOption(s.config)
			s.mu.Unlock()
			if o != nil && o.current() == "fast" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the fallback was not reported")
			}
			time.Sleep(10 * time.Millisecond)
		}
		a, err := r.Run(context.Background(), dir, taskRequest{Text: "blue", Task: "task-1", Session: q.Session})
		if err != nil || !strings.Contains(a.Text, "model=smart ") {
			t.Fatalf("answer: %q, %v", a.Text, err)
		}
		if want := `its session switched to the model "fast" (config_option_update); the node sets the model smart again`; !strings.Contains(logs.String(), want) {
			t.Errorf("log %q lacks %q", logs.String(), want)
		}
	})
}

// Replies and notifications apply in the order they come: a reply that
// shows the model current supersedes a notification before it that showed
// another, on session/set_config_option and on session/load alike.
func TestACPRuntimeModelReportOrder(t *testing.T) {
	logs := &syncBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r := newFakeACP(t, ownerPolicy, "-load", "-status", "-models", "fast,smart", "-early-report")
	r.setModel("smart")
	dir := t.TempDir()
	q, err := r.Run(context.Background(), dir, taskRequest{Text: "ASK-ME", Task: "task-1"})
	if err != nil || !q.Question {
		t.Fatalf("question: %+v, %v", q, err)
	}
	r.release("task-1")
	a, err := r.Run(context.Background(), dir, taskRequest{Text: "blue", Task: "task-1", Session: q.Session})
	if err != nil || !strings.Contains(a.Text, "model=smart ") {
		t.Fatalf("answer: %q, %v", a.Text, err)
	}
	if strings.Contains(logs.String(), "switched") {
		t.Errorf("a report older than a reply counted as a switch:\n%s", logs)
	}
}

// From the check before the prompt until the prompt's reply, a report of
// another model fails the turn, also one that comes before the prompt is
// sent; replies and reports outside that window do not.
func TestACPHoldModel(t *testing.T) {
	t.Parallel()
	options := func(current string) []acpConfigOption {
		return []acpConfigOption{{ID: "model", Category: "model", Type: "select", CurrentValue: []byte(`"` + current + `"`), Options: []acpConfigValue{{Value: "fast"}, {Value: "smart"}}}}
	}
	r := &acpRuntime{model: "smart"}
	s := &acpSession{owner: r}
	s.recordConfig("sess-1", options("fast"), true)
	s.recordConfig("sess-1", options("smart"), false)
	if err := r.holdModel(context.Background(), s, "sess-1"); err != nil {
		t.Fatal(err)
	}
	if !s.holding || s.movedModel != "" {
		t.Fatalf("holding %v, moved %q", s.holding, s.movedModel)
	}
	s.recordConfig("sess-1", options("smart"), true)
	s.recordConfig("sess-2", options("fast"), true)
	if s.movedModel != "" {
		t.Fatalf("moved %q by a report of the model or of another session", s.movedModel)
	}
	s.recordConfig("sess-1", options("fast"), true)
	if s.movedModel != `"fast"` {
		t.Fatalf("moved %q, want \"fast\"", s.movedModel)
	}
	s.holding, s.movedModel = false, ""
	s.recordConfig("sess-1", options("fast"), true)
	if s.movedModel != "" {
		t.Errorf("a report after the turn moved its model: %q", s.movedModel)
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
	refused := &acpModelRefused{"it does not offer the model huge; it offers fast, smart"}
	for _, tc := range []struct {
		options      []acpConfigOption
		model        string
		chosen       error
		want, detail string
	}{
		{options, "", nil, "INFO", "option model starts at fast, offers fast, smart"},
		{options, "smart", nil, "PASS", "the turns run with smart; option model starts at fast"},
		{options, "huge", refused, "FAIL", "cannot run with huge: it does not offer the model huge"},
		{nil, "", nil, "INFO", "session/new lists no configuration options; -model would"},
		{nil, "x", errors.New("session/set_config_option: agent error -32602: invalid params"), "FAIL", "cannot run with x: session/set_config_option: agent error -32602"},
		{[]acpConfigOption{}, "", nil, "INFO", "session/new lists no configuration options; -model would"},
		{[]acpConfigOption{{ID: "mode"}}, "", nil, "INFO", "no model option: the agent cannot run with -model"},
	} {
		result, detail := checkModelOption(tc.options, tc.model, tc.chosen)
		if result != tc.want || !strings.HasPrefix(detail, tc.detail) {
			t.Errorf("%v %q: %s %q, want %s %q…", tc.options != nil, tc.model, result, detail, tc.want, tc.detail)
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
	// A command line's model is one word that no CLI reads as a flag.
	for _, model := range []string{"son net", "-x", "--model", "_review", "review model", "a\tb", "a\x1b[31m", strings.Repeat("a", maxModelChoice+1)} {
		if err := checkModel("claude", model); err == nil {
			t.Errorf("the invalid model %q was taken", model)
		}
	}
	for _, model := range []string{"review[effort=fast]", "us.anthropic.claude-x-v1:0", "a,b", "grok-4"} {
		if err := checkModel("codex", model); err != nil {
			t.Errorf("codex %q: %v", model, err)
		}
	}
	// An acp agent takes the IDs it advertises, as it advertises them.
	for _, model := range []string{"review[effort=fast]", "_review", "review model", "-x", "a,b", strings.Repeat("a", maxModelChoice)} {
		if err := checkModel("acp", model); err != nil {
			t.Errorf("acp %q: %v", model, err)
		}
	}
	// The limit counts characters, not bytes.
	if err := checkModel("acp", strings.Repeat("é", maxModelChoice)); err != nil {
		t.Errorf("acp: %d two-byte characters: %v", maxModelChoice, err)
	}
	for _, model := range []string{"a\tb", "a\nb", "a\x1b[31m", strings.Repeat("a", maxModelChoice+1), strings.Repeat("é", maxModelChoice+1)} {
		if err := checkModel("acp", model); err == nil {
			t.Errorf("acp took the invalid model %q", model)
		}
	}
	for _, rt := range []string{"acp", "claude", "codex", "opencode"} {
		if err := checkModel(rt, "x"); err != nil {
			t.Errorf("%s: %v", rt, err)
		}
	}
}

// The headless grok runtime takes no model yet.
func TestGrokTakesNoModel(t *testing.T) {
	t.Parallel()
	if err := checkModel("grok", "x"); err == nil {
		t.Error("grok took a model")
	}
}

// An agent run as its CLI's ACP agent gets its own configuration of its
// runtime, such as GROK_HOME, in the process's environment.
func TestACPOwnerSettings(t *testing.T) {
	t.Setenv("GROK_HOME", "/node/grok")
	r := &acpRuntime{policy: agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}, owner: ownerSettings{"GROK_HOME": "/agent/grok"}}
	env := r.env()
	if !slices.Contains(env, "GROK_HOME=/agent/grok") || slices.Contains(env, "GROK_HOME=/node/grok") {
		t.Fatalf("env: %v", env)
	}
}
