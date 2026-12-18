package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// The conformance suite checks the rules of docs/runtime-standard.md that
// every runtime must meet, the same way for each: one case per rule, run
// against each runtime with the same fake of its CLI that the runtime's
// unit tests use, so there is one fake per runtime to keep true to the real
// CLI. A runtime joins it with an
// entry in conformanceRuntimes, which TestConformanceCoversEveryRuntime
// requires. Each case names the rule it guards.

// conformanceFake is a runtime whose CLI is a fake that ends each turn with
// a given last message.
type conformanceFake struct {
	rt runtime
	// runs is how many times the fake ran the agent so far: CLI runs, or
	// prompts for an ACP agent.
	runs func() int
	// continued is whether the last run continued session rather than
	// starting one.
	continued func(session string) bool
	// prompt is the prompt of the last run.
	prompt func() string
	// env is the environment of the last run, one variable a line.
	env func() string
}

// conformanceRuntime makes a runtime of one kind with a fake CLI whose turns
// end with final, the agent's last message as the CLI reports it: the JSON
// answer of turnSchema, plain text, or nothing.
type conformanceRuntime struct {
	name string
	fake func(t *testing.T, final string) conformanceFake
}

var conformanceRuntimes = []conformanceRuntime{
	{"codex", fakeCodexForConformance},
	{"claude", fakeClaudeForConformance},
	{"agy", fakeAgyForConformance},
	{"opencode", fakeOpencodeForConformance},
	{"grok", fakeGrokForConformance},
	{"acp", fakeACPForConformance},
}

