package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

const testSender = "12D3KooWGPMbCHEiW61Swz3L4HP7LpdoeVqMMo7p3ycHKWFnybQS"

// fixture is a deterministic runtime in place of Codex: each run reports the request it got and waits on release, or on
// ask for a question, or returns err. Each task's session is "session-" and the text of its first request.
type fixture struct {
	prompts chan taskRequest
	release chan string
	ask     chan string
	// steps are progress lines the run reports before it ends.
	steps chan string
	err   error
	// usage is the tokens each run reports, with its result or err.
	usage *turnUsage
}

func newFixture() *fixture {
	return &fixture{prompts: make(chan taskRequest, 4), release: make(chan string, 4), ask: make(chan string, 4), steps: make(chan string, 4)}
}

func (f *fixture) Describe(card *a2a.AgentCard) { card.Description = "fixture" }

func (f *fixture) Run(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	f.prompts <- req
	if f.err != nil {
		return turnResult{Usage: f.usage}, f.err
	}
	session := req.Session
	if session == "" {
		session = "session-" + req.Text
	}
	for {
		select {
		case step := <-f.steps:
			req.progress(step)
		case out := <-f.release:
			return turnResult{Text: out, Session: session, Usage: f.usage}, nil
		case q := <-f.ask:
			return turnResult{Text: q, Question: true, Session: session, Usage: f.usage}, nil
		case <-ctx.Done():
			return turnResult{}, ctx.Err()
		}
	}
}

// meshHeaders stands in for the node: it sends the backend credential and
// stamps the authenticated sender, as the mesh ingress does.
type meshHeaders struct {
	token, sender string
}

func (m meshHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+m.token)
	if m.sender != "" {
		r.Header.Set("X-Peer-Id", m.sender)
	}
	return http.DefaultTransport.RoundTrip(r)
}

type agentHarness struct {
	svc    *agentService
	fix    *fixture
	url    string
	client *a2aclient.Client
	dir    string
}

func newAgentHarness(t *testing.T, sender string) *agentHarness {
	t.Helper()
	return newAgentHarnessIn(t, sender, t.TempDir())
}

// newAgentHarnessIn starts an agent service whose directory and node data
// directory are dir, as a node started again on the same data would.
func newAgentHarnessIn(t *testing.T, sender, dir string) *agentHarness {
	t.Helper()
	return newAgentHarnessWith(t, sender, dir, func(*agentService) {})
}

// newAgentHarnessWith is newAgentHarnessIn with an agent service that set
// changes before it serves.
func newAgentHarnessWith(t *testing.T, sender, dir string, set func(*agentService)) *agentHarness {
	t.Helper()
	fix := newFixture()
	svc, err := newAgentService(dir, fix, dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	set(svc)
	srv := httptest.NewServer(svc.handler("codex", "secret"))
	t.Cleanup(srv.Close)
	return &agentHarness{svc: svc, fix: fix, url: srv.URL, dir: dir, client: a2aClient(t, srv.URL, meshHeaders{"secret", sender})}
}

// as is a client of the same agent that the node delivers for sender.
func (h *agentHarness) as(t *testing.T, sender string) *a2aclient.Client {
	return a2aClient(t, h.url, meshHeaders{"secret", sender})
}

// asTask is a client of the same agent that the node delivers for sender
// with a token for task: the name of the token's task rule.
func (h *agentHarness) asTask(t *testing.T, sender, task string) *a2aclient.Client {
	return a2aClient(t, h.url, withTask{meshHeaders{"secret", sender}, task})
}

type withTask struct {
	next http.RoundTripper
	task string
}

func (w withTask) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Mesh-Task", w.task)
	return w.next.RoundTrip(r)
}

func a2aClient(t *testing.T, url string, rt http.RoundTripper) *a2aclient.Client {
	t.Helper()
	c, err := a2aclient.NewFromEndpoints(context.Background(),
		[]*a2a.AgentInterface{a2a.NewAgentInterface(url, a2a.TransportProtocolJSONRPC)},
		a2aclient.WithJSONRPCTransport(&http.Client{Transport: rt}))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (h *agentHarness) send(t *testing.T, id, text string, meta map[string]any) *a2a.Task {
	t.Helper()
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	if id != "" {
		msg.ID = id
	}
	msg.Metadata = meta
	res, err := h.client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		t.Fatal(err)
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		t.Fatalf("got %T, want a task", res)
	}
	return task
}

