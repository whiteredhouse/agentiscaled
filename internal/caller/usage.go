package caller

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// MetaUsage is the task metadata key of the task's Usage, which the agent
// sets on each status that ends a turn: a question or the task's end.
const MetaUsage = "agentiscale.usage"

// Usage is the time a task has taken, as the agent's node measured it.
type Usage struct {
	// Turns counts the turns the task ran: one, and one more for each
	// answer to the agent's question.
	Turns int `json:"turns"`
	// ActiveMS is the time the turns ran, in milliseconds.
	ActiveMS int64 `json:"active_ms"`
	// WaitingMS is the time the agent's questions waited for their
	// answers, in milliseconds.
	WaitingMS int64 `json:"waiting_ms"`
	// WallMS is the time from when the task came to the agent until this
	// status, in milliseconds.
	WallMS int64 `json:"wall_ms"`
}

// usageOf reads the Usage in task metadata, nil when there is none or it
// is not a Usage. Metadata that came over the wire holds it as a JSON
// object, and metadata made in this process as a Usage.
func usageOf(v any) *Usage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var u Usage
	if json.Unmarshal(b, &u) != nil || u.Turns < 1 || u.ActiveMS < 0 || u.WaitingMS < 0 || u.WallMS < 0 {
		return nil
	}
	return &u
}

// Summary is the line the task commands print about the time a task took
// when it settles: "done in 3m12s (active 3m10s)", or with questions
// "done in 14m40s (active 2m30s over 2 turns, waited 12m8s for answers)".
// It is "" without a Usage.
func (u *Usage) Summary(task Task) string {
	if u == nil {
		return ""
	}
	active := shortDuration(time.Duration(u.ActiveMS) * time.Millisecond)
	detail := "active " + active
	if u.Turns > 1 {
		detail += fmt.Sprintf(" over %d turns", u.Turns)
	}
	if u.WaitingMS > 0 {
		detail += ", waited " + shortDuration(time.Duration(u.WaitingMS)*time.Millisecond) + " for answers"
	}
	wall := shortDuration(time.Duration(u.WallMS) * time.Millisecond)
	switch task.Terminal {
	case "":
		if task.State == StateName(a2a.TaskStateInputRequired) {
			return fmt.Sprintf("asked after %s (%s)", wall, detail)
		}
		return ""
	case "completed":
		return fmt.Sprintf("done in %s (%s)", wall, detail)
	case "timeout":
		return fmt.Sprintf("timed out after %s (%s)", wall, detail)
	default:
		return fmt.Sprintf("%s after %s (%s)", task.Terminal, wall, detail)
	}
}

// shortDuration rounds d for people: tenths of a second below ten
// seconds, whole seconds above.
func shortDuration(d time.Duration) string {
	if d < 10*time.Second {
		d = d.Round(100 * time.Millisecond)
	} else {
		d = d.Round(time.Second)
	}
	return d.String()
}
