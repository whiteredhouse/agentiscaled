package sandbox

import (
	"io"
	"net"
	"sync"
	"time"
)

// conns is what a run holds open on the node: its listeners and every
// connection accepted on its forwards. Closing it ends them all at once,
// so nothing the run opened outlives it.
type conns struct {
	mu        sync.Mutex
	closed    bool
	listeners []net.Listener
	open      map[net.Conn]bool
}

// listen keeps ln, or closes it at once if the run is already closed.
func (c *conns) listen(ln net.Listener) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		ln.Close()
		return false
	}
	c.listeners = append(c.listeners, ln)
	return true
}

func (c *conns) track(conn net.Conn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		conn.Close()
		return false
	}
	if c.open == nil {
		c.open = map[net.Conn]bool{}
	}
	c.open[conn] = true
	return true
}

func (c *conns) untrack(conn net.Conn) {
	c.mu.Lock()
	delete(c.open, conn)
	c.mu.Unlock()
	conn.Close()
}

// connsClosing, for tests, runs as conns.close begins ending them.
var connsClosing func()

func (c *conns) close() {
	c.mu.Lock()
	c.closed = true
	ls, open := c.listeners, c.open
	c.listeners, c.open = nil, nil
	c.mu.Unlock()
	if connsClosing != nil {
		connsClosing()
	}
	for _, ln := range ls {
		ln.Close()
	}
	for conn := range open {
		conn.Close()
	}
}

// forward accepts on ln, the run's end of a forward, and joins each
// connection to target on the node's loopback, until the run is closed.
func (c *conns) forward(ln net.Listener, target string) {
	if !c.listen(ln) {
		return
	}
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			go c.join(in, target)
		}
	}()
}

func (c *conns) join(in net.Conn, target string) {
	if !c.track(in) {
		return
	}
	defer c.untrack(in)
	out, err := net.DialTimeout("tcp", target, 10*time.Second)
	if err != nil {
		return
	}
	if !c.track(out) {
		return
	}
	defer c.untrack(out)
	done := make(chan struct{})
	go func() {
		io.Copy(out, in)
		closeWrite(out)
		close(done)
	}()
	io.Copy(in, out)
	closeWrite(in)
	<-done
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
}
