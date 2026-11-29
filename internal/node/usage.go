package node

import (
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
	return caller.Usage{
		Turns:     c.turns,
		ActiveMS:  c.active.Milliseconds(),
		WaitingMS: c.waited.Milliseconds(),
		WallMS:    max(now.Sub(c.created), 0).Milliseconds(),
	}
}

// usageMeta is the usage as task metadata. It is a JSON object on the wire
// and in the store alike, so the node puts it in that form.
func usageMeta(u caller.Usage) map[string]any {
	return map[string]any{"turns": u.Turns, "active_ms": u.ActiveMS, "waiting_ms": u.WaitingMS, "wall_ms": u.WallMS}
}
