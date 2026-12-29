package node

import (
	"context"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// An executor serves an agent at os, in the sandbox: it owns the sandbox of
// the data directory it runs from, as the node does, so the agent's checks
// and runs are not refused as from a process that isn't the node.
func TestExecServesAnOSAgentInTheSandbox(t *testing.T) {
	useMachineSandbox(t, "codex")
	dataDir, _ := execFixtureAs(t, func(a *agentConfig) { a.Isolation = isolationOS })
	f := newFarEnd(t, "helper")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour}, f)

	var task *a2a.Task
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c := a2aClient(t, "http://agent", f.agent(testSender).Transport)
		res, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("a task"))})
		if err == nil {
			task, _ = res.(*a2a.Task)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("send: %v", err)
		}
	}
	if task == nil || task.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("task %+v: %s", task, caller.MessageText(task.Status.Message))
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("exec = %v", err)
	}
}
