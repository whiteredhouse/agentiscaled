package node

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/google/agentmesh/api"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// answer sends text on task id, as the caller's answer to the agent's
// question.
func answer(c *a2aclient.Client, id a2a.TaskID, msgID, text string) (*a2a.Task, error) {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	msg.TaskID = id
	if msgID != "" {
		msg.ID = msgID
	}
	res, err := c.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		return nil, err
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		return nil, fmt.Errorf("got %T, want a task", res)
	}
	return task, nil
}

func (h *agentHarness) answer(t *testing.T, id a2a.TaskID, msgID, text string) *a2a.Task {
	t.Helper()
	task, err := answer(h.client, id, msgID, text)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// The agent asks; the task waits in input-required with the question; the
// caller's answer on the same task resumes the agent's session.
func TestTheAgentAsksAndTheSenderAnswers(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "double a number", nil)
	if p := <-h.fix.prompts; p.Session != "" {
		t.Fatalf("a new task resumed session %q", p.Session)
	}
	h.fix.ask <- "Which number?"
	asked := h.await(t, task.ID, a2a.TaskStateInputRequired)
	if statusText(asked) != "Which number?" || terminal(asked) != "" {
		t.Fatalf("question: %q (terminal %q)", statusText(asked), terminal(asked))
	}

	// The slot is free while the task waits: another task runs meanwhile.
	waitIdle(t, h.svc)
	other := h.send(t, "", "review", nil)
	<-h.fix.prompts
	h.fix.release <- "No findings"
	h.await(t, other.ID, a2a.TaskStateCompleted)

	h.answer(t, task.ID, "", "21")
	p := <-h.fix.prompts
	if p.Session != "session-double a number" || p.Text != "21" || p.Sender != testSender {
		t.Fatalf("answer reached the runtime as %+v", p)
	}
	h.fix.release <- "42"
	done := h.await(t, task.ID, a2a.TaskStateCompleted)
	if got := caller.DescribeTask(done); got.Result != "42" || got.Terminal != "completed" {
		t.Fatalf("result: %+v", got)
	}
	// A finished task takes no more messages.
	if _, err := answer(h.client, task.ID, "", "again"); err == nil {
		t.Fatal("a completed task took another message")
	}
}

// An answer that cannot be taken now is refused without ending the task,
// which still waits for one that can.
func TestAnAnswerWhileBusyIsRefusedAndTheTaskKeepsWaiting(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)

	busy := h.send(t, "", "review", nil)
	<-h.fix.prompts
	for text, want := range map[string]string{"21": "already running", " ": "no text"} {
		got := h.answer(t, task.ID, "", text)
		if got.Status.State != a2a.TaskStateInputRequired || !strings.Contains(statusText(got), want) || !strings.Contains(statusText(got), "Which number?") {
			t.Fatalf("answer %q: %s %q", text, got.Status.State, statusText(got))
		}
	}
	h.fix.release <- "No findings"
	h.await(t, busy.ID, a2a.TaskStateCompleted)
	waitIdle(t, h.svc)

	h.answer(t, task.ID, "a-1", "21")
	<-h.fix.prompts
	h.fix.ask <- "Doubled or squared?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	// A retried answer is not taken as the answer to the next question.
	if got := h.answer(t, task.ID, "a-1", "21"); got.Status.State != a2a.TaskStateInputRequired || !strings.Contains(statusText(got), "already delivered") {
		t.Fatalf("retried answer: %s %q", got.Status.State, statusText(got))
	}
	h.answer(t, task.ID, "", "doubled")
	if p := <-h.fix.prompts; p.Text != "doubled" {
		t.Fatalf("second answer: %+v", p)
	}
	h.fix.release <- "42"
	h.await(t, task.ID, a2a.TaskStateCompleted)
}

// Only the sender can answer: to another peer the task does not exist.
func TestOnlyTheSenderCanAnswer(t *testing.T) {
	t.Parallel()
	const other = "12D3KooWRBy97UB99e3J6hiPesre1MZeuNQvfan4gBziswrRJsNK"
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	if _, err := answer(h.as(t, other), task.ID, "", "21"); err == nil {
		t.Fatal("another peer answered the question")
	}
	select {
	case p := <-h.fix.prompts:
		t.Fatalf("another peer's answer ran: %+v", p)
	default:
	}
	h.await(t, task.ID, a2a.TaskStateInputRequired)
}

