package cli

import (
	"fmt"
	goruntime "runtime"
	"runtime/debug"
)

// VersionString is what `version` prints for the command name: its
// release version, the commit it was built from (from the release build's
// commit, or else the build's VCS stamp) and its platform.
func VersionString(name, version, commit string) string {
	c := commit
	if c == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				if s.Key == "vcs.revision" {
					c = s.Value
				}
			}
		}
	}
	if len(c) > 12 {
		c = c[:12]
	}
	if c == "" {
		c = "unknown"
	}
	return fmt.Sprintf("%s %s (commit %s, %s/%s)", name, version, c, goruntime.GOOS, goruntime.GOARCH)
}
