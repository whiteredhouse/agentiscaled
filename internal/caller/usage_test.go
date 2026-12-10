package caller

import (
	"bytes"
	"reflect"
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
		{Task{Terminal: "\x1b]0;owned\x07"}, &Usage{Turns: 1, ActiveMS: 1000, WallMS: 1000}, "ended after 1s (active 1s)"},
		{Task{Terminal: "completed"}, nil, ""},
		{Task{Terminal: "completed"}, &Usage{Turns: 1, ActiveMS: 190400, WallMS: 192100,
			Tokens: &Tokens{Input: 48230, Output: 2100}, Cost: &Cost{Amount: 0.312, Currency: "USD", Basis: "list_price"}},
			"done in 3m12s (active 3m10s) · 48.2k in / 2.1k out · ~$0.31"},
		{Task{Terminal: "failed"}, &Usage{Turns: 2, ActiveMS: 1000, WallMS: 1000, Tokens: &Tokens{Input: 1_260_000, Output: 812, Partial: true}},
			"failed after 1s (active 1s over 2 turns) · 1.3M in / 812 out (some turns not counted)"},
		{Task{Terminal: "completed"}, &Usage{Turns: 1, ActiveMS: 1000, WallMS: 1000,
			Tokens: &Tokens{Input: 999_960, Output: 1000}, Cost: &Cost{Amount: 0.004, Currency: "USD", Basis: "list_price"}},
			"done in 1s (active 1s) · 1M in / 1k out · <$0.01"},
	} {
		if got := c.u.Summary(c.task); got != c.want {
			t.Errorf("%+v %+v: got %q, want %q", c.task, c.u, got, c.want)
		}
	}
}

func TestUsageOf(t *testing.T) {
	wire := map[string]any{"turns": float64(2), "active_ms": float64(10), "waiting_ms": float64(5), "wall_ms": float64(20)}
	if u := usageOf(wire); u == nil || !reflect.DeepEqual(*u, Usage{Turns: 2, ActiveMS: 10, WaitingMS: 5, WallMS: 20}) {
		t.Fatalf("usage over the wire: %+v", u)
	}
	// Counts that cannot be are dropped, and the time stands.
	odd := map[string]any{"turns": 1, "tokens": map[string]any{"input": -1, "output": 2}, "cost": map[string]any{"amount": 0.1}}
	if u := usageOf(odd); u == nil || u.Tokens != nil || u.Cost != nil {
		t.Fatalf("odd counts: %+v", u)
	}
	// The currency is printed, so only a currency code is taken.
	for _, currency := range []string{"\x1b]0;owned\x07", "usd", "US$", "USDT"} {
		wire := map[string]any{"turns": 1, "cost": map[string]any{"amount": 0.1, "currency": currency, "basis": "list_price"}}
		if u := usageOf(wire); u == nil || u.Cost != nil {
			t.Errorf("currency %q read as %+v", currency, u)
		}
	}
	if line := (&Usage{Turns: 1, Cost: &Cost{Amount: 1, Currency: "\x1b[2J"}}).Summary(Task{Terminal: "completed"}); strings.Contains(line, "\x1b") {
		t.Errorf("summary %q", line)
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