// await polls until the task reaches want.
func (h *agentHarness) await(t *testing.T, id a2a.TaskID, want a2a.TaskState) *a2a.Task {
	t.Helper()
	return h.awaitWith(t, h.client, id, want)
}

// awaitWith waits as await does, as the sender of client.
func (h *agentHarness) awaitWith(t *testing.T, client *a2aclient.Client, id a2a.TaskID, want a2a.TaskState) *a2a.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		task, err := client.GetTask(context.Background(), &a2a.GetTaskRequest{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if task.Status.State == want {
			return task
		}
		if task.Status.State.Terminal() || time.Now().After(deadline) {
			t.Fatalf("task %s: state %s (%s), want %s", id, task.Status.State, statusText(task), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func statusText(task *a2a.Task) string {
	if task.Status.Message == nil {
		return ""
	}
	return messageText(task.Status.Message)
}

func terminal(task *a2a.Task) string {
	s, _ := task.Metadata[metaTerminal].(string)
	return s
}

func TestTaskCompletes(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "Review the uncommitted changes", nil)
	req := <-h.fix.prompts
	h.fix.release <- "main.go:3: unchecked error"
	done := h.await(t, task.ID, a2a.TaskStateCompleted)

	if terminal(done) != "completed" || caller.DescribeTask(done).Result != "main.go:3: unchecked error" {
		t.Fatalf("result: %+v", caller.DescribeTask(done))
	}
	// Provenance survives into the task and to the runtime.
	if done.Metadata[metaSender] != testSender || req.Sender != testSender || req.Text != "Review the uncommitted changes" || req.Session != "" {
		t.Fatalf("sender or request lost: %v / %+v", done.Metadata, req)
	}
}

func TestRuntimeFailureIsATerminalState(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	h.fix.err = errors.New("codex exited 1")
	task := h.send(t, "", "review", nil)
	done := h.await(t, task.ID, a2a.TaskStateFailed)
	if terminal(done) != "failed" || !strings.Contains(statusText(done), "codex exited 1") {
		t.Fatalf("failed task: %s %q", terminal(done), statusText(done))
	}
}

// A task that fails on an empty question says so by a code, which a
// caller tells apart from any other failure, whatever its message quotes.
func TestEmptyQuestionFailureCode(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"empty question":     {fmt.Errorf("codex: %w", errEmptyQuestion), caller.FailureEmptyQuestion},
		"quoting the phrase": {fmt.Errorf("status %q", errEmptyQuestion.Error()), ""},
	} {
		h := newAgentHarness(t, testSender)
		h.fix.err = c.err
		task := h.send(t, "", "review", nil)
		done := h.await(t, task.ID, a2a.TaskStateFailed)
		if got := caller.DescribeTask(done).Failure; got != c.want {
			t.Fatalf("%s: failure %q, want %q", name, got, c.want)
		}
	}
}

func TestTaskTimesOut(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	h.svc.deadline = 100 * time.Millisecond
	task := h.send(t, "", "review", nil)
	done := h.await(t, task.ID, a2a.TaskStateFailed)
	if terminal(done) != "timeout" {
		t.Fatalf("terminal %q, want timeout (%s)", terminal(done), statusText(done))
	}
}

func TestCancelReportsWhetherTheTaskHadBegun(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "review", nil)
	<-h.fix.prompts
	h.await(t, task.ID, a2a.TaskStateWorking)
	cancelled, err := h.client.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Status.State != a2a.TaskStateCanceled || cancelled.Metadata[metaExecutionBegun] != true {
		t.Fatalf("cancel: %s %v", cancelled.Status.State, cancelled.Metadata)
	}
	// The slot is free again once the run has stopped.
	waitIdle(t, h.svc)
	next := h.send(t, "", "review again", nil)
	<-h.fix.prompts
	h.fix.release <- "No findings"
	h.await(t, next.ID, a2a.TaskStateCompleted)
}

func TestOneTaskAtATime(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	first := h.send(t, "", "review", nil)
	<-h.fix.prompts
	second := h.send(t, "", "another review", nil)
	busy := h.await(t, second.ID, a2a.TaskStateRejected)
	if !strings.Contains(statusText(busy), "already running") {
		t.Fatalf("busy: %q", statusText(busy))
	}
	h.fix.release <- "No findings"
	h.await(t, first.ID, a2a.TaskStateCompleted)
}

func TestARetriedMessageIsNotRunTwice(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	first := h.send(t, "m-1", "review", nil)
	<-h.fix.prompts
	h.fix.release <- "No findings"
	h.await(t, first.ID, a2a.TaskStateCompleted)

	retry := h.send(t, "m-1", "review", nil)
	dup := h.await(t, retry.ID, a2a.TaskStateRejected)
	if dup.Metadata[metaDuplicateOf] != string(first.ID) {
		t.Fatalf("duplicate: %v", dup.Metadata)
	}
	select {
	case p := <-h.fix.prompts:
		t.Fatalf("the retry ran the task again: %+v", p)
	default:
	}
}

// The delegation depth comes from the token the request came with: one
// that names a deeper task is refused, and one whose depth cannot be read
// does not authenticate.
func TestRefusedRequests(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	tooDeep := h.asTask(t, testSender, fmt.Sprintf("agentiscale-task/%d/t-1", maxDelegationDepth+1))
	res, err := tooDeep.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("review")), Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		t.Fatal(err)
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		t.Fatalf("send: %T", res)
	}
	done := h.awaitWith(t, tooDeep, task.ID, a2a.TaskStateRejected)
	if !strings.Contains(statusText(done), "delegation depth") {
		t.Fatalf("got %q", statusText(done))
	}
	// What the message says of its depth does not count.
	h.send(t, "", "review", map[string]any{"agentiscale.delegation_depth": maxDelegationDepth + 1})
	if p := <-h.fix.prompts; p.Text != "review" {
		t.Fatalf("prompt %+v", p)
	}
	h.fix.release <- "done"
	for _, name := range []string{"agentiscale-task/x/t-1", "agentiscale-task/-1/t-1", "agentiscale-task/01/t-1", "agentiscale-task/1", "agentiscale-task/1/"} {
		_, err := h.asTask(t, testSender, name).SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("review"))})
		if !errors.Is(err, a2a.ErrUnauthenticated) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	select {
	case p := <-h.fix.prompts:
		t.Fatalf("a refused task ran: %+v", p)
	default:
	}
}

func TestSenderOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		peer, task string
		want       taskSender
		bad        bool
	}{
		{peer: "p", want: taskSender{peer: "p"}},
		{peer: "p", task: "agentiscale-task/1/t-1", want: taskSender{peer: "p", task: "agentiscale-task/1/t-1", depth: 1}},
		{peer: "p", task: "agentiscale-task/0/a/b", want: taskSender{peer: "p", task: "agentiscale-task/0/a/b"}},
		// Narrowed by other means than a hosted agent's: a person's.
		{peer: "p", task: "review", want: taskSender{peer: "p", task: "review"}},
		{peer: "p", task: "agentiscale-task/+1/t-1", bad: true},
		{task: "agentiscale-task/1/t-1", bad: true},
	} {
		params := a2asrv.NewServiceParams(map[string][]string{"x-peer-id": {tc.peer}, "x-mesh-task": {tc.task}})
		got, err := senderOf(params)
		if tc.bad != (err != nil) || got != tc.want {
			t.Errorf("%q %q: %+v %v", tc.peer, tc.task, got, err)
		}
	}
	if name, err := taskClaim(1, "t-1"); err != nil || name != "agentiscale-task/1/t-1" {
		t.Errorf("claim: %q %v", name, err)
	}
	for _, id := range []a2a.TaskID{"", "a b", a2a.TaskID(strings.Repeat("a", 120))} {
		if _, err := taskClaim(1, id); err == nil {
			t.Errorf("claim for %q", id)
		}
	}
}

// A request the node did not stamp with an authenticated sender did not come
// through the mesh, and is refused before it becomes a task.
func TestARequestWithoutASenderIsRefused(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, "")
	_, err := h.client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("review"))})
	if !errors.Is(err, a2a.ErrUnauthenticated) {
		t.Fatalf("send without a sender: %v", err)
	}
}

