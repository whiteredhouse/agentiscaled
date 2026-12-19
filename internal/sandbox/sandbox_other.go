//go:build !linux && !darwin

package sandbox

import "os/exec"

// Run is one sandboxed command.
type Run struct{ Cmd *exec.Cmd }

// Close does nothing here.
func (r *Run) Close() {}

// Main does nothing here.
func Main() {}

// Available fails: this platform has no sandbox.
func Available() error { return ErrUnsupported }

// Command fails: this platform has no sandbox.
func (p *Policy) Command(argv ...string) (*Run, error) { return nil, ErrUnsupported }
