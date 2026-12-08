//go:build !linux

package runproc

import "testing"

// withAndWithoutPidfds gives one func: there are no pidfds here.
func withAndWithoutPidfds(*testing.T) []func() { return []func(){func() {}} }

// refusePidfdSignals does nothing: there are no pidfds here.
func refusePidfdSignals(*testing.T) {}
