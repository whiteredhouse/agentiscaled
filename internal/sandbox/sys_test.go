package sandbox

import "testing"

// useSys changes the package's calls for the test, and puts them back
// after it.
func useSys(t *testing.T, change func(*sysCalls)) {
	t.Helper()
	saved := sys
	change(&sys)
	t.Cleanup(func() { sys = saved })
}
