package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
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
	if !reflect.DeepEqual(got, want) {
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

// The tokens of each turn add up over the task, with the cost and the
// models, and reach the caller with the time.
func TestATaskReportsItsTokens(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	cost := 0.02
	h.fix.usage = &turnUsage{Input: 1000, Output: 50, CacheRead: 800, CacheWrite: 100, Reasoning: 10, CostUSD: &cost, Models: []string{"claude-opus-5-5"}}
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	asked := caller.DescribeTask(h.await(t, task.ID, a2a.TaskStateInputRequired)).Usage
	want := &caller.Tokens{Input: 1000, Output: 50, CacheRead: 800, CacheWrite: 100, Reasoning: 10}
	if asked == nil || !reflect.DeepEqual(asked.Tokens, want) || asked.Cost == nil || asked.Cost.Amount != 0.02 {
		t.Fatalf("usage of the question: %+v", asked)
	}

	waitIdle(t, h.svc)
	h.answer(t, task.ID, "", "21")
	<-h.fix.prompts
	h.fix.release <- "42"
	done := caller.DescribeTask(h.await(t, task.ID, a2a.TaskStateCompleted)).Usage
	want = &caller.Tokens{Input: 2000, Output: 100, CacheRead: 1600, CacheWrite: 200, Reasoning: 20}
	if done == nil || !reflect.DeepEqual(done.Tokens, want) {
		t.Fatalf("tokens at the end: %+v", done)
	}
	if c := done.Cost; c == nil || c.Amount != 0.04 || c.Currency != "USD" || c.Basis != "list_price" {
		t.Fatalf("cost at the end: %+v", c)
	}
	if !reflect.DeepEqual(done.Models, []string{"claude-opus-5-5"}) {
		t.Fatalf("models: %v", done.Models)
	}
}

// A turn that failed after it used tokens counts them.
func TestAFailedTurnReportsItsTokens(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	h.fix.err = errors.New("boom")
	h.fix.usage = &turnUsage{Input: 300, Output: 7}
	task := h.send(t, "", "fail", nil)
	<-h.fix.prompts
	u := caller.DescribeTask(h.await(t, task.ID, a2a.TaskStateFailed)).Usage
	if u == nil || u.Tokens == nil || u.Tokens.Input != 300 || u.Tokens.Output != 7 || u.Tokens.Partial || u.Cost != nil {
		t.Fatalf("usage of a failed turn: %+v", u)
	}
}

// A runtime that reports no tokens leaves them out, and its time stands.
func TestNoTokensWithoutTheRuntimes(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "run", nil)
	<-h.fix.prompts
	h.fix.release <- "done"
	u := caller.DescribeTask(h.await(t, task.ID, a2a.TaskStateCompleted)).Usage
	if u == nil || u.Turns != 1 || u.Tokens != nil || u.Cost != nil || u.Models != nil {
		t.Fatalf("usage: %+v", u)
	}
}

func TestTaskTokens(t *testing.T) {
	cost := func(v float64) *float64 { return &v }
	var tt taskTokens
	tt = tt.add(&turnUsage{Input: 10, Output: 2, CostUSD: cost(0.5), Models: []string{"a"}})
	tt = tt.add(&turnUsage{Input: 5, Output: 1, CostUSD: cost(0.25), Models: []string{"b", "a"}})
	var u caller.Usage
	tt.usage(&u)
	if !reflect.DeepEqual(u.Tokens, &caller.Tokens{Input: 15, Output: 3}) || u.Cost.Amount != 0.75 || !reflect.DeepEqual(u.Models, []string{"a", "b"}) {
		t.Fatalf("turns of their own: %+v %+v %v", u.Tokens, u.Cost, u.Models)
	}

	// A turn that reports none, as when it was stopped, makes the count
	// partial.
	tt = tt.add(nil)
	u = caller.Usage{}
	tt.usage(&u)
	if !u.Tokens.Partial || u.Tokens.Input != 15 {
		t.Fatalf("after a turn without tokens: %+v", u.Tokens)
	}

	// No turn counted, as with a runtime that reports no tokens: none to
	// show.
	u = caller.Usage{}
	taskTokens{}.usage(&u)
	if u.Tokens != nil || u.Cost != nil {
		t.Fatalf("no tokens: %+v", u)
	}
	// A first turn stopped before it reported: a partial count of none.
	u = caller.Usage{}
	taskTokens{}.add(nil).usage(&u)
	if !reflect.DeepEqual(u.Tokens, &caller.Tokens{Partial: true}) || u.Cost != nil {
		t.Fatalf("a stopped first turn: %+v", u.Tokens)
	}
}

// Running totals (Codex) add what they grew by; a total that did not grow
// belongs to a session that started afresh and adds as it stands.
func TestTaskTokensOfRunningTotals(t *testing.T) {
	var tt taskTokens
	for _, total := range []turnUsage{
		{Input: 100, Output: 10, CacheRead: 50, Reasoning: 4, Total: true},
		{Input: 250, Output: 30, CacheRead: 180, Reasoning: 9, Total: true},
		{Input: 40, Output: 5, Total: true},
	} {
		tt = tt.add(&total)
	}
	var u caller.Usage
	tt.usage(&u)
	if want := (&caller.Tokens{Input: 290, Output: 35, CacheRead: 180, Reasoning: 9}); !reflect.DeepEqual(u.Tokens, want) {
		t.Fatalf("got %+v, want %+v", u.Tokens, want)
	}
}