// Another peer of the network that learns a task ID can neither read the
// task's result nor cancel it.
func TestTasksBelongToTheirSender(t *testing.T) {
	t.Parallel()
	const other = "12D3KooWRBy97UB99e3J6hiPesre1MZeuNQvfan4gBziswrRJsNK"
	h := newAgentHarness(t, testSender)
	task := h.send(t, "", "review", nil)
	<-h.fix.prompts
	intruder := h.as(t, other)
	if _, err := intruder.GetTask(context.Background(), &a2a.GetTaskRequest{ID: task.ID}); !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Fatalf("another peer got the task: %v", err)
	}
	if _, err := intruder.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: task.ID}); !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Fatalf("another peer cancelled the task: %v", err)
	}
	// Nor can it follow the running task's events.
	for ev, err := range intruder.SubscribeToTask(context.Background(), &a2a.SubscribeToTaskRequest{ID: task.ID}) {
		if !errors.Is(err, a2a.ErrTaskNotFound) {
			t.Fatalf("another peer subscribed to the task: %T %v", ev, err)
		}
		break
	}
	h.fix.release <- "No findings"
	done := h.await(t, task.ID, a2a.TaskStateCompleted)
	if _, err := intruder.GetTask(context.Background(), &a2a.GetTaskRequest{ID: done.ID}); !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Fatalf("another peer got the result: %v", err)
	}
}

// A task a hosted agent sent is its task's, by the token it came with: not
// the node's, nor another task's on the same node, and the hosted agent's
// token does not reach the node's tasks.
func TestTasksBelongToTheTaskThatSentThem(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	ctx := context.Background()
	mine := h.asTask(t, testSender, "agentiscale-task/1/t-1")
	res, err := mine.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("review")), Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		t.Fatal(err)
	}
	sent := res.(*a2a.Task)
	<-h.fix.prompts
	for name, other := range map[string]*a2aclient.Client{
		"the node":              h.client,
		"another task":          h.asTask(t, testSender, "agentiscale-task/1/t-2"),
		"another node's task":   h.asTask(t, "12D3KooWRBy97UB99e3J6hiPesre1MZeuNQvfan4gBziswrRJsNK", "agentiscale-task/1/t-1"),
		"the task at any depth": h.asTask(t, testSender, "agentiscale-task/0/t-1"),
	} {
		if _, err := other.GetTask(ctx, &a2a.GetTaskRequest{ID: sent.ID}); !errors.Is(err, a2a.ErrTaskNotFound) {
			t.Fatalf("%s got the task: %v", name, err)
		}
		if _, err := other.CancelTask(ctx, &a2a.CancelTaskRequest{ID: sent.ID}); !errors.Is(err, a2a.ErrTaskNotFound) {
			t.Fatalf("%s cancelled the task: %v", name, err)
		}
	}
	h.fix.release <- "done"
	h.awaitWith(t, mine, sent.ID, a2a.TaskStateCompleted)
	own := h.send(t, "", "review", nil)
	<-h.fix.prompts
	if _, err := mine.GetTask(ctx, &a2a.GetTaskRequest{ID: own.ID}); !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Fatalf("a hosted agent got the node's task: %v", err)
	}
	h.fix.release <- "done"
	h.await(t, own.ID, a2a.TaskStateCompleted)
}

// The record of delivered requests outlives the node: a retry of a request
// that ran before a restart is refused, not run again. Message
// IDs belong to their sender, so another peer's message with the same ID
// still runs.
func TestARetryAfterARestartIsNotRunTwice(t *testing.T) {
	t.Parallel()
	const other = "12D3KooWRBy97UB99e3J6hiPesre1MZeuNQvfan4gBziswrRJsNK"
	dir := t.TempDir()
	h := newAgentHarnessIn(t, testSender, dir)
	first := h.send(t, "m-1", "review", nil)
	<-h.fix.prompts
	h.fix.release <- "No findings"
	h.await(t, first.ID, a2a.TaskStateCompleted)

	restarted := newAgentHarnessIn(t, testSender, dir)
	retry := restarted.send(t, "m-1", "review", nil)
	dup := restarted.await(t, retry.ID, a2a.TaskStateRejected)
	if dup.Metadata[metaDuplicateOf] != string(first.ID) {
		t.Fatalf("retry after restart: %v (%s)", dup.Metadata, statusText(dup))
	}
	select {
	case p := <-restarted.fix.prompts:
		t.Fatalf("the retry ran the task again: %+v", p)
	default:
	}

	otherPeer := restarted.as(t, other)
	res, err := otherPeer.SendMessage(context.Background(), &a2a.SendMessageRequest{
		Message: &a2a.Message{ID: "m-1", Role: a2a.MessageRoleUser, Parts: []*a2a.Part{a2a.NewTextPart("review")}},
		Config:  &a2a.SendMessageConfig{ReturnImmediately: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p := <-restarted.fix.prompts; p.Sender != other {
		t.Fatalf("ran for %s, want %s", p.Sender, other)
	}
	restarted.fix.release <- "No findings"
	_ = res
}

// Only the node, holding the backend credential, can reach the agent: another
// local process cannot call it directly and claim a sender.
func TestAgentNeedsTheNodeCredential(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	for _, token := range []string{"", "wrong"} {
		if code := get(t, h.url+"/.well-known/agent-card.json", token); code != http.StatusUnauthorized {
			t.Fatalf("card with token %q: %d", token, code)
		}
	}
	impostor := a2aClient(t, h.url, meshHeaders{"wrong", testSender})
	_, err := impostor.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("review"))})
	if err == nil {
		t.Fatal("a call without the node credential was accepted")
	}
}