func TestCancelATaskWaitingForAnAnswer(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	cancelled, err := h.client.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Status.State != a2a.TaskStateCanceled || cancelled.Metadata[metaExecutionBegun] != true {
		t.Fatalf("cancel: %s %v", cancelled.Status.State, cancelled.Metadata)
	}
	h.svc.mu.Lock()
	defer h.svc.mu.Unlock()
	if h.svc.waiting[task.ID] != nil {
		t.Fatal("the cancelled task still waits")
	}
}

type pausedTimeoutUpdater struct {
	a2asrv.TaskUpdater
	resume <-chan struct{}
}

func (u pausedTimeoutUpdater) UpdateTask(ctx context.Context, event *a2a.TaskStatusUpdateEvent) (*a2a.Task, error) {
	select {
	case <-u.resume:
		return u.TaskUpdater.UpdateTask(ctx, event)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestCancelBetweenWaitExpiryAndTimeoutPublication(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	resume := make(chan struct{})
	defer close(resume)
	h.svc.updates = pausedTimeoutUpdater{h.svc.updates, resume}
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)

	// The timer released the waiting session. The store still holds the
	// question until the timer's asynchronous UpdateTask can publish.
	h.svc.mu.Lock()
	h.svc.expireLocked(task.ID)
	h.svc.mu.Unlock()
	cancelled, err := h.client.CancelTask(t.Context(), &a2a.CancelTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Status.State != a2a.TaskStateCanceled || cancelled.Metadata[metaExecutionBegun] != true || !strings.Contains(statusText(cancelled), "after the task had started") {
		t.Fatalf("cancel after expiry: %s, %v, %q", cancelled.Status.State, cancelled.Metadata, statusText(cancelled))
	}
}

func TestCancelBeforeTheAdmittedTurnStarts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		resumed bool
	}{{"first turn", false}, {"resumed turn", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAgentHarness(t, testSender)
			e := &a2asrv.ExecutorContext{TaskID: "task", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("work"))}
			if tc.resumed {
				if _, why := h.svc.wait(t.Context(), e.TaskID, waitingTask{sender: testSender, session: "session", since: time.Now()}); why != "" {
					t.Fatal(why)
				}
				e.StoredTask = &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired}}
			}
			_, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			run, _, why, _ := h.svc.admit(h.svc.life, e, taskSender{peer: testSender}, nil, "work", cancel)
			if run == nil {
				t.Fatal(why)
			}
			// The turn has published working, but has not reached the runtime.
			e.StoredTask = &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
			for ev := range h.svc.Cancel(t.Context(), e) {
				got := ev.(*a2a.TaskStatusUpdateEvent).Metadata[metaExecutionBegun]
				if got != tc.resumed {
					t.Errorf("execution_begun = %v, want %t", got, tc.resumed)
				}
			}
		})
	}
}

func TestAnUnansweredQuestionTimesOut(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	h.svc.answerWait = 50 * time.Millisecond
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	// The task times out when the time to answer is up, not when an
	// answer comes; an answer after that is refused.
	late := h.await(t, task.ID, a2a.TaskStateFailed)
	if terminal(late) != "timeout" || !strings.Contains(statusText(late), "no answer came") {
		t.Fatalf("lapsed task: %q %q", terminal(late), statusText(late))
	}
	if _, err := answer(h.client, task.ID, "", "21"); err == nil {
		t.Fatal("an answer after the timeout was taken")
	}
}

// observedTaskUpdater reports when the fork refuses an update because a
// request still holds the task.
type observedTaskUpdater struct {
	a2asrv.TaskUpdater
	busy chan struct{}
}

func (u observedTaskUpdater) UpdateTask(ctx context.Context, event *a2a.TaskStatusUpdateEvent) (*a2a.Task, error) {
	task, err := u.TaskUpdater.UpdateTask(ctx, event)
	if errors.Is(err, a2asrv.ErrTaskActive) {
		select {
		case u.busy <- struct{}{}:
		default:
		}
	}
	return task, err
}

