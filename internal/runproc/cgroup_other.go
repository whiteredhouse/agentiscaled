//go:build !linux

package runproc

import (
	"errors"
	"syscall"
)

// tree, where cgroups exist, is where runs get their cgroups.
type tree struct{}

func contain() (*tree, error) { return nil, errors.New("no cgroups on this system") }

// runCgroup is never made here: runs have no cgroups.
type runCgroup struct{}

func newRunCgroup() (*runCgroup, error)        { return nil, nil }
func (*runCgroup) attach(*syscall.SysProcAttr) {}
func (*runCgroup) started()                    {}
func (*runCgroup) members() []proc             { return nil }
func (*runCgroup) populated() bool             { return false }
func (*runCgroup) kill()                       {}
func (*runCgroup) remove()                     {}

func (*tree) dir() string { return "" }

func (*tree) holds(int) bool { return false }
