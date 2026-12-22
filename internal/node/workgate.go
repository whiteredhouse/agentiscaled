package node

import (
	"sync"
	"time"
)

// workGate counts a node's work, the tasks its agents run and the trigger
// events it holds, and makes its idle stop: under one lock, so that work
// that starts or ends while the node decides is counted, and once the node
// decides to stop it takes no new work. A nil gate counts nothing and
// takes all work.
type workGate struct {
	mu     sync.Mutex
	active int
	// last is when the node was last seen busy, or its work last ended.
	last   time.Time
	closed bool
	// stop closes when the gate does (stopped).
	stop chan struct{}
}

func newWorkGate(now time.Time) *workGate { return &workGate{last: now} }

// begin counts new work, unless the node has decided to stop.
func (g *workGate) begin() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.active++
	return true
}

// add counts work that comes with work already counted, such as the
// events of an inbox read begun with begin, even once the gate is closed.
func (g *workGate) add() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.active++
	g.mu.Unlock()
}

// end ends work counted with begin or add.
func (g *workGate) end() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.active--
	g.last = time.Now()
	g.mu.Unlock()
}

// restart counts the idle time from now, as the node starts serving.
func (g *workGate) restart(now time.Time) {
	g.mu.Lock()
	g.last = now
	g.mu.Unlock()
}

// stopped is closed once the node has decided to stop; a nil gate's never
// is.
func (g *workGate) stopped() <-chan struct{} {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stop == nil {
		g.stop = make(chan struct{})
		if g.closed {
			close(g.stop)
		}
	}
	return g.stop
}

// stopIfIdle closes the gate and says true if the node has had no work for
// idle at now.
func (g *workGate) stopIfIdle(idle time.Duration, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return true
	}
	if g.active > 0 {
		g.last = now
		return false
	}
	if now.Sub(g.last) < idle {
		return false
	}
	g.closed = true
	if g.stop != nil {
		close(g.stop)
	}
	return true
}
