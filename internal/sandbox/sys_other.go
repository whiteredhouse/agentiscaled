//go:build !linux

package sandbox

// platformCalls: only Linux has calls a test replaces.
type platformCalls struct{}

func platformDefaults() platformCalls { return platformCalls{} }
