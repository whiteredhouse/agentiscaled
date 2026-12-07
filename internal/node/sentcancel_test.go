package node

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// hangingRuntime works on each task until it is cancelled.
type hangingRuntime struct {
	started, stopped chan string
}

func (h *hangingRuntime) Describe(card *a2a.AgentCard) { card.Description = "hangs" }

func (h *hangingRuntime) Run(ctx context.Context, _ string, req taskRequest) (turnResult, error) {
	h.started <- req.Text
	<-ctx.Done()
	h.stopped <- req.Text
	return turnResult{}, ctx.Err()
}

// sendingRuntime sends the helper a task without waiting for it, as
// `task send -no-wait` does, and then ends its turn, or works on until its
// task is cancelled when the task's text is "stay".
type sendingRuntime struct{ sent chan string }

func (s *sendingRuntime) Describe(card *a2a.AgentCard) { card.Description = "sends" }

func (s *sendingRuntime) Run(ctx context.Context, _ string, req taskRequest) (turnResult, error) {
	if req.Network == nil {
		return turnResult{}, errors.New("no network")
	}
	session, err := networkSession(ctx, req.Network)
	if err != nil {
		return turnResult{}, err
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "send_task", Arguments: map[string]any{"service": "helper", "text": req.Text}})
	if err != nil {
		return turnResult{}, err
	}
	if res.IsError {
		return turnResult{}, errors.New(res.Content[0].(*mcp.TextContent).Text)
	}
	var sent caller.Task
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &sent); err != nil {
		return turnResult{}, err
	}
	s.sent <- sent.TaskID
	if req.Text == "stay" {
		<-ctx.Done()
		return turnResult{}, ctx.Err()
	}
	return turnResult{Text: "sent " + sent.TaskID, Session: "s"}, nil
}

// A task's end, however it comes, cancels the tasks it sent that still run:
// no one can follow them or take their results any more.
func TestEndedTaskCancelsTheTasksItSent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	helper := &hangingRuntime{started: make(chan string, 2), stopped: make(chan string, 2)}
	sender := &sendingRuntime{sent: make(chan string, 2)}
	m := newLocalMesh(t, ctx, map[caller.AgentName]runtime{"helper": helper, "caller": sender})
	callerTarget := caller.Target{Service: "caller"}

	recv := func(what string, ch chan string) string {
		t.Helper()
		select {
		case v := <-ch:
			return v
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
			return ""
		}
	}
	for _, c := range []struct {
		name, text string
		end        func(t *testing.T, task string)
	}{
		{"completed", "done", func(t *testing.T, task string) {
			_, done, err := m.owner.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: callerTarget, TaskID: task}, WaitSeconds: 10})
			if err != nil || done.Terminal != "completed" {
				t.Fatalf("the caller's task: %+v %v", done, err)
			}
		}},
		{"cancelled", "stay", func(t *testing.T, task string) {
			if _, err := m.owner.Cancel(ctx, callerTarget, task); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, task, err := m.owner.SendTool(ctx, nil, caller.SendInput{Target: callerTarget, Text: c.text})
			if err != nil {
				t.Fatal(err)
			}
			recv("the caller's send", sender.sent)
			if got := recv("the helper's task", helper.started); got != c.text {
				t.Fatalf("the helper got %q", got)
			}
			c.end(t, task.TaskID)
			if got := recv("the helper's task to be cancelled", helper.stopped); got != c.text {
				t.Fatalf("the helper stopped %q", got)
			}
		})
	}
}

// Once its task has ended, a task's record lets no send out, and hands a
// send that comes back after the end to be cancelled.
func TestSentTasksAfterTheirTaskEnded(t *testing.T) {
	t.Parallel()
	s := &sentTasks{tasks: map[sentTask]bool{}}
	s.named("agentiscale-task/1/parent")
	helper := caller.Target{Service: "helper"}
	record, _, err := s.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	record("early", helper)
	late, _, err := s.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	var cancelled []string
	tasks, claim := s.end(func(claim string, t sentTask) { cancelled = append(cancelled, claim+" "+t.id) })
	if len(tasks) != 1 || tasks[0].id != "early" || claim != "agentiscale-task/1/parent" {
		t.Fatalf("end gave %+v as %q", tasks, claim)
	}
	if _, _, err := s.Reserve(); err == nil {
		t.Error("a send was let out after its task ended")
	}
	late("late", helper)
	if len(cancelled) != 1 || cancelled[0] != "agentiscale-task/1/parent late" {
		t.Errorf("the send that came back late went to cancel as %q", cancelled)
	}
	if more, _ := s.end(func(string, sentTask) {}); more != nil {
		t.Errorf("a second end gave %+v to cancel again", more)
	}
}