// jsonText is s as a JSON string.
func jsonText(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// fakeDir is a new folder for a CLI fake whose path has a space, so the
// suite catches a fake or runtime that splits paths at spaces.
func fakeDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "fake dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// recordFake is the conformanceFake of a runtime whose CLI is the fake that
// writeFakeCLI wrote at record and that names the session it continues
// after resumeFlag.
func recordFake(t *testing.T, rt runtime, record, resumeFlag string) conformanceFake {
	return conformanceFake{
		rt: rt,
		runs: func() int {
			b, _ := os.ReadFile(record + ".runs")
			return strings.Count(string(b), "run\n")
		},
		continued: func(session string) bool {
			got, ok := argAfter(fakeArgs(t, record), resumeFlag)
			return ok && got == session
		},
		prompt: func() string { return readRecord(t, record+".prompt") },
		env:    func() string { return readRecord(t, record+".env") },
	}
}

func fakeCodexForConformance(t *testing.T, final string) conformanceFake {
	dir := fakeDir(t)
	command, record := fakeCodex(t, dir, fakeOutput{Out: codexThreadStarted, Final: final})
	f := recordFake(t, &codexRuntime{command: command, home: filepath.Join(dir, "agent-codex"), policy: agentPolicy{OwnerConfig: true}}, record, "")
	// codex exec resume <session> -
	f.continued = func(session string) bool {
		args := fakeArgs(t, record)
		return len(args) > 3 && slices.Equal(args[:2], []string{"exec", "resume"}) && args[len(args)-2] == session
	}
	return f
}

func fakeClaudeForConformance(t *testing.T, final string) conformanceFake {
	command, record := fakeClaude(t, fakeDir(t), fakeOutput{Out: `{"type":"result","is_error":false,"result":` + jsonText(final) + `}`})
	return recordFake(t, &claudeRuntime{command: command, policy: agentPolicy{OwnerConfig: true}}, record, "--resume")
}

func fakeAgyForConformance(t *testing.T, final string) conformanceFake {
	command, record := fakeAgy(t, fakeDir(t), fakeOutput{Out: agyTurn(`{"event":"result","result":{"status":"SUCCESS","response":` + jsonText(final) + `}}`)})
	return recordFake(t, &agyRuntime{command: command}, record, "--conversation")
}

func fakeOpencodeForConformance(t *testing.T, final string) conformanceFake {
	events := `{"type":"step_start","timestamp":1,"sessionID":"ses_conformance","part":{"id":"prt_1","messageID":"msg_1","type":"step-start"}}`
	if final != "" {
		events += "\n" + `{"type":"text","timestamp":2,"sessionID":"ses_conformance","part":{"id":"prt_2","messageID":"msg_1","type":"text","text":` + jsonText(final) + `}}`
	}
	command, record := fakeOpencode(t, fakeDir(t), fakeOutput{Out: events})
	return recordFake(t, &opencodeRuntime{command: command}, record, "-s")
}

func fakeGrokForConformance(t *testing.T, final string) conformanceFake {
	var events string
	if final != "" {
		events = `{"type":"text","data":` + jsonText(final) + `}` + "\n"
	}
	events += `{"type":"end","stopReason":"end_turn","sessionId":"x"}`
	command, record := fakeGrok(t, fakeDir(t), fakeOutput{Out: events})
	return recordFake(t, &grokRuntime{command: command}, record, "-r")
}

func fakeACPForConformance(t *testing.T, final string) conformanceFake {
	dir := fakeDir(t)
	finalFile, record, last, envFile := filepath.Join(dir, "final"), filepath.Join(dir, "prompts"), filepath.Join(dir, "prompt"), filepath.Join(dir, "env")
	if err := os.WriteFile(finalFile, []byte(final), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := newFakeACP(t, ownerPolicy, "-final-file", finalFile, "-record", record, "-last-prompt", last, "-env-file", envFile)
	t.Cleanup(rt.releaseAll)
	prompts := func() []string {
		b, _ := os.ReadFile(record)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return conformanceFake{
		rt:   rt,
		runs: func() int { return len(slices.DeleteFunc(prompts(), func(s string) bool { return s == "" })) },
		// An ACP agent continues a session when the same process gets the
		// next prompt in it.
		continued: func(session string) bool {
			p := prompts()
			return len(p) >= 2 && p[len(p)-1] == p[len(p)-2] && strings.HasSuffix(p[len(p)-1], " "+session)
		},
		prompt: func() string { return readRecord(t, last) },
		env:    func() string { return readRecord(t, envFile) },
	}
}

// TestConformanceCoversEveryRuntime keeps a new runtime from skipping the
// suite.
func TestConformanceCoversEveryRuntime(t *testing.T) {
	var covered []string
	for _, c := range conformanceRuntimes {
		covered = append(covered, c.name)
	}
	for name := range runtimes {
		if !slices.Contains(covered, name) {
			t.Errorf("runtime %s has no entry in conformanceRuntimes", name)
		}
	}
}

// conformanceTurn runs one turn of task conformance-task in a fresh
// directory.
func conformanceTurn(t *testing.T, f conformanceFake, text, session string) (turnResult, error) {
	t.Helper()
	return f.rt.Run(context.Background(), t.TempDir(), taskRequest{Sender: testSender, Text: text, Task: "conformance-task", Session: session})
}

func TestRuntimeConformance(t *testing.T) {
	for _, c := range conformanceRuntimes {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			// RT-TURN-3: an answer in turnSchema ends the turn with its
			// result; plain text is the result as it stands.
			// RT-RUN-1: one run of the agent per turn.
			for name, final := range map[string]string{
				"json":  `{"status":"done","text":"All good."}`,
				"plain": "All good.",
			} {
				t.Run("RT-TURN-3/"+name, func(t *testing.T) {
					f := c.fake(t, final)
					out, err := conformanceTurn(t, f, "Check main.go", "")
					if err != nil || out.Question || out.Text != "All good." {
						t.Fatalf("turn: %+v, %v; want the result %q", out, err, "All good.")
					}
					if n := f.runs(); n != 1 {
						t.Errorf("RT-RUN-1: the turn ran the agent %d times", n)
					}
				})
			}

			// RT-TURN-4: a turn with no answer, or an empty question,
			// fails instead of completing with nothing.
			for name, final := range map[string]string{
				"no answer":      "",
				"empty question": `{"status":"needs_input","text":"  "}`,
			} {
				t.Run("RT-TURN-4/"+name, func(t *testing.T) {
					f := c.fake(t, final)
					out, err := conformanceTurn(t, f, "Check main.go", "")
					if err == nil {
						t.Fatalf("turn: %+v; want an error", out)
					}
					// A trigger task tells an empty question by its
					// message, which the task's failure carries.
					if name == "empty question" && !errors.Is(err, errEmptyQuestion) {
						t.Fatalf("turn: %v; want errEmptyQuestion", err)
					}
				})
			}

			// RT-TURN-2: a question names the turn's session, and the
			// caller's answer continues it in the next turn, framed as
			// untrusted like the task.
			t.Run("RT-TURN-2", func(t *testing.T) {
				f := c.fake(t, `{"status":"needs_input","text":"Which file?"}`)
				first, err := conformanceTurn(t, f, "Check a file", "")
				if err != nil || !first.Question || first.Text != "Which file?" || first.Session == "" {
					t.Fatalf("first turn: %+v, %v; want the question with its session", first, err)
				}
				if p := f.prompt(); !strings.Contains(p, "<request>\nCheck a file\n</request>") || !strings.Contains(p, requestUntrusted) {
					t.Errorf("the first turn's prompt does not hold the task in its request block, as untrusted: %q", p)
				}
				if _, err := conformanceTurn(t, f, "main.go", first.Session); err != nil {
					t.Fatalf("answer's turn: %v", err)
				}
				if !f.continued(first.Session) {
					t.Errorf("the answer's turn did not continue session %q", first.Session)
				}
				if p := f.prompt(); !strings.Contains(p, "<answer>\nmain.go\n</answer>") || !strings.Contains(p, answerUntrusted) || strings.Contains(p, "<request>") {
					t.Errorf("the answer's turn's prompt does not hold the answer in its answer block, as untrusted: %q", p)
				}
				if n := f.runs(); n != 2 {
					t.Errorf("RT-RUN-1: two turns ran the agent %d times", n)
				}
			})

			// RT-NET-3: every run is marked, so that agentiscaled keeps
			// to the run's turn there, with or without the network: it
			// never serves the owner's agentiscale MCP server nor uses
			// the node's socket.
			t.Run("RT-NET-3", func(t *testing.T) {
				f := c.fake(t, `{"status":"done","text":"ok"}`)
				if _, err := conformanceTurn(t, f, "Check main.go", ""); err != nil {
					t.Fatal(err)
				}
				if env := "\n" + f.env(); !strings.Contains(env, "\n"+caller.AgentRunEnv+"=1\n") {
					t.Errorf("the run's environment lacks %s=1", caller.AgentRunEnv)
				}
			})
		})
	}
}
