package node

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// TestACPRealAgent offers a real ACP agent, given by its command line in
// AGENTISCALE_TEST_ACP, the way a node does (agent add acp), and sends it
// tasks over A2A: one that completes, one that asks a question and takes
// the answer, and one that is cancelled. The agent's model decides what it
// answers, so point it at a model that does the tasks, or a stand-in.
//
// With AGENTISCALE_TEST_ACP_STAND_IN=anthropic, the agent runs against
// anthropicStandIn instead, with no key, as CI runs claude-agent-acp.
//
//	AGENTISCALE_TEST_ACP="claude-agent-acp" go test ./internal/node -run TestACPRealAgent -v
func TestACPRealAgent(t *testing.T) {
	line := os.Getenv("AGENTISCALE_TEST_ACP")
	if line == "" {
		t.Skip("set AGENTISCALE_TEST_ACP to an ACP agent's command line to run")
	}
	// With the stand-in, the test also checks what the agent did: the
	// answer turn kept the conversation, and cancelling ended the agent's
	// model request.
	var longs chan context.Context
	standIn := os.Getenv("AGENTISCALE_TEST_ACP_STAND_IN")
	switch standIn {
	case "":
		t.Parallel()
	case "anthropic":
		longs = make(chan context.Context, 8)
		// The agent gets the node's environment (the owner's
		// configuration), so the stand-in is set there, in a home of its
		// own; the environment rules out running beside other tests.
		ms := httptest.NewServer(anthropicStandIn{longs: longs})
		t.Cleanup(ms.Close)
		home := t.TempDir()
		for k, v := range map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
			"ANTHROPIC_BASE_URL": ms.URL, "ANTHROPIC_API_KEY": "sk-ant-test", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"} {
			t.Setenv(k, v)
		}
		for _, k := range []string{"ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	default:
		t.Fatalf("AGENTISCALE_TEST_ACP_STAND_IN=%q: the only stand-in is anthropic", standIn)
	}
	data := t.TempDir()
	a := agentConfig{Runtime: "acp", Command: line, Dir: t.TempDir()}
	if err := a.splitCommand(); err != nil {
		t.Fatal(err)
	}
	if err := checkAgent(t.Context(), &a, data, false, nil); err != nil {
		t.Fatal(err)
	}
	svc, err := newAgent(t.Context(), &a, data, nil, testEgress(t))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.handler(a.Name, "secret"))
	t.Cleanup(srv.Close)
	h := &agentHarness{svc: svc, url: srv.URL, dir: a.Dir, client: a2aClient(t, srv.URL, meshHeaders{"secret", testSender})}

	wait := func(id a2a.TaskID, want a2a.TaskState) *a2a.Task {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			task, err := h.client.GetTask(context.Background(), &a2a.GetTaskRequest{ID: id})
			if err != nil {
				t.Fatal(err)
			}
			if task.Status.State == want {
				return task
			}
			if task.Status.State.Terminal() || time.Now().After(deadline) {
				t.Fatalf("task %s: state %s (%s), want %s", id, task.Status.State, statusText(task), want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	done := wait(h.send(t, "", checkDoneTask, nil).ID, a2a.TaskStateCompleted)
	result := caller.DescribeTask(done).Result
	t.Logf("result %q", result)
	if standIn != "" && !strings.Contains(strings.ToLower(result), "ready") {
		t.Errorf("result %q, want the stand-in's ready", result)
	}

	asked := wait(h.send(t, "", checkQuestionTask, nil).ID, a2a.TaskStateInputRequired)
	t.Logf("question %q", statusText(asked))
	h.answer(t, asked.ID, "", checkAnswer)
	answered := wait(asked.ID, a2a.TaskStateCompleted)
	result = caller.DescribeTask(answered).Result
	t.Logf("answer %q", result)
	// The stand-in answers with both words only when the question is in
	// the conversation the answer continues.
	if lower := strings.ToLower(result); standIn != "" && (!strings.Contains(lower, "lantern") || !strings.Contains(lower, "blue")) {
		t.Errorf("answer %q, want lantern and blue: the answer turn lost the conversation", result)
	}

	// Requests for the long task before it was sent, such as from the
	// agent check, are not its.
	for len(longs) > 0 {
		<-longs
	}
	long := h.send(t, "", checkLongTask, nil)
	wait(long.ID, a2a.TaskStateWorking)
	var request context.Context
	if longs != nil {
		// Cancel once the agent's model request is under way.
		select {
		case request = <-longs:
		case <-time.After(3 * time.Minute):
			t.Fatal("the agent never asked the stand-in for the long task")
		}
	} else {
		time.Sleep(2 * time.Second)
	}
	if _, err := h.client.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: long.ID}); err != nil {
		t.Fatal(err)
	}
	cancelled := wait(long.ID, a2a.TaskStateCanceled)
	if s := statusText(cancelled); strings.Contains(s, "stderr") {
		t.Errorf("cancelled task's status shows the agent's stderr: %q", s)
	}
	if request != nil {
		select {
		case <-request.Done():
		case <-time.After(30 * time.Second):
			t.Error("the agent's model request went on after the task was cancelled")
		}
	}
}
