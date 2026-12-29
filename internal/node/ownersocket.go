package node

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"

	"github.com/whiteredhouse/agentiscaled/internal/runproc"
)

// refusedRunKey holds, in a connection's context, why refuseAgentRun
// refused it.
type refusedRunKey struct{}

var errAgentRun = errors.New("this process is part of an agent's run, which may not use the node owner's socket: call other agents with the agentiscale-network MCP server's tools, where the run has them")

// refuseAgentRun refuses c, a connection accepted on one of the node's
// sockets, when the process that made it is part of an agent's run that this
// node started. A request there without a token acts as the node's owner,
// and a run that has the owner's configuration may be able to open the
// socket (runs at isolation os are not).
//
// The agentiscale commands keep to the run by themselves (caller.AgentRunEnv),
// but only where they can tell they are in one. Here the kernel names the
// process, whatever its environment and its sandbox say: a process in a PID
// namespace of its own is seen under its ID in the node's.
//
// It keeps the ordinary use of the socket from a run, and is no boundary
// against an agent that sets out to pass it: one can have a process outside
// its run connect, move out of its cgroup, or, where runs have no cgroup,
// leave the run's process tree (runproc.Holds).
func refuseAgentRun(c net.Conn) error {
	pid, err := peerPID(c)
	if err != nil {
		return fmt.Errorf("the node can't tell which process this is: %w", err)
	}
	// The node calls its own sockets, with its agents' tokens among others.
	// A process in none of the node's PID namespaces, such as one on the
	// host of the node's container, has no ID here and is in no run.
	if pid == os.Getpid() || pid == noPeerPID {
		return nil
	}
	held, err := runproc.Holds(pid)
	switch {
	case err != nil:
		return fmt.Errorf("the node can't tell whether process %d is part of an agent's run: %w", pid, err)
	case held:
		return errAgentRun
	}
	return nil
}

// refuseAgentRuns has srv, which serves a Unix socket and is not serving
// yet, answer 403 with refuseAgentRun's reason to each request on a
// connection that refuseAgentRun refuses. name is the API's, for the log.
func refuseAgentRuns(srv *http.Server, name string) {
	handler, connContext := srv.Handler, srv.ConnContext
	srv.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		if err := refuseAgentRun(c); err != nil {
			log.Printf("%s: connection refused: %v", name, err)
			return context.WithValue(ctx, refusedRunKey{}, err)
		}
		if connContext != nil {
			return connContext(ctx, c)
		}
		return ctx
	}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err, _ := r.Context().Value(refusedRunKey{}).(error); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

// noPeerPID is peerPID's answer for a process that has no ID the node can
// see.
const noPeerPID = 0

// peerSocket runs get on c's file descriptor; c must be a Unix socket's.
func peerSocket(c net.Conn, get func(fd int) error) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("not a Unix socket's connection (%T)", c)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var getErr error
	if err := raw.Control(func(fd uintptr) { getErr = get(int(fd)) }); err != nil {
		return err
	}
	return getErr
}
