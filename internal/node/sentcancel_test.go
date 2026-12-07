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
type sendingRuntime struct{ sending, sent chan string }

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
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "send_task", Arguments: map[string]any{"service": "helper", "text": req.Text}})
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

	// The task ends while its send is on its way, after the helper made
	// the task but before its answer, which names it, came back: the
	// send still reads the answer, and the task is cancelled then.
	t.Run("cancelled while sending", func(t *testing.T) {
		held := &heldAnswer{arrived: make(chan struct{}), release: make(chan struct{})}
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
		_, done, err := m.owner.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: callerTarget, TaskID: task.TaskID}, WaitSeconds: 10})
		if err != nil || done.Terminal != "cancelled" {
			t.Fatalf("the caller's task: %+v %v", done, err)
		}
		close(held.release)
		if got := recv("the helper's task to be cancelled", helper.stopped); got != "stay" {
			t.Fatalf("the helper stopped %q", got)
		}
	})
}

// heldAnswer holds back one answer to a task sent to an agent: arrived
// closes once the agent has answered, and the answer goes on its way once
// release closes.
type heldAnswer struct{ arrived, release chan struct{} }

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
			<-h.release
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
	pending, settled := 0, 0
	tasks, claim := s.end(func(claim string, t sentTask) { cancelled = append(cancelled, claim+" "+t.id) },
		func(n int) { pending += n }, func() { settled++ })
	if pending != 1 {
		t.Errorf("end counted %d sends on their way, want 1", pending)
	}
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
	if settled != 1 {
		t.Errorf("%d sends came back as settled, want 1", settled)
	}
	if more, _ := s.end(func(string, sentTask) {}, func(int) {}, func() {}); more != nil {
		t.Errorf("a second end gave %+v to cancel again", more)
	}
}

// A node that stops waits (settle) for the sends that were on their way
// when their task ended, since each may yet name a task to cancel.
func TestSettleWaitsForSendsOnTheirWay(t *testing.T) {
	t.Parallel()
	n := &taskNetwork{grants: map[[32]byte]*networkGrant{}, byTask: map[a2a.TaskID]*networkGrant{}, sent: map[a2a.TaskID]*sentTasks{}}
	_, drop, err := n.sentBy("parent").Reserve()
	if err != nil {
		t.Fatal(err)
	}
	n.forget("parent")
	settled := make(chan struct{})
	go func() {
		n.settle(t.Context())
		close(settled)
	}()
	select {
	case <-settled:
		t.Fatal("settle returned while a send was on its way")
	case <-time.After(200 * time.Millisecond):
	}
	drop()
	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		t.Fatal("settle did not return once the send came back")
	}
}
