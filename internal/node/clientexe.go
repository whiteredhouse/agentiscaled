package node

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/clients"
)

// clientCommand is the client's executable name, which the packages
// install next to agentiscaled.
const clientCommand = clients.Command

// clientExecutable is the agentiscale that agent clients and network
// turns start: the one next to this agentiscaled, by the same stable path,
// or else the one on PATH. Tests replace it.
var clientExecutable = findClientExecutable

func findClientExecutable() (string, error) {
	exe, err := cli.StableExecutable()
	if err != nil {
		return "", err
	}
	next := filepath.Join(filepath.Dir(exe), clientCommand)
	if fi, err := os.Stat(next); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
		return next, nil
	}
	if path, err := exec.LookPath(clientCommand); err == nil {
		if abs, err := filepath.Abs(path); err == nil {
			return cli.StablePath(abs), nil
		}
	}
	return "", fmt.Errorf("agentiscale, the client, is neither next to agentiscaled (in %s) nor on PATH: install both from the same package", filepath.Dir(exe))
}
