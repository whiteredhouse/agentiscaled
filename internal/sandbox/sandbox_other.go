//go:build !linux && !darwin

package sandbox

import (
	"context"
	"os/exec"
)

// Run is one sandbox.
type Run struct{}

// Addr gives nothing here.
func (r *Run) Addr(string) string { return "" }

// Close does nothing here.
func (r *Run) Close() {}

// Main does nothing here.
func Main() {}

// Available fails: this platform has no sandbox.
func Available() error { return ErrUnsupported }

// CanNest is false: there are no runs here.
func CanNest() (bool, error) { return false, nil }

// Prepare fails: this platform has no sandbox.
func (p *Policy) Prepare() (*Run, error) { return nil, ErrUnsupported }

// Command fails: this platform has no sandbox.
func (r *Run) Command(env []string, argv ...string) (*exec.Cmd, error) { return nil, ErrUnsupported }

// CommandContext fails: this platform has no sandbox.
func (r *Run) CommandContext(ctx context.Context, env []string, argv ...string) (*exec.Cmd, error) {
	return nil, ErrUnsupported
}

// Start fails: this platform has no sandbox.
func (r *Run) Start(cmd *exec.Cmd, start func() error) error { return ErrUnsupported }

// Credential makes nothing here.
func Credential() string { return "" }

// Recover has nothing to do here: this platform makes no placeholders.
func Recover(string) error { return nil }
