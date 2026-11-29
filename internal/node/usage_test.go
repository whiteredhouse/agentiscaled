package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// The time a task takes comes with each status that ends a turn: the
// question, then the end, which adds the second turn and the wait for the
// answer.
func TestATaskReportsItsTime(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	time.Sleep(20 * time.Millisecond)
	h.fix.ask <- "Which number?"
	asked := caller.DescribeTask(h.await(t, task.ID, a2a.TaskStateInputRequired))
	u := asked.Usage
	if u == nil || u.Turns != 1 || u.ActiveMS < 20 || u.WaitingMS != 0 || u.WallMS < u.ActiveMS {
		t.Fatalf("usage of the question: %+v", u)
	}

	waitIdle(t, h.svc)
	time.Sleep(30 * time.Millisecond)
	h.answer(t, task.ID, "", "21")
	<-h.fix.prompts
	h.fix.release <- "42"
	done := caller.DescribeTask(h.await(t, task.ID, a2a.TaskStateCompleted))
	v := done.Usage
	if v == nil || v.Turns != 2 || v.ActiveMS < u.ActiveMS || v.WaitingMS < 30 || v.WallMS < v.ActiveMS+v.WaitingMS {
		t.Fatalf("usage at the end: %+v (question: %+v)", v, u)
	}
}

// A task that fails or is cancelled still says how long it ran.
func TestAnEndedTaskReportsItsTime(t *testing.T) {
	t.Parallel()
	f := newAgentHarness(t, testSender)
	f.fix.err = errors.New("boom")
	failed := f.send(t, "", "fail", nil)
	<-f.fix.prompts
	if u := caller.DescribeTask(f.await(t, failed.ID, a2a.TaskStateFailed)).Usage; u == nil || u.Turns != 1 {
		t.Fatalf("usage of a failed task: %+v", u)
	}

	h := newAgentHarness(t, testSender)
	running := h.send(t, "", "run", nil)
	<-h.fix.prompts
	cancelled, err := h.client.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: running.ID})
	if err != nil {
		t.Fatal(err)
	}
	if u := caller.DescribeTask(cancelled).Usage; u == nil || u.Turns != 1 {
		t.Fatalf("usage of a cancelled task: %+v", u)
	}
}

// A working task shows no usage, though its metadata keeps that of the
// question before.
func TestAWorkingTaskShowsNoUsage(t *testing.T) {
	task := &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateWorking}, Metadata: map[string]any{metaUsage: usageMeta(caller.Usage{Turns: 1})}}
	if u := caller.DescribeTask(task).Usage; u != nil {
		t.Fatalf("usage of a working task: %+v", u)
	}
}

func TestTaskClock(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	first := nextTurn(nil, t0)
	asked := first.ended(t0, t0.Add(time.Minute))
	second := nextTurn(&waitingTask{clock: asked, since: t0.Add(time.Minute)}, t0.Add(3*time.Minute))
	got := second.ended(t0.Add(3*time.Minute), t0.Add(4*time.Minute)).usage(t0.Add(4 * time.Minute))
	want := caller.Usage{Turns: 2, ActiveMS: 120000, WaitingMS: 120000, WallMS: 240000}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A task cancelled while its question waits counts the wait.
func TestACancelledQuestionReportsItsWait(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	time.Sleep(20 * time.Millisecond)
	cancelled, err := h.client.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if u := caller.DescribeTask(cancelled).Usage; u == nil || u.Turns != 1 || u.WaitingMS < 20 {
		t.Fatalf("usage of a cancelled question: %+v", u)
	}
}
