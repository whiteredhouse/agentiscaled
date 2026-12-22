package caller

import (
	"os"
	"strings"
	"sync"
)

// runAncestor says whether a process this one descends from was started
// with AgentRunEnv: an agent's run, whose runtime left the variable out of
// this process's environment, as Codex does for the MCP servers it starts
// (only a few variables of its own, and those the server's entry names).
// It looks at each ancestor's environment as it was started, where the
// system shows it to the same user (Linux and macOS), so it misses a run
// whose processes left the run's process tree, or can't see it, such as
// in a sandbox of their own.
var runAncestor = sync.OnceValue(func() bool {
	pid := os.Getppid()
	for range 64 {
		if pid <= 1 {
			return false
		}
		if env, err := processEnviron(pid); err == nil && markedRun(env) {
			return true
		}
		parent, err := parentPID(pid)
		if err != nil || parent == pid {
			return false
		}
		pid = parent
	}
	return false
})

// markedRun says whether env, a process's environment, has AgentRunEnv set.
func markedRun(env []string) bool {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, AgentRunEnv+"="); ok && v != "" {
			return true
		}
	}
	return false
}

// agentRun says whether this process is part of an agent's run: started
// with AgentRunEnv, or a descendant of a process that was.
func agentRun() bool {
	return os.Getenv(AgentRunEnv) != "" || runAncestor()
}
