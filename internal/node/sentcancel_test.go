package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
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
// With peer, it sends to the helper of that node.
type sendingRuntime struct {
	sending, sent chan string
	peer          string
}

func (s *sendingRuntime) Describe(card *a2a.AgentCard) { card.Description = "sends" }

func (s *sendingRuntime) Run(ctx context.Context, _ string, req taskRequest) (turnResult, error) {
	if req.Network == nil {
		return turnResult{}, errors.New("no network")
	}
	session, err := networkSession(ctx, req.Network)
	if err != nil {
		return turnResult{}, err
	}
	defer func() {
		if ctx.Err() != nil {
			// A call still served holds a client's close for seconds;
			// a cancelled runtime's process would just be gone.
			go session.Close()
			return
		}
		session.Close()
	}()
	s.sending <- req.Text
	args := map[string]any{"service": "helper", "text": req.Text}
	if s.peer != "" {
		args["peer_id"] = s.peer
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "send_task", Arguments: args})
	if ctx.Err() != nil {
		return turnResult{}, ctx.Err()
	}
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
	helper := &hangingRuntime{started: make(chan string, 3), stopped: make(chan string, 3)}
	sender := &sendingRuntime{sending: make(chan string, 3), sent: make(chan string, 3)}
	// The helper's answers to tasks sent to it can be held back, as
	// though lost on their way.
	var hold atomic.Pointer[heldAnswer]
	m := newLocalMesh(t, ctx, map[caller.AgentName]runtime{"helper": helper, "caller": sender}, func(name caller.AgentName, target string) string {
		if name != "helper" {
			return target
		}
		return holdingFront(t, target, &hold)
	})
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

	// The task ends while its send is on its way, after the helper made the
	// task but before its answer, which names it, came back: the node finds
	// the task by the send's message ID and cancels it.
	t.Run("cancelled while sending", func(t *testing.T) {
		held := newHeldAnswer(t)
		hold.Store(held)
		_, task, err := m.owner.SendTool(ctx, nil, caller.SendInput{Target: callerTarget, Text: "stay"})
		if err != nil {
			t.Fatal(err)
		}
		if got := recv("the helper's task", helper.started); got != "stay" {
			t.Fatalf("the helper got %q", got)
		}
		select {
		case <-held.arrived:
		case <-ctx.Done():
			t.Fatal("the helper's answer never came")
		}
		if _, err := m.owner.Cancel(ctx, callerTarget, task.TaskID); err != nil {
			t.Fatal(err)
		}
		if got := recv("the helper's task to be cancelled", helper.stopped); got != "stay" {
			t.Fatalf("the helper stopped %q", got)
		}
	})
}

// heldAnswer holds back one answer to a task sent to an agent: arrived
// closes once the agent has answered, and the answer goes on its way once
// release closes, the test ends, or its request is given up.
type heldAnswer struct {
	arrived, release chan struct{}
}

