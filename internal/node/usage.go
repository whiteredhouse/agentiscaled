package node

import (
	"slices"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// metaUsage carries the time a task has taken (caller.Usage) on each status
// that ends one of its turns.
const metaUsage = caller.MetaUsage

// taskClock is the time a task has taken over its turns. The node measures
// it itself, so that it is the same for every runtime.
type taskClock struct {
	// created is when the task came to the agent.
	created time.Time
	// turns counts the turns begun, the running one included.
	turns int
	// active is the time of the turns that ended, and waited the time the
	// agent's questions waited for their answers.
	active time.Duration
	waited time.Duration
	// tokens are what the ended turns' runtime reported of them.
	tokens taskTokens
}

// turnUsage is what a runtime reports of a turn's tokens: their counts,
// in the sense of caller.Tokens, and where the runtime prices them their
// cost at list price.
type turnUsage struct {
	Input, Output, CacheRead, CacheWrite, Reasoning int64
	// CostUSD is the turn's cost in US dollars at list price, nil when the
	// runtime gives none.
	CostUSD *float64
	// Models names the models of the turn, when the runtime names them.
	Models []string
	// Total says the counts are the session's running total, all its turns
	// so far included, not the turn's own (Codex).
	Total bool
}

// taskTokens sums the tokens of a task's turns.
type taskTokens struct {
	sum turnUsage
	// counted is the number of turns whose runtime reported their tokens,
	// and missed the number of those that ended without (a cancelled or
	// killed run).
	counted, missed int
	// total is the session's running total that the last turn reported,
	// when its runtime reports totals.
	total *turnUsage
}

// add is the sum with the tokens a turn reported, nil for none. A running
// total adds what it grew by since the one before; one that did not grow
// in every count belongs to a session that started afresh, and adds as it
// stands.
func (t taskTokens) add(u *turnUsage) taskTokens {
	if u == nil {
		t.missed++
		return t
	}
	t.counted++
	d := *u
	if u.Total {
		if p := t.total; p != nil && u.Input >= p.Input && u.Output >= p.Output && u.CacheRead >= p.CacheRead &&
			u.CacheWrite >= p.CacheWrite && u.Reasoning >= p.Reasoning {
			d.Input -= p.Input
			d.Output -= p.Output
			d.CacheRead -= p.CacheRead
			d.CacheWrite -= p.CacheWrite
			d.Reasoning -= p.Reasoning
			if d.CostUSD != nil && p.CostUSD != nil {
				cost := max(*d.CostUSD-*p.CostUSD, 0)
				d.CostUSD = &cost
			}
		}
		last := *u
		t.total = &last
	}
	t.sum.Input += d.Input
	t.sum.Output += d.Output
	t.sum.CacheRead += d.CacheRead
	t.sum.CacheWrite += d.CacheWrite
	t.sum.Reasoning += d.Reasoning
	if d.CostUSD != nil {
		cost := *d.CostUSD
		if t.sum.CostUSD != nil {
			cost += *t.sum.CostUSD
		}
		t.sum.CostUSD = &cost
	}
	models := slices.Clone(t.sum.Models)
	for _, m := range u.Models {
		if !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	t.sum.Models = models
	return t
}

// usage sets what the caller sees of the tokens in u: nothing when no turn
// counted, as with a runtime that reports none, and a partial count of
// what the turns reported when one of them was stopped before it could,
// even the first.
func (t taskTokens) usage(u *caller.Usage) {
	if t.counted == 0 && t.missed == 0 {
		return
	}
	s := t.sum
	u.Tokens = &caller.Tokens{Input: s.Input, Output: s.Output, CacheRead: s.CacheRead, CacheWrite: s.CacheWrite,
		Reasoning: s.Reasoning, Partial: t.missed > 0}
	if s.CostUSD != nil {
		u.Cost = &caller.Cost{Amount: *s.CostUSD, Currency: "USD", Basis: "list_price"}
	}
	u.Models = s.Models
}

// counted is the clock with the tokens of the turn that just ended, nil
// when its runtime reported none.
func (c taskClock) counted(u *turnUsage) taskClock {
	c.tokens = c.tokens.add(u)
	return c
}

// nextTurn is the clock of a turn that begins at now: the task's first
// turn, or with prior the turn that takes the answer to the question prior
// asked.
func nextTurn(prior *waitingTask, now time.Time) taskClock {
	c := taskClock{created: now}
	if prior != nil {
		c = prior.clock
		c.waited += max(now.Sub(prior.since), 0)
	}
	c.turns++
	return c
}

// ended is the clock once the turn that began at started has ended at now.
func (c taskClock) ended(started, now time.Time) taskClock {
	c.active += max(now.Sub(started), 0)
	return c
}

// waitedUntil is the clock of a task whose question, asked at since, has
// waited for its answer until now.
func (c taskClock) waitedUntil(since, now time.Time) taskClock {
	c.waited += max(now.Sub(since), 0)
	return c
}

// usage is what the caller sees of the clock at now, of a task whose turns
// all ended: active and waited as they stand.
func (c taskClock) usage(now time.Time) caller.Usage {
	u := caller.Usage{
		Turns:     c.turns,
		ActiveMS:  c.active.Milliseconds(),
		WaitingMS: c.waited.Milliseconds(),
		WallMS:    max(now.Sub(c.created), 0).Milliseconds(),
	}
	c.tokens.usage(&u)
	return u
}

// usageMeta is the usage as task metadata. It is a JSON object on the wire
// and in the store alike, so the node puts it in that form.
func usageMeta(u caller.Usage) map[string]any {
	m := map[string]any{"turns": u.Turns, "active_ms": u.ActiveMS, "waiting_ms": u.WaitingMS, "wall_ms": u.WallMS}
	if t := u.Tokens; t != nil {
		tokens := map[string]any{"input": t.Input, "output": t.Output}
		for k, v := range map[string]int64{"cache_read": t.CacheRead, "cache_write": t.CacheWrite, "reasoning": t.Reasoning} {
			if v != 0 {
				tokens[k] = v
			}
		}
		if t.Partial {
			tokens["partial"] = true
		}
		m["tokens"] = tokens
	}
	if c := u.Cost; c != nil {
		m["cost"] = map[string]any{"amount": c.Amount, "currency": c.Currency, "basis": c.Basis}
	}
	if len(u.Models) > 0 {
		models := make([]any, len(u.Models))
		for i, name := range u.Models {
			models[i] = name
		}
		m["models"] = models
	}
	return m
}
