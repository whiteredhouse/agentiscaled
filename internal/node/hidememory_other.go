//go:build !linux

package node

// hideMemory does nothing here: only on Linux does an executor run an agent
// as its own user with no sandbox around it (-own-vm, RT-LVL-9).
func hideMemory() error { return nil }

// memoryStaysHidden has nothing to check here (hideMemory).
func memoryStaysHidden() error { return nil }
