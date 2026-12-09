package node

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRuntimeCheckObservesAnswersAndCancellation(t *testing.T) {
	// Each fixture is a fresh test process, including under the race detector.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	for _, tc := range []struct {
		mode, want string
		pass       bool
	}{
		{"slow-start", "PASS  cancel", true},
		{"quick-result", "WARN  cancel: the turn completed before it was cancelled", true},
		{"prompt-error", "FAIL  cancel: fake-acp failed: session/prompt answered with error -32603", false},
		{"timeout", "FAIL  cancel: no answer within 2s (-timeout)", false},
		{"interrupted", "PASS  answer:", false},
		{"lost-history", "FAIL  answer: the result did not include", false},
		{"empty-answer", "FAIL  answer: the result did not include", false},
		{"exit-after-question", "FAIL  answer: the process that asked did not take the answer", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			old := checkCancelAfter
			checkCancelAfter = 100 * time.Millisecond
			t.Cleanup(func() { checkCancelAfter = old })
			if tc.mode == "quick-result" || tc.mode == "prompt-error" || tc.mode == "timeout" {
				checkCancelAfter = 5 * time.Second
			}

			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var out bytes.Buffer
			report := writerFunc(func(p []byte) (int, error) {
				if tc.mode == "interrupted" && bytes.Contains(p, []byte("PASS  answer:")) {
					cancel()
				}
				if tc.mode == "exit-after-question" && bytes.Contains(p, []byte("PASS  question")) {
					// Let the normal answer path notice that the process exited and
					// successfully load the session before the checker evaluates it.
					pid, err := strconv.Atoi(readRecord(t, filepath.Join(dir, "asking.pid")))
					if err != nil {
						t.Fatal(err)
					}
					waitFor(t, func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
				}
				return out.Write(p)
			})
			command := fakeACPCommand(t, "-status", "-load", "-check-mode", tc.mode)
			args := []string{"-command", command, "-dir", dir, "-data-dir", t.TempDir()}
			if tc.mode == "timeout" {
				args = append(args, "-timeout=2s")
			}
			err := runRuntimeCheck(ctx, args, report)
			if tc.mode == "interrupted" && !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted check returned %v", err)
			}
			if (err == nil) != tc.pass || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("runtime check: %v\n%s", err, &out)
			}
			if tc.mode == "exit-after-question" && !strings.Contains(out.String(), "PASS  load:") {
				t.Fatalf("the same agent should pass the separate session/load check:\n%s", &out)
			}
		})
	}
}

// runtime check -model runs its turns with the model, and reports the
// models the agent offers. Its model line says how choosing the model
// went, and a model the agent cannot run with ends the check there.
func TestRuntimeCheckModel(t *testing.T) {
	old := checkCancelAfter
	checkCancelAfter = 100 * time.Millisecond
	t.Cleanup(func() { checkCancelAfter = old })
	models := []string{"-models", "fast,smart,review[effort=fast]"}
	for _, tc := range []struct {
		name, model, want string
		flags             []string
		pass              bool
	}{
		{"default", "", "INFO  model: option model starts at fast, offers fast, smart, review[effort=fast]", models, true},
		{"offered", "smart", "PASS  model: the turns run with smart; option model starts at fast", models, true},
		{"advertised id", "review[effort=fast]", "PASS  model: the turns run with review[effort=fast];", models, true},
		{"not offered", "huge", "FAIL  model: cannot run with huge: it does not offer the model huge", models, false},
		{"not taken", "smart", `FAIL  model: cannot run with smart: its answer to session/set_config_option shows the model "fast", not smart`, append([]string{"-ignore-model"}, models...), false},
		{"refused", "fast", "FAIL  model: cannot run with fast: session/set_config_option: agent error -32602", nil, false},
		{"fallback", "smart", `FAIL  model: cannot run with smart: its session switched to the model "fast" before the turn ended`, append([]string{"-fallback", "in-turn"}, models...), false},
		{"advertised as is", "_review", "PASS  model: the turns run with _review;", []string{"-models", "fast,_review"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			command := fakeACPCommand(t, append([]string{"-status", "-load", "-check-mode", "slow-start"}, tc.flags...)...)
			args := []string{"-command", command, "-dir", t.TempDir(), "-data-dir", t.TempDir(), "-timeout", "20s"}
			if tc.model != "" {
				args = append(args, "-model", tc.model)
			}
			err := runRuntimeCheck(t.Context(), args, &out)
			if (err == nil) != tc.pass || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("err %v, want pass %v and %q in:\n%s", err, tc.pass, tc.want, &out)
			}
			if !tc.pass && (strings.Contains(out.String(), "PASS  model") || strings.Contains(out.String(), "turn:")) {
				t.Errorf("a model the agent cannot run with was reported as more than a failed model check:\n%s", &out)
			}
		})
	}
}