func TestCodexRuntimeIsReadOnlyAndUnconfigured(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	codex, record := fakeCodex(t, dir, fakeOutput{Out: codexThreadStarted, Final: "No findings"})
	skill := filepath.Join(dir, ".agents", "skills", "x", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("---\nname: x\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := (&codexRuntime{command: codex, home: filepath.Join(dir, "agent-codex")}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review main.go"})
	if err != nil || out.Text != "No findings" {
		t.Fatalf("run: %q, %v", out.Text, err)
	}
	b, _ := os.ReadFile(record + ".args")
	args := " " + strings.ReplaceAll(string(b), "\n", " ")
	for _, want := range []string{" exec ", " --ignore-user-config ", " --skip-git-repo-check ", ` approval_policy="never" `,
		// No AGENTS.md from the checkout, none of the owner's variables in
		// commands, and reads confined to dir.
		" project_doc_max_bytes=0 ", ` shell_environment_policy.inherit="core" `,
		" skills.include_instructions=false ", " skills.bundled.enabled=false ", ` skills.config=[{path="` + skill + `", enabled=false}`,
		` default_permissions="agentiscale-read-only" `,
		// Web search serves the index only, never a live fetch (RT-CFG-7).
		` web_search="cached" `,
		// The fake Codex is installed in dir, which it may read.
		` permissions.agentiscale-read-only={extends=":read-only", filesystem={":root"="deny", ":minimal"="read", ":workspace_roots"="read", ` + tomlString(codexInstallDir(codex)) + `="read", "` + filepath.Join(dir, "agent-codex") + `"="deny"}} `,
		" -C " + dir + " "} {
		if !strings.Contains(args, want) {
			t.Errorf("codex arguments %q lack %q", args, want)
		}
	}
	// The run has the agent's own CODEX_HOME and HOME, not the owner's.
	env := "\n" + readRecord(t, record+".env")
	if !strings.Contains(env, "\nCODEX_HOME="+filepath.Join(dir, "agent-codex")+"\n") || !strings.Contains(env, "\nHOME="+filepath.Join(dir, "agent-codex", "home")+"\n") {
		t.Errorf("CODEX_HOME and HOME: %q", env)
	}
	// The request reaches Codex on stdin, framed as untrusted data with its
	// authenticated sender.
	p := readRecord(t, record+".prompt")
	for _, want := range []string{"permissions and approval rules", "Make changes only when", "from node " + testSender, "<request>\nReview main.go\n</request>"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt on stdin %q lacks %q", p, want)
		}
	}
}

