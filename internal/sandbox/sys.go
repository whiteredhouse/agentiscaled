package sandbox

// sysCalls holds every call of the package a test replaces, in one place:
// a test changes the set with useSys, which puts it back after, and no
// other package variable stands in for a system call or a hook.
type sysCalls struct {
	platformCalls
	// step, if set, is called at each step of a placeholder's life
	// (placeholders_linux.go) and of a sandbox's hand-over
	// (sandboxes_linux.go).
	step func(name string)
	// connsClosing, if set, runs as conns.close begins ending them.
	connsClosing func()
	// removing, if set, is called before a placeholder is removed, with
	// the path it is mounted at.
	removing func(path string)
}

var sys = sysCalls{platformCalls: platformDefaults()}

// step calls sys.step, where a test set one.
func step(name string) {
	if sys.step != nil {
		sys.step(name)
	}
}