// The usage keeps its tokens, cost and models through the wire's JSON.
func TestUsageMetaRoundTrips(t *testing.T) {
	want := caller.Usage{Turns: 2, ActiveMS: 5, WallMS: 9,
		Tokens: &caller.Tokens{Input: 48200, Output: 2100, CacheRead: 40000, Partial: true},
		Cost:   &caller.Cost{Amount: 0.31, Currency: "USD", Basis: "list_price"},
		Models: []string{"claude-opus-5-5", "claude-haiku-5-5"}}
	b, err := json.Marshal(usageMeta(want))
	if err != nil {
		t.Fatal(err)
	}
	var wire any
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	task := &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, Metadata: map[string]any{metaUsage: wire}}
	if got := caller.DescribeTask(task).Usage; got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// reportingFixture is the fixture as a runtime that reports tokens.
type reportingFixture struct{ *fixture }

func (reportingFixture) reportsTokens() {}

// A first turn of a runtime that reports tokens, stopped before it could,
// leaves a partial count, unlike a runtime that reports none.
func TestAStoppedFirstTurnIsPartial(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fix := newFixture()
	svc, err := newAgentService(dir, reportingFixture{fix}, dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.handler("codex", "secret"))
	t.Cleanup(srv.Close)
	h := &agentHarness{svc: svc, fix: fix, url: srv.URL, dir: dir, client: a2aClient(t, srv.URL, meshHeaders{"secret", testSender})}

	running := h.send(t, "", "run", nil)
	<-fix.prompts
	cancelled, err := h.client.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: running.ID})
	if err != nil {
		t.Fatal(err)
	}
	if u := caller.DescribeTask(cancelled).Usage; u == nil || !reflect.DeepEqual(u.Tokens, &caller.Tokens{Partial: true}) {
		t.Fatalf("usage of the cancelled task: %+v", u)
	}

	// A turn that failed without counts, such as one that timed out.
	waitIdle(t, svc)
	fix.err = errors.New("killed")
	failed := h.send(t, "", "fail", nil)
	<-fix.prompts
	if u := caller.DescribeTask(h.await(t, failed.ID, a2a.TaskStateFailed)).Usage; u == nil || !reflect.DeepEqual(u.Tokens, &caller.Tokens{Partial: true}) {
		t.Fatalf("usage of the failed task: %+v", u)
	}
}

// An answer cancelled before its turn reached the runtime reports the
// task's earlier turns as they were, not one more stopped without counts.
func TestACancelledAnswerBeforeItsTurnRan(t *testing.T) {
	h := newAgentHarness(t, testSender)
	t0 := time.Now().Add(-time.Minute)
	prior := taskClock{created: t0, turns: 1, active: 20 * time.Second}.counted(&turnUsage{Input: 100, Output: 5})
	started := time.Now().Add(-time.Second)
	h.svc.mu.Lock()
	h.svc.current = &agentRun{taskID: "task", cancel: func(error) {}, begun: true, started: started,
		clock: nextTurn(&waitingTask{clock: prior, since: t0.Add(20 * time.Second)}, started)}
	h.svc.mu.Unlock()
	var got *caller.Usage
	for ev := range h.svc.Cancel(t.Context(), &a2asrv.ExecutorContext{TaskID: "task"}) {
		if e, ok := ev.(*a2a.TaskStatusUpdateEvent); ok {
			got = caller.DescribeTask(&a2a.Task{Status: e.Status, Metadata: e.Metadata}).Usage
		}
	}
	if got == nil || got.Turns != 1 || got.ActiveMS != 20000 || got.WaitingMS < 40000 ||
		!reflect.DeepEqual(got.Tokens, &caller.Tokens{Input: 100, Output: 5}) {
		t.Fatalf("usage: %+v %+v", got, got.Tokens)
	}
}

// A cancel counts the turn by how far it got: not at all before the
// runtime has it, as stopped without counts while the runtime runs it, and
// with the counts the runtime returned once it has.
func TestUsageAtEachStateOfTheTurn(t *testing.T) {
	now := time.Now()
	started := now.Add(-10 * time.Second)
	prior := taskClock{created: now.Add(-time.Minute), turns: 1, active: 20 * time.Second}.counted(&turnUsage{Input: 100, Output: 5})
	clock := nextTurn(&waitingTask{clock: prior, since: now.Add(-30 * time.Second)}, started)
	returned := clock.counted(&turnUsage{Input: 50, Output: 2})
	for name, c := range map[string]struct {
		run    agentRun
		turns  int
		tokens *caller.Tokens
	}{
		"before the runtime": {agentRun{begun: true, started: started, clock: clock}, 1, &caller.Tokens{Input: 100, Output: 5}},
		"at the runtime":     {agentRun{begun: true, turnBegun: true, started: started, clock: clock}, 2, &caller.Tokens{Input: 100, Output: 5, Partial: true}},
		"returned":           {agentRun{begun: true, turnBegun: true, turnEnded: true, started: started, clock: returned}, 2, &caller.Tokens{Input: 150, Output: 7}},
	} {
		u := c.run.usageAt(now, true)
		if u == nil || u.Turns != c.turns || !reflect.DeepEqual(u.Tokens, c.tokens) {
			t.Errorf("%s: %+v %+v", name, u, u.Tokens)
		}
	}
	if u := (&agentRun{}).usageAt(now, true); u != nil {
		t.Errorf("a task that never ran: %+v", u)
	}
}
