package clients

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// The owner's choice of clients is one for all of their nodes
// (nodestate.ClientSettings.AgentClients). `agentiscale client` and
// `agentiscaled up` both change it, and the clients with it, each between
// Begin and its done.

// lockWait is how long a command waits for another to finish changing the
// clients, which can be waiting for its owner, and lockEvery how often it
// tries.
const (
	lockWait  = 2 * time.Minute
	lockEvery = 100 * time.Millisecond
)

// Begin starts a change of the owner's agent clients, once no other command
// is making one, saying so on out if it has to wait. It answers their choice
// (Saved), which no other command changes until done is called.
func Begin(ctx context.Context, out io.Writer, dataDirs ...string) (saved string, done func(), err error) {
	dir := filepath.Dir(nodestate.ClientFilePath())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	done, err = nodestate.WaitLock(ctx, filepath.Join(dir, "agent-clients.lock"), lockWait, lockEvery, func() {
		fmt.Fprintln(out, "Waiting for another command that is changing your agent clients to finish…")
	})
	if errors.Is(err, nodestate.ErrLockHeld) {
		return "", nil, fmt.Errorf("another command has been changing your agent clients for %s; run this one again once it has finished", lockWait)
	} else if err != nil {
		return "", nil, err
	}
	if saved, err = Saved(dataDirs...); err != nil {
		done()
		return "", nil, err
	}
	return saved, done, nil
}

// Saved is the owner's choice of clients, or "" when they have made none.
// Releases up to 0.35 saved one with each node instead, which nothing
// changes any more: until the owner has a choice for all of their nodes, it
// is every client they chose for any of them, those in dataDirs included.
func Saved(dataDirs ...string) (string, error) {
	s, err := nodestate.LoadClientSettings()
	if err != nil || s.AgentClients != "" {
		return s.AgentClients, err
	}
	for _, name := range s.Names() {
		if c, ok := s.Context(name); ok {
			dataDirs = append(dataDirs, c.DataDir)
		}
	}
	// One that the owner's shell names need not have a context.
	if dir := os.Getenv(nodestate.DataDirEnv); dir != "" {
		dataDirs = append(dataDirs, dir)
	}
	choice := ""
	for _, dir := range dataDirs {
		of, err := nodeChoice(dir)
		if err != nil {
			return "", err
		}
		if of != "" {
			choice = Add(cmp.Or(choice, None), of)
		}
	}
	return choice, nil
}

// nodeChoice is the choice of clients saved with the node in dataDir, or "".
func nodeChoice(dataDir string) (string, error) {
	path := filepath.Join(dataDir, nodestate.SettingsFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	var s struct {
		Clients string `json:"clients"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if s.Clients != "" {
		if err := Check(s.Clients); err != nil {
			return "", fmt.Errorf("the agent clients in %s: %w", path, err)
		}
	}
	return s.Clients, nil
}
