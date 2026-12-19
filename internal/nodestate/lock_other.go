//go:build !unix

package nodestate

// Systems without flock take the lock at once.
func lockFile(string) (unlock func(), err error) { return func() {}, nil }
