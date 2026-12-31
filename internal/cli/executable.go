package cli

import (
	"os"
	"path/filepath"
	"strings"
)

// StableExecutable is the path by which to start this program later, such as
// from a service or an agent client. A Homebrew install
// runs from a versioned Cellar or Caskroom directory that `brew upgrade`
// removes, so this is Homebrew's stable link to it instead, which
// picks up upgrades.
func StableExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return StablePath(exe), nil
}

// StablePath is exe's stable path (StableExecutable).
func StablePath(exe string) string {
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	for _, store := range []string{"/Cellar/", "/Caskroom/"} {
		prefix, rest, ok := strings.Cut(exe, store)
		if !ok {
			continue
		}
		// <prefix>/Cellar/<formula>/<version>/bin/<name> or
		// <prefix>/Caskroom/<cask>/<version>/<name>
		parts := strings.Split(rest, "/")
		if (store == "/Cellar/" && (len(parts) != 4 || parts[2] != "bin")) || (store == "/Caskroom/" && len(parts) != 3) {
			continue
		}
		name := parts[len(parts)-1]
		link := filepath.Join(prefix, "bin", name)
		if target, err := filepath.EvalSymlinks(link); err == nil && strings.Contains(target, store+parts[0]+"/") {
			return link
		}
	}
	return exe
}