func newHeldAnswer(t *testing.T) *heldAnswer {
	h := &heldAnswer{arrived: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(sync.OnceFunc(func() { close(h.release) }))
	return h
}

// holdingFront serves target through a proxy that holds back the next
// answer to a sent task (SendMessage) while hold has one to hold.
func holdingFront(t *testing.T, target string, hold *atomic.Pointer[heldAnswer]) string {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: u.Scheme, Host: u.Host})
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.Header.Get("X-Test-Send") == "" {
			return nil
		}
		if h := hold.Swap(nil); h != nil {
			close(h.arrived)
			select {
			case <-h.release:
			case <-resp.Request.Context().Done():
			}
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"SendMessage"`)) || bytes.Contains(body, []byte(`"message/send"`)) {
				r.Header.Set("X-Test-Send", "1")
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	front, _ := url.Parse(srv.URL)
	front.User, front.Path = u.User, u.Path
	return front.String()
}

// Once its task has ended, a task's record lets no send out, and hands a
// send whose answer comes after the end to be cancelled. It holds each
// send from before it goes out, with its message ID, also one whose answer
// never came.
func TestSentTasksAfterTheirTaskEnded(t *testing.T) {
	t.Parallel()
	s := newSentTasks()
	s.named("agentiscale-task/1/parent", "")
	helper := caller.Target{Service: "helper"}
	_, record, _, err := s.Reserve(helper)
	if err != nil {
		t.Fatal(err)
	}
	record("early")
	lostID, _, _, err := s.Reserve(helper)
	if err != nil {
		t.Fatal(err)
	}
	lateID, late, _, err := s.Reserve(helper)
	if err != nil {
		t.Fatal(err)
	}
	_, _, unsent, err := s.Reserve(helper)
	if err != nil {
		t.Fatal(err)
	}
	unsent()
	var cancelled []string
	sends, claim := s.end(func(claim string, t sentTask) { cancelled = append(cancelled, claim+" "+t.id) })
	if claim != "agentiscale-task/1/parent" || len(sends) != 3 {
		t.Fatalf("end gave %+v as %q, want the three sends that went out", sends, claim)
	}
	found := map[string]string{}
	for _, send := range sends {
		found[send.messageID] = send.id
	}
	if id, ok := found[lostID]; !ok || id != "" {
		t.Errorf("the send without an answer: %+v", sends)
	}
	if id, ok := found[lateID]; !ok || id != "" {
		t.Errorf("the send still on its way: %+v", sends)
	}
	if _, _, _, err := s.Reserve(helper); err == nil {
		t.Error("a send was let out after its task ended")
	}
	late("late")
	if len(cancelled) != 1 || cancelled[0] != "agentiscale-task/1/parent late" {
		t.Errorf("the send whose answer came late went to cancel as %q", cancelled)
	}
	if more, _ := s.end(func(string, sentTask) {}); more != nil {
		t.Errorf("a second end gave %+v to cancel again", more)
	}
}

// An agent answers a fence with the task an earlier message with its ID
// made, or, when none came, refuses that message from then on.
func TestFenceFindsOrRefusesASend(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	fence := map[string]any{metaFence: true}

	first := h.send(t, "m-1", "review", nil)
	<-h.fix.prompts
	found := h.await(t, h.send(t, "m-1", "", fence).ID, a2a.TaskStateRejected)
	if found.Metadata[metaDuplicateOf] != string(first.ID) {
		t.Fatalf("a fence on a delivered message: %v", found.Metadata)
	}
	h.fix.release <- "done"
	h.await(t, first.ID, a2a.TaskStateCompleted)

	fenced := h.await(t, h.send(t, "m-2", "", fence).ID, a2a.TaskStateRejected)
	if fenced.Metadata[metaFence] != true || fenced.Metadata[metaDuplicateOf] != nil {
		t.Fatalf("a fence on a message that never came: %v", fenced.Metadata)
	}
	late := h.await(t, h.send(t, "m-2", "review", nil).ID, a2a.TaskStateRejected)
	if !strings.Contains(statusText(late), "already delivered") {
		t.Fatalf("the fenced message: %q", statusText(late))
	}
	select {
	case p := <-h.fix.prompts:
		t.Fatalf("the fenced message ran: %+v", p)
	case <-time.After(100 * time.Millisecond):
	}
}

// slowStop takes a moment to stop once its turn is cancelled, as a runtime
// that asks its agent to stop does.
type slowStop struct{ started, cancelled chan struct{} }

func (s *slowStop) Describe(card *a2a.AgentCard) { card.Description = "slow to stop" }

func (s *slowStop) Run(ctx context.Context, _ string, _ taskRequest) (turnResult, error) {
	s.started <- struct{}{}
	<-ctx.Done()
	close(s.cancelled)
	time.Sleep(300 * time.Millisecond)
	return turnResult{}, ctx.Err()
}

// A run counts until its task has let go of its network (endTask), which
// cancels what the task sent: a stopping node waits for it (settle) before
// it closes the API those cancels go through. The count is the network's,
// so it covers the runs of every agent served with it, also one that a
// reload took away while its task was still ending, which the node no
// longer lists as running; this agent is in no list either.
func TestSettleWaitsForRunsUntilTheirTasksEnd(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	network, _ := fakeNodeNetworkServer(t)
	network.node = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"access_token":"test-token"}`))}, nil
	})}
	h.svc.network = network
	rt := &slowStop{started: make(chan struct{}, 1), cancelled: make(chan struct{})}
	h.svc.rt = rt
	task := h.send(t, "", "work", nil)
	<-rt.started
	network.mu.Lock()
	held := network.byTask[task.ID] != nil
	network.mu.Unlock()
	if !held {
		t.Fatal("the running task has no network")
	}
	go h.client.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: task.ID})
	// The run is cancelled, and stops slowly.
	<-rt.cancelled
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	network.settle(ctx)
	network.mu.Lock()
	defer network.mu.Unlock()
	if network.byTask[task.ID] != nil {
		t.Fatal("the run was over before its task let go of its network")
	}
}

// A workCount, unlike a sync.WaitGroup, may count more while it is waited
// for, as a task's cancels are queued while a stopping node waits.
func TestWorkCountTakesMoreWhileWaited(t *testing.T) {
	t.Parallel()
	var c workCount
	for range 200 {
		c.add()
		waited := make(chan struct{})
		go func() {
			c.wait(context.Background())
			close(waited)
		}()
		c.add()
		c.done()
		select {
		case <-waited:
			t.Fatal("the wait ended while work was counted")
		default:
		}
		c.done()
		<-waited
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.add()
	cancel()
	c.wait(ctx)
	c.done()
}