// With the owner's policy on, the checkout's instruction files and skills
// load as in any Codex run in it; the rest of the isolation stays.
func TestCodexRuntimePolicyLoadsTheCheckoutsGuidance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	codex, record := fakeCodex(t, dir, fakeOutput{Out: codexThreadStarted, Final: "No findings"})
	for _, tc := range []struct {
		policy      agentPolicy
		want, avoid []string
	}{
		{agentPolicy{DirInstructions: true}, []string{" skills.include_instructions=false "}, []string{" project_doc_max_bytes=0 "}},
		{agentPolicy{DirSkills: true}, []string{" project_doc_max_bytes=0 "}, []string{" skills."}},
		{agentPolicy{DirInstructions: true, DirSkills: true}, nil, []string{" project_doc_max_bytes=0 ", " skills."}},
	} {
		rt := &codexRuntime{command: codex, home: filepath.Join(dir, "agent-codex"), policy: tc.policy}
		if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review"}); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(record + ".args")
		args := " " + strings.ReplaceAll(string(b), "\n", " ")
		for _, want := range append(tc.want, " --ignore-user-config ", ` shell_environment_policy.inherit="core" `, ` default_permissions="agentiscale-read-only" `) {
			if !strings.Contains(args, want) {
				t.Errorf("%+v: codex arguments %q lack %q", tc.policy, args, want)
			}
		}
		for _, avoid := range tc.avoid {
			if strings.Contains(args, avoid) {
				t.Errorf("%+v: codex arguments %q have %q", tc.policy, args, avoid)
			}
		}
	}
}

// `up` keeps CODEX_HOME for the service only when the agent uses the
// owner's configuration and it is set.
func TestAgentOwnerEnv(t *testing.T) {
	t.Setenv("CODEX_HOME", "/Users/owner/codex")
	if got := agentOwnerEnv("codex", agentPolicy{OwnerConfig: true}); len(got) != 1 || got[0] != "CODEX_HOME=/Users/owner/codex" {
		t.Errorf("owner config: %q", got)
	}
	if got := agentOwnerEnv("codex", agentPolicy{}); got != nil {
		t.Errorf("own config: %q", got)
	}
	t.Setenv("CODEX_HOME", "")
	if got := agentOwnerEnv("codex", agentPolicy{OwnerConfig: true}); got != nil {
		t.Errorf("unset: %q", got)
	}
}

