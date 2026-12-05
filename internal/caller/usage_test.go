package caller

import (
	"bytes"
	"strings"
	"testing"
)

func TestUsageSummary(t *testing.T) {
	for _, c := range []struct {
		task Task
		u    *Usage
		want string
	}{
		{Task{Terminal: "completed"}, &Usage{Turns: 1, ActiveMS: 190400, WallMS: 192100}, "done in 3m12s (active 3m10s)"},
		{Task{Terminal: "completed"}, &Usage{Turns: 2, ActiveMS: 150400, WaitingMS: 728300, WallMS: 880100}, "done in 14m40s (active 2m30s over 2 turns, waited 12m8s for answers)"},
		{Task{State: "input_required"}, &Usage{Turns: 1, ActiveMS: 65000, WallMS: 65100}, "asked after 1m5s (active 1m5s)"},
		{Task{Terminal: "timeout"}, &Usage{Turns: 1, ActiveMS: 900000, WallMS: 900000}, "timed out after 15m0s (active 15m0s)"},
		{Task{Terminal: "failed"}, &Usage{Turns: 1, ActiveMS: 1234, WallMS: 1260}, "failed after 1.3s (active 1.2s)"},
		{Task{State: "working"}, &Usage{Turns: 1}, ""},
		{Task{Terminal: "completed"}, nil, ""},
	} {
		if got := c.u.Summary(c.task); got != c.want {
			t.Errorf("%+v %+v: got %q, want %q", c.task, c.u, got, c.want)
		}
	}
}

func TestUsageOf(t *testing.T) {
	wire := map[string]any{"turns": float64(2), "active_ms": float64(10), "waiting_ms": float64(5), "wall_ms": float64(20)}
	if u := usageOf(wire); u == nil || *u != (Usage{Turns: 2, ActiveMS: 10, WaitingMS: 5, WallMS: 20}) {
		t.Fatalf("usage over the wire: %+v", u)
	}
	for _, bad := range []any{nil, "3m", map[string]any{"turns": 0}, map[string]any{"turns": 1, "active_ms": -1}} {
		if u := usageOf(bad); u != nil {
			t.Errorf("%v read as %+v", bad, u)
		}
	}
}

// The summary goes to errOut with the agent's steps; out keeps the result
// alone.
func TestSettlePrintsTheSummaryOnErrOut(t *testing.T) {
	var out, errOut bytes.Buffer
	task := Task{TaskID: "t1", State: "completed", Terminal: "completed", Result: "42", Usage: &Usage{Turns: 1, ActiveMS: 2000, WallMS: 2100}}
	if err := settle(&out, &errOut, taskSendOptions{}, Target{Service: "helper"}, "helper", task); err != nil {
		t.Fatal(err)
	}
	if out.String() != "42\n" {
		t.Fatalf("out: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "helper: done in 2.1s (active 2s)\n") {
		t.Fatalf("errOut: %q", errOut.String())
	}
}
