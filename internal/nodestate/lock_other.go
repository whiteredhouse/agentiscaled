//go:build !unix

package nodestate

import "os"

// Systems without flock take the lock at once.
func lockFile(string) (unlock func(), err error) { return func() {}, nil }

func tryLockFile(*os.File) error { return nil }

func unlockFile(*os.File) {}