func get(t *testing.T, url, token string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func waitIdle(t *testing.T, s *agentService) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		idle := s.current == nil
		s.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the review run did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A failed run reports the lines that say why, not only its last line,
// which for Codex is the token count.
func TestFailureLinesKeepTheError(t *testing.T) {
	t.Parallel()
	out := "OpenAI Codex v0.144.1\nworkdir: /repo\nERROR: stream disconnected\nthinking\ntokens used\n45,312\n"
	if got := failureLines(out, 3); got != "ERROR: stream disconnected" {
		t.Fatalf("got %q", got)
	}
	if got := failureLines("a\nb\nc\nd\n", 3); got != "b | c | d" {
		t.Fatalf("got %q", got)
	}
}

// The Codex install a run may read never widens to the home directory or a
// shared prefix, where remotely prompted commands could read credentials.
func TestCodexInstallDirStaysNarrow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	exe := func(parts ...string) string {
		p := filepath.Join(append([]string{home}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeExecutable(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	real := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r }
	for _, tc := range []struct{ path, want string }{
		// A binary in ~/bin: the bin directory, not the home it sits in.
		{exe("bin", "codex"), filepath.Join(home, "bin")},
		// A binary directly in the home directory: nothing.
		{exe("codex"), ""},
		// A release directory: that release.
		{exe(".codex", "packages", "standalone", "releases", "1.0", "codex"), filepath.Join(home, ".codex", "packages", "standalone", "releases", "1.0")},
		// A release with its own bin: the release.
		{exe("opt", "codex-1.0", "bin", "codex"), filepath.Join(home, "opt", "codex-1.0")},
		// npm: the node_modules directory with the native package.
		{exe(".npm-global", "lib", "node_modules", "@openai", "codex", "bin", "codex.js"), filepath.Join(home, ".npm-global", "lib", "node_modules")},
	} {
		want := tc.want
		if want != "" {
			want = real(want)
		}
		if got := codexInstallDir(tc.path); got != want {
			t.Errorf("codexInstallDir(%s) = %q, want %q", tc.path, got, want)
		}
	}
	for _, dir := range []string{"/", "/usr", "/usr/local", "/opt/homebrew", "/home", home, filepath.Dir(home)} {
		if !tooBroad(dir) {
			t.Errorf("tooBroad(%s) = false", dir)
		}
	}
	// A home reached through a symlink, as macOS's /var is /private/var.
	link := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	for _, dir := range []string{link, home, filepath.Dir(home)} {
		if !tooBroad(dir) {
			t.Errorf("tooBroad(%s) = false with HOME %s", dir, link)
		}
	}
}

// The agent directory and the node's data directory must not overlap: the
// agent's commands read the agent directory, and the data directory holds the
// node's key and the agent's sign-in.
func TestAgentDirKeepsApartFromTheDataDir(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	other := t.TempDir()
	link := filepath.Join(other, "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		agentDir, dataDir string
		ok                bool
	}{
		{repo, other, true},
		{repo, filepath.Join(repo, ".agentiscale"), false},
		{repo, repo, false},
		{filepath.Join(other, "data", "src"), filepath.Join(other, "data"), false},
		{link, filepath.Join(repo, "state"), false},
		{repo, filepath.Join(other, "repo-sibling"), true},
	} {
		if err := agentDirApart(tc.agentDir, tc.dataDir); (err == nil) != tc.ok {
			t.Errorf("agentDirApart(%s, %s) = %v, want ok %v", tc.agentDir, tc.dataDir, err, tc.ok)
		}
	}
}

// A generated API token is readable by its owner only, even when an empty
// token file with looser permissions was there before.
func TestGeneratedAPITokenIsPrivate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "api-token")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	token, err := apiTokenFor(config{dataDir: dir})
	if err != nil || token == "" {
		t.Fatalf("apiTokenFor: %q, %v", token, err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("api-token mode %v, want 0600", fi.Mode().Perm())
	}
	if again, _ := apiTokenFor(config{dataDir: dir}); again != token {
		t.Errorf("second start: token %q, want %q", again, token)
	}
}

// With the owner's configuration, CODEX_API_KEY signs Codex in for a node
// run from the owner's shell; `up` stores it for the background service,
// which does not get it, and refuses to install a service that would lack it.
func TestCodexAPIKeyWithTheOwnersConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("CODEX_API_KEY", "owner-key")
	codex := filepath.Join(home, "codex")
	if err := writeExecutable(codex, []byte("#!/bin/sh\necho codex-cli 0.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	owner := agentPolicy{OwnerConfig: true}
	if !codexEnvSignedIn(owner) || codexEnvSignedIn(agentPolicy{}) {
		t.Error("CODEX_API_KEY must count with the owner's configuration only")
	}
	if _, err := newCodexRuntime(codex, t.TempDir(), atNone(owner), nil); err != nil {
		t.Errorf("owner's config with CODEX_API_KEY: %v", err)
	}
	if _, err := newCodexRuntime(codex, t.TempDir(), atNone(agentPolicy{}), nil); err == nil {
		t.Error("the agent's own config took the node's CODEX_API_KEY as its sign-in")
	}
	cmd, shown, err := codexLogin(context.Background(), codex, t.TempDir(), owner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cmd.Args[1:], " ") != "login --with-api-key" || cmd.Stdin == nil || !strings.HasPrefix(shown, "printenv CODEX_API_KEY | ") {
		t.Errorf("login %q, shown %q", cmd.Args, shown)
	}

	repo := t.TempDir()
	dataDir := t.TempDir()
	c := agentConfig{Runtime: "codex", Dir: repo, Command: codex}
	c.setPolicy(owner)
	if err := checkAgent(t.Context(), &c, dataDir, false, nil); err != nil {
		t.Errorf("foreground: %v", err)
	}
	if err := checkAgent(t.Context(), &c, dataDir, true, nil); err == nil || !strings.Contains(err.Error(), "login --with-api-key") {
		t.Errorf("service without a stored sign-in: %v", err)
	}
	write(t, filepath.Join(home, ".codex", "auth.json"), "{}")
	if err := checkAgent(t.Context(), &c, dataDir, true, nil); err != nil {
		t.Errorf("service with a stored sign-in: %v", err)
	}
	// The name is checked before anything is set up, by the registry's rule.
	c.Name = strings.Repeat("a", 64)
	if err := checkAgent(t.Context(), &c, dataDir, true, nil); err == nil || !strings.Contains(err.Error(), "agent name") {
		t.Errorf("a 64-character name: %v", err)
	}
	c.Name = strings.Repeat("a", 63)
	if err := checkAgent(t.Context(), &c, dataDir, true, nil); err != nil {
		t.Errorf("a 63-character name: %v", err)
	}
}

// The owner's description replaces the runtime's on the card.
func TestCardDescription(t *testing.T) {
	t.Parallel()
	s := &agentService{rt: &fixture{}}
	if got := s.card("codex").Description; got != "fixture" {
		t.Errorf("runtime's description: %q", got)
	}
	s.description = "Answers questions about the code"
	if got := s.card("codex"); got.Description != s.description || got.Name != "codex" {
		t.Errorf("owner's description: %+v", got)
	}
}

// Each agent of a node needs a name of its own. (Agents may differ in the
// owner's configuration: TestAgentsRunWithTheirOwnCodexHome.)
func TestNewAgentsRefusesClashes(t *testing.T) {
	dir := t.TempDir()
	same := config{dataDir: dir, agents: []agentConfig{{Runtime: "codex", Name: "helper", Dir: t.TempDir()}, {Runtime: "claude", Name: "helper", Dir: t.TempDir()}}}
	if _, err := newAgents(t.Context(), &same, testEgress(t)); err == nil || !strings.Contains(err.Error(), "name of its own") {
		t.Fatalf("two agents named helper: %v", err)
	}
}

// Each agent keeps its own state, such as its delivery record, in a
// directory of its own under the node's.
func TestAgentsKeepDeliveriesApart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seen := map[string]bool{}
	for _, name := range []caller.AgentName{"helper", "writer", "Helper", "helper.team"} {
		svc, err := newAgentService(t.TempDir(), newFixture(), dir, name, string(name))
		if err != nil {
			t.Fatal(err)
		}
		state := filepath.Dir(svc.delivered.path)
		if filepath.Dir(state) != filepath.Join(dir, "agents") || seen[strings.ToLower(state)] {
			t.Fatalf("service name %q selected aliased or nested state directory %q", name, state)
		}
		seen[strings.ToLower(state)] = true
		if fi, err := os.Stat(state); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("state of %s: %v %v", name, fi, err)
		}
		if id, ok := svc.delivered.first("sender", "message"); ok {
			t.Fatalf("service %q found another service's delivery %q", name, id)
		}
		if err := svc.delivered.record("sender", "message", a2a.TaskID(name)); err != nil {
			t.Fatal(err)
		}
	}
}

// An agent's name is a plain DNS name, so that no shell reads any of it as
// syntax when the name is pasted into a command.
func TestAgentNameRule(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"codex", "release.bot", "x_y", "Reviewer", "a-1.b-2", "a_", strings.Repeat("a", 63)} {
		if err := agentNameError(name); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
	}
	for _, name := range []string{"", "release.bot.", "bot-", "bot-.x", "bot/x", "bot/$(id)", `a/b\'c`, "*", "*.x", "x.*", "a b", "a;b", "-a", ".a", "a..b", "a.._", strings.Repeat("a", 64), strings.Repeat("a.", 127) + "a"} {
		if err := agentNameError(name); err == nil {
			t.Errorf("%q taken", name)
		}
	}
}