func TestAnUnansweredQuestionTimesOutDuringARefusedAnswer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fix := newFixture()
	svc, err := newAgentService(dir, fix, dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	busy := make(chan struct{}, 1)
	executor := a2asrv.AgentExecutorFunc(func(ctx context.Context, e *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			for ev, err := range svc.Execute(ctx, e) {
				if e.StoredTask != nil {
					// Expire the wait just as the empty answer is about to
					// publish its refusal. Keep the execution active until
					// the first timeout update has actually been refused.
					svc.mu.Lock()
					svc.expireLocked(e.TaskID)
					svc.mu.Unlock()
					select {
					case <-busy:
					case <-time.After(5 * time.Second):
						t.Error("the timeout did not reach the active answer")
						return
					}
				}
				if !yield(ev, err) {
					return
				}
			}
		}
	})
	store := taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{CallerAuthenticator: a2asrv.NewTaskStoreCallerAuthenticator()})
	requests := a2asrv.NewHandler(executor, a2asrv.WithTaskStore(store), a2asrv.WithCallInterceptors(peerIdentity{tasks: store}))
	svc.updates = observedTaskUpdater{requests.(a2asrv.TaskUpdater), busy}
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(requests))
	t.Cleanup(srv.Close)
	h := &agentHarness{client: a2aClient(t, srv.URL, meshHeaders{"secret", testSender})}
	task := h.send(t, "", "double a number", nil)
	<-fix.prompts
	fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	refused := h.answer(t, task.ID, "", " ")
	if !strings.Contains(statusText(refused), "no text") {
		t.Fatalf("answer was not refused: %s", statusText(refused))
	}
	if got := h.await(t, task.ID, a2a.TaskStateFailed); terminal(got) != "timeout" {
		t.Fatalf("terminal state %q, want timeout", terminal(got))
	}
}

// The agent may ask a few questions, not without end.
func TestTheAgentAsksAtMostMaxQuestions(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "double a number", nil)
	for i := 0; ; i++ {
		<-h.fix.prompts
		h.fix.ask <- "Which number?"
		if i == maxQuestions {
			break
		}
		h.await(t, task.ID, a2a.TaskStateInputRequired)
		waitIdle(t, h.svc)
		h.answer(t, task.ID, "", "I won't say")
	}
	failed := h.await(t, task.ID, a2a.TaskStateFailed)
	if !strings.Contains(statusText(failed), "more than") {
		t.Fatalf("failure: %q", statusText(failed))
	}
}

// The deadline bounds the task's running time over all its turns.
func TestTheDeadlineCoversEveryTurn(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	h.svc.deadline = 300 * time.Millisecond
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	time.Sleep(200 * time.Millisecond)
	h.fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	h.answer(t, task.ID, "", "21")
	<-h.fix.prompts
	start := time.Now()
	timedOut := h.await(t, task.ID, a2a.TaskStateFailed)
	if terminal(timedOut) != "timeout" || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("second turn: %q after %s", terminal(timedOut), time.Since(start))
	}
}

func TestParseTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		message string
		want    turnResult
		err     bool
	}{
		{`{"status":"done","text":" 42 "}`, turnResult{Text: "42", Session: "s"}, false},
		{`{"status":"needs_input","text":"Which number?"}`, turnResult{Text: "Which number?", Question: true, Session: "s"}, false},
		{`{"status":"needs_input","text":" "}`, turnResult{}, true},
		{`{"status":"maybe","text":"x"}`, turnResult{}, true},
		{"plain answer\n", turnResult{Text: "plain answer", Session: "s"}, false},
		{`{"other":"json"}`, turnResult{Text: `{"other":"json"}`, Session: "s"}, false},
		{"", turnResult{}, true},
		{" \n", turnResult{}, true},
		{`{"status":"done","text":""}`, turnResult{Session: "s"}, false},
	} {
		got, err := parseTurn(tc.message, "s")
		if (err != nil) != tc.err || (!tc.err && got != tc.want) {
			t.Errorf("parseTurn(%q) = %+v, %v", tc.message, got, err)
		}
	}
}

// An answer resumes the Codex session with the options `codex exec resume`
// takes: the same configuration, without -C, -s and --color.
func TestCodexRuntimeResumesTheSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, record := fakeCodex(t, dir, fakeOutput{Out: codexThreadStarted, Final: "done"})
	rt := &codexRuntime{command: command, home: filepath.Join(dir, "agent-codex"), def: &agentDefinition{WrittenFor: "codex", ReadOnly: true, Instructions: "x"},
		policy: agentPolicy{OwnerConfig: true}}
	const session = "0199a213-81c0-7800-8aa1-bbab2a035a53"
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "main.go", Session: session}); err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(readRecord(t, record+".args")), "\n")
	if !slices.Equal(args[:2], []string{"exec", "resume"}) || !slices.Equal(args[len(args)-2:], []string{session, "-"}) {
		t.Fatalf("resume arguments: %q", args)
	}
	joined := " " + strings.Join(args, " ") + " "
	for _, avoid := range []string{" -C ", " -s ", " --color "} {
		if strings.Contains(joined, avoid) {
			t.Errorf("resume arguments %q have %q", joined, avoid)
		}
	}
	for _, want := range []string{` sandbox_mode="read-only" `, " --output-schema ", " --json "} {
		if !strings.Contains(joined, want) {
			t.Errorf("resume arguments %q lack %q", joined, want)
		}
	}
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Session: "--last"}); err == nil {
		t.Fatal("resumed a session that is not a session ID")
	}
}

