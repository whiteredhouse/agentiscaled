package caller

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// MetaUsage is the task metadata key of the task's Usage, which the agent
// sets on each status that ends a turn: a question or the task's end.
const MetaUsage = "agentiscale.usage"

// Usage is what a task has taken: its time, as the agent's node measured
// it, and the tokens its runtime reported.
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
	// Tokens are the tokens the task's turns used, when the agent's runtime
	// reports them (Claude Code, Codex, agy); absent otherwise.
	Tokens *Tokens `json:"tokens,omitempty"`
	// Cost is what those tokens cost at the model's list price, when the
	// runtime prices them (Claude Code). It is an estimate: a run on a
	// subscription is not billed per token.
	Cost *Cost `json:"cost,omitempty"`
	// Models names the models the turns used, when the runtime names them.
	Models []string `json:"models,omitempty"`
}

// Tokens counts the tokens of a task's turns.
type Tokens struct {
	// Input is every input token, those read from or written to the
	// prompt cache included.
	Input int64 `json:"input"`
	// Output is every output token, reasoning included.
	Output int64 `json:"output"`
	// CacheRead and CacheWrite are the input tokens read from and written
	// to the prompt cache, and Reasoning the output tokens the model spent
	// reasoning: parts of Input and Output, not more.
	CacheRead  int64 `json:"cache_read,omitempty"`
	CacheWrite int64 `json:"cache_write,omitempty"`
	Reasoning  int64 `json:"reasoning,omitempty"`
	// Partial says that some turns are not counted, since they ended
	// without the runtime reporting their tokens: cancelled, timed out or
	// killed.
	Partial bool `json:"partial,omitempty"`
}

// Cost is an amount of money.
type Cost struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
	// Basis says how the amount was reached: "list_price", the model's
	// list price for the tokens, whatever the account pays.
	Basis string `json:"basis"`
}

// currencyCode is an ISO 4217 currency code, such as USD.
var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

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
	// Counts that cannot be are dropped, and the time stands.
	if t := u.Tokens; t != nil && (t.Input < 0 || t.Output < 0 || t.CacheRead < 0 || t.CacheWrite < 0 || t.Reasoning < 0) {
		u.Tokens = nil
	}
	// The currency is printed, so it is an ISO 4217 code and nothing else.
	if c := u.Cost; c != nil && (c.Amount < 0 || !currencyCode.MatchString(c.Currency)) {
		u.Cost = nil
	}
	return &u
}

// Summary is the line the task commands print about what a task took when
// it settles: "done in 3m12s (active 3m10s)", or with questions
// "done in 14m40s (active 2m30s over 2 turns, waited 12m8s for answers)",
// followed by its tokens and estimated cost when the runtime reported them,
// as in "done in 3m12s (active 3m10s) · 48.2k in / 2.1k out · ~$0.31".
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
	var line string
	switch task.Terminal {
	case "":
		if task.State != StateName(a2a.TaskStateInputRequired) {
			return ""
		}
		line = fmt.Sprintf("asked after %s (%s)", wall, detail)
	case "completed":
		line = fmt.Sprintf("done in %s (%s)", wall, detail)
	case "timeout":
		line = fmt.Sprintf("timed out after %s (%s)", wall, detail)
	case "cancelled", "failed", "rejected":
		line = fmt.Sprintf("%s after %s (%s)", task.Terminal, wall, detail)
	default:
		// Another name came from the agent's node: not printed.
		line = fmt.Sprintf("ended after %s (%s)", wall, detail)
	}
	if t := u.Tokens; t != nil {
		line += fmt.Sprintf(" · %s in / %s out", shortCount(t.Input), shortCount(t.Output))
		if t.Partial {
			line += " (some turns not counted)"
		}
	}
	if c := u.Cost; c != nil && currencyCode.MatchString(c.Currency) {
		line += " · " + estimate(*c)
	}
	return line
}

// printSummary prints the Summary of task's usage on errOut, which has the
// agent's steps, as one line without what could drive a terminal.
func printSummary(errOut io.Writer, agent AgentName, task Task) {
	if line := task.Usage.Summary(task); line != "" {
		fmt.Fprintf(errOut, "%s: %s\n", agent, strings.ReplaceAll(terminalSafe(line), "\n", " "))
	}
}

// shortCount rounds a token count for people: 812, 48.2k, 1.3M.
func shortCount(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 999_950:
		return trimZero(fmt.Sprintf("%.1f", float64(n)/1e3)) + "k"
	default:
		return trimZero(fmt.Sprintf("%.1f", float64(n)/1e6)) + "M"
	}
}

func trimZero(s string) string { return strings.TrimSuffix(s, ".0") }

// estimate is a cost for people, marked as an estimate: ~$0.31, or below a
// cent <$0.01.
func estimate(c Cost) string {
	sign := c.Currency + " "
	if c.Currency == "USD" {
		sign = "$"
	}
	if c.Amount < 0.005 {
		return "<" + sign + "0.01"
	}
	return fmt.Sprintf("~%s%.2f", sign, c.Amount)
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
