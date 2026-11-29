//go:build !unix

package node

import "os"

// Systems without flock, where agentiscaled has no background service,
// take the lock at once.
func tryLockFile(*os.File) error { return nil }

func unlockFile(*os.File) {}