func TestCodexThread(t *testing.T) {
	t.Parallel()
	events := []byte("{\"type\":\"thread.started\",\"thread_id\":\"0199a213-81c0-7800-8aa1-bbab2a035a53\"}\n{\"type\":\"turn.started\"}\n")
	if got := codexThread(events); got != "0199a213-81c0-7800-8aa1-bbab2a035a53" {
		t.Fatalf("thread %q", got)
	}
	if got := codexThread([]byte(`{"type":"thread.started","thread_id":"--last"}`)); got != "" {
		t.Fatalf("thread %q from a malformed id", got)
	}
}

// A wait that has run out ends with a published timeout also when the
// next question finds it before its timer does, and publishing it logs no
// failure.
func TestAnExpiredWaitTimesOutWhenTheNextQuestionFindsIt(t *testing.T) {
	// Not parallel: it captures the process-wide log.
	logged := &syncBuffer{}
	log.SetOutput(logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	h := newAgentHarness(t, testSender)
	first := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, first.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	// The first wait ran out, and its timer has not fired yet.
	h.svc.mu.Lock()
	w := h.svc.waiting[first.ID]
	w.timer.Stop()
	w.since = time.Now().Add(-2 * h.svc.answerWait)
	h.svc.mu.Unlock()
	second := h.send(t, "", "triple a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which one?"
	h.await(t, second.ID, a2a.TaskStateInputRequired)
	lapsed := h.await(t, first.ID, a2a.TaskStateFailed)
	if terminal(lapsed) != "timeout" || !strings.Contains(statusText(lapsed), "no answer came") {
		t.Fatalf("expired wait: %q %q", terminal(lapsed), statusText(lapsed))
	}
	if strings.Contains(logged.String(), "publish the timeout") {
		t.Errorf("the node logged a failure: %s", logged.String())
	}
}

// servedHarness serves svc as the node does (serveAgent), until the
// returned stop, and gives a harness that calls it.
func servedHarness(t *testing.T, svc *agentService, fix *fixture, dir string) (*agentHarness, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	target, done, err := serveAgent(ctx, svc, "helper")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := u.User.Password()
	base := "http://" + u.Host
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return &agentHarness{svc: svc, fix: fix, url: base, dir: dir, client: a2aClient(t, base, meshHeaders{token, testSender})}, stop
}

// An agent served again, as when a change of the node's agents that
// stopped it is taken back, keeps its tasks: one that ended stays as it
// ended, and one that waited for an answer, which nothing can answer any
// more, is cancelled.
func TestAnAgentServedAgainEndsTheQuestionsItLeft(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fix := newFixture()
	svc, err := newAgentService(dir, fix, dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	h, stop := servedHarness(t, svc, fix, dir)
	done := h.send(t, "", "review", nil)
	<-h.fix.prompts
	h.fix.release <- "No findings"
	h.await(t, done.ID, a2a.TaskStateCompleted)
	waitIdle(t, h.svc)
	asked := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, asked.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	// A task that runs as the agent stops (-force) ends with it.
	running := h.send(t, "", "review again", nil)
	<-h.fix.prompts
	stop()

	h, stop = servedHarness(t, svc, fix, dir)
	// The stop ended the question in the task store before the agent was
	// served again.
	if got, err := h.client.GetTask(context.Background(), &a2a.GetTaskRequest{ID: asked.ID}); err != nil || got.Status.State != a2a.TaskStateCanceled {
		t.Fatalf("the question as the agent is served again: %v %v", got, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		task, err := h.client.GetTask(context.Background(), &a2a.GetTaskRequest{ID: running.ID})
		if err != nil {
			t.Fatal(err)
		}
		if task.Status.State.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task that ran as the agent stopped: %s (%s)", task.Status.State, statusText(task))
		}
		time.Sleep(20 * time.Millisecond)
	}
	ended := h.await(t, asked.ID, a2a.TaskStateCanceled)
	if terminal(ended) != "cancelled" || !strings.Contains(statusText(ended), "stopped") {
		t.Fatalf("abandoned question: %q %q", terminal(ended), statusText(ended))
	}
	if got := h.await(t, done.ID, a2a.TaskStateCompleted); caller.DescribeTask(got).Result != "No findings" {
		t.Fatalf("completed task: %+v", caller.DescribeTask(got))
	}

	// Stopped and served again more than once, at once: the next question
	// it leaves ends too.
	waitIdle(t, h.svc)
	again := h.send(t, "", "double another number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which one?"
	h.await(t, again.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	stop()
	_, stop = servedHarness(t, svc, fix, dir)
	stop()
	h, _ = servedHarness(t, svc, fix, dir)
	if got, err := h.client.GetTask(context.Background(), &a2a.GetTaskRequest{ID: again.ID}); err != nil || got.Status.State != a2a.TaskStateCanceled {
		t.Fatalf("the second question: %v %v", got, err)
	}
}

func TestQuestionExpiryQueuesItsEndBeforeRemovingTheWait(t *testing.T) {
	svc, err := newAgentService(t.TempDir(), newFixture(), t.TempDir(), "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		const id a2a.TaskID = "question"
		svc.answerWait = time.Minute
		if _, why := svc.wait(t.Context(), id, waitingTask{session: "session", since: time.Now()}); why != "" {
			t.Fatal(why)
		}
		// Model the timeout callback and shutdown contending for the same lock.
		// Whichever comes next must see the wait or its queued terminal update.
		svc.mu.Lock()
		defer svc.mu.Unlock()
		time.Sleep(svc.answerWait)
		svc.expireLocked(id)
		if svc.waiting[id] != nil {
			t.Error("expired question still waits")
		}
		end, ok := svc.ending[id]
		if !ok || end.state != a2a.TaskStateFailed || end.terminal != "timeout" {
			t.Fatal("expiry removed the wait before queuing its timeout")
		}
	})
}

type interruptedTaskEndUpdater struct {
	attempted chan<- struct{}
}

func (u interruptedTaskEndUpdater) UpdateTask(context.Context, *a2a.TaskStatusUpdateEvent) (*a2a.Task, error) {
	select {
	case u.attempted <- struct{}{}:
	default:
	}
	return nil, context.Canceled
}

func TestServingAgainRetriesAnUnrecordedTimeout(t *testing.T) {
	dir := t.TempDir()
	fix := newFixture()
	svc, err := newAgentService(dir, fix, dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	h, stop := servedHarness(t, svc, fix, dir)
	task := h.send(t, "", "review", nil)
	<-fix.prompts
	fix.ask <- "Which branch?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	waitIdle(t, svc)

	attempted := make(chan struct{}, 1)
	svc.mu.Lock()
	svc.updates = interruptedTaskEndUpdater{attempted: attempted}
	svc.expireLocked(task.ID)
	svc.mu.Unlock()
	select {
	case <-attempted:
	case <-time.After(time.Second):
		t.Fatal("the timeout publisher never called the updater")
	}
	stop()

	h, _ = servedHarness(t, svc, fix, dir)
	if got := h.await(t, task.ID, a2a.TaskStateFailed); terminal(got) != "timeout" {
		t.Fatalf("terminal reason %q, want timeout", terminal(got))
	}
}

func TestInterruptedCallerCancellationSurvivesRollback(t *testing.T) {
	dir := t.TempDir()
	fix := newFixture()
	svc, err := newAgentService(dir, fix, dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	h, stop := servedHarness(t, svc, fix, dir)
	task := h.send(t, "", "review", nil)
	<-fix.prompts
	fix.ask <- "Which branch?"
	waiting := h.await(t, task.ID, a2a.TaskStateInputRequired)

	svc.mu.Lock()
	svc.updates = interruptedTaskEndUpdater{}
	svc.mu.Unlock()
	execCtx := &a2asrv.ExecutorContext{TaskID: task.ID, ContextID: task.ContextID, StoredTask: waiting}
	// The cancellation request cannot deliver the result to its store.
	svc.Cancel(t.Context(), execCtx)(func(a2a.Event, error) bool { return false })
	stop()

	h, _ = servedHarness(t, svc, fix, dir)
	if got := h.await(t, task.ID, a2a.TaskStateCanceled); !strings.Contains(statusText(got), "after the task had started") {
		t.Fatalf("cancellation message %q", statusText(got))
	}
}

func TestDiscardedQuestionQueuesCancellation(t *testing.T) {
	dir := t.TempDir()
	fix := newFixture()
	svc, err := newAgentService(dir, fix, dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	discarded := make(chan struct{})
	executor := a2asrv.AgentExecutorFunc(func(ctx context.Context, e *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			for ev, err := range svc.Execute(ctx, e) {
				if status, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && status.Status.State == a2a.TaskStateInputRequired {
					break
				}
				if !yield(ev, err) {
					return
				}
			}
			close(discarded)
		}
	})
	store := taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{CallerAuthenticator: a2asrv.NewTaskStoreCallerAuthenticator()})
	requests := a2asrv.NewHandler(executor, a2asrv.WithTaskStore(store), a2asrv.WithCallInterceptors(peerIdentity{tasks: store}))
	svc.updates = interruptedTaskEndUpdater{}
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(requests))
	t.Cleanup(srv.Close)
	h := &agentHarness{client: a2aClient(t, srv.URL, meshHeaders{"secret", testSender})}
	task := h.send(t, "", "review", nil)
	<-fix.prompts
	fix.ask <- "Which branch?"
	select {
	case <-discarded:
	case <-time.After(time.Second):
		t.Fatal("the question did not reach the executor consumer")
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.waiting[task.ID] != nil {
		t.Error("the discarded question is still waiting")
	}
	if end := svc.ending[task.ID]; end == nil || end.state != a2a.TaskStateCanceled {
		t.Fatal("discarding the question removed the wait without a queued cancellation")
	}
}

// A request the agent's listener accepted just before the agent stopped
// runs on its own, apart from its connection: when it reaches admission
// after the agent was served again (a reload taken back), it is refused and
// never reaches the runtime, while a request to the new listener runs.
func TestARequestOfAStoppedListenerDoesNotRunWhenServedAgain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fix := newFixture()
	svc, err := newAgentService(dir, fix, dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	_, stop := servedHarness(t, svc, fix, dir)
	svc.mu.Lock()
	accepted := servedExecutor{svc, svc.life}
	svc.mu.Unlock()
	stop()
	h, _ := servedHarness(t, svc, fix, dir)

	execCtx := &a2asrv.ExecutorContext{
		Message:       a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("review")),
		TaskID:        "paused",
		ContextID:     "ctx",
		ServiceParams: a2asrv.NewServiceParams(map[string][]string{api.HeaderPeerID: {testSender}}),
	}
	var last a2a.Event
	for ev, err := range accepted.Execute(context.Background(), execCtx) {
		if err != nil {
			t.Fatal(err)
		}
		last = ev
	}
	status, ok := last.(*a2a.TaskStatusUpdateEvent)
	if !ok || status.Status.State != a2a.TaskStateRejected {
		t.Fatalf("the stopped listener's request ended with %#v", last)
	}
	select {
	case prompt := <-fix.prompts:
		t.Fatalf("the stopped listener's request reached the runtime: %v", prompt)
	default:
	}

	task := h.send(t, "", "review", nil)
	<-fix.prompts
	fix.release <- "No findings"
	h.await(t, task.ID, a2a.TaskStateCompleted)
}

// A task waiting for an answer is work: a node does not stop idle while
// the task can still resume, and stops once it ends.
func TestAWaitingTaskKeepsTheNodeFromStoppingIdle(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	gate := newWorkGate(time.Now())
	h.svc.gate = gate
	task := h.send(t, "", "double a number", nil)
	<-h.fix.prompts
	h.fix.ask <- "Which number?"
	h.await(t, task.ID, a2a.TaskStateInputRequired)
	waitIdle(t, h.svc)
	if gate.stopIfIdle(time.Millisecond, time.Now().Add(time.Hour)) {
		t.Fatal("stopped idle with a task waiting for an answer")
	}
	h.answer(t, task.ID, "", "21")
	<-h.fix.prompts
	h.fix.release <- "42"
	h.await(t, task.ID, a2a.TaskStateCompleted)
	waitIdle(t, h.svc)
	deadline := time.Now().Add(5 * time.Second)
	for !gate.stopIfIdle(time.Millisecond, time.Now().Add(time.Hour)) {
		if time.Now().After(deadline) {
			t.Fatal("the node did not become idle after the task ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