// A task that says it comes from a trigger starts only on an agent its
// node lets take trigger events, and only when it names that agent's ID:
// the agent itself checks, so no task reaches an agent that took the name
// of the one it was sent to.
func TestTriggerTasksNeedTheAgentToTakeThem(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	h.svc.id = "uid-1"
	trigger := func(id any) map[string]any {
		return map[string]any{caller.TriggerMetadataKey: "github:acme/app", caller.TriggerAgentMetadataKey: id}
	}
	task := h.send(t, "", "review", trigger("uid-1"))
	if refused := h.await(t, task.ID, a2a.TaskStateRejected); !strings.Contains(statusText(refused), "takes no trigger events") {
		t.Fatalf("%q", statusText(refused))
	}
	// An agent that takes only Slack's events refuses a GitHub one.
	h.svc.triggers = []string{triggerSlack}
	task = h.send(t, "", "review", trigger("uid-1"))
	h.await(t, task.ID, a2a.TaskStateRejected)
	h.svc.triggers = triggerSources
	for _, id := range []any{"uid-2", "", nil, 7} {
		task := h.send(t, "", "review", trigger(id))
		h.await(t, task.ID, a2a.TaskStateRejected)
	}
	task = h.send(t, "", "review", trigger("uid-1"))
	<-h.fix.prompts
	h.fix.release <- "No findings"
	h.await(t, task.ID, a2a.TaskStateCompleted)
}
