package node

import (
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A node's service is the one whose file names the node's data directory.
// Its own name says nothing: versions have made it in more than one way, so
// one node's service can have the name another node's would be given now.
// Every command finds the service by the directory and uses it under the
// name it has. A name is made only for a node that has no service yet, so
// no installed service is ever moved to another name.

// nodeService is the background service of one node (findService).
type nodeService struct {
	service
	// others are services installed for the node besides, as when it was set
	// up by two spellings of its directory. They stop and go with the
	// service, and up leaves only the service.
	others []service
	// stale are service files for the node that the service manager does not
	// read. They run nothing, whatever unit has their name, unless the
	// manager's configuration changes.
	stale []string
	// unknown is why it could not be told which services are the node's.
	// Then no command acts on any: its name may be another node's.
	unknown error
}

func (s *nodeService) installed() bool { return s.service.installed() || len(s.others) > 0 }

func (s *nodeService) state(ctx context.Context) (string, bool) {
	if s.unknown != nil && s.installed() {
		return fmt.Sprintf("installed, state unknown (%v)", s.unknown), false
	}
	desc, running := s.service.state(ctx)
	if len(s.others) > 0 {
		desc += "; " + s.othersNote()
	}
	return desc, running
}

func (s *nodeService) othersNote() string {
	names := make([]string, len(s.others))
	for i, o := range s.others {
		names[i] = o.name()
	}
	return "installed for this node too, which 'agentiscaled up' removes: " + strings.Join(names, ", ")
}

func (s *nodeService) stop() error {
	if !s.installed() {
		return nil
	}
	if s.unknown != nil {
		return s.unknown
	}
	errs := []error{s.service.stop()}
	for _, o := range s.others {
		errs = append(errs, o.stop())
	}
	return errors.Join(errs...)
}

// remove leaves nothing that starts the node, also when no service is
// installed and only files are left.
func (s *nodeService) remove() error {
	var errs []error
	if s.installed() {
		if s.unknown != nil {
			return s.unknown
		}
		errs = append(errs, s.service.remove())
		for _, o := range s.others {
			errs = append(errs, o.remove())
		}
	}
	for _, path := range s.stale {
		errs = append(errs, removeUnitFile(path))
	}
	return errors.Join(errs...)
}

// start starts the service, and then removes what else is there for the
// node. That is no part of the start: what can't be removed is stopped, and
// is said by hint and state, and the next start tries again.
func (s *nodeService) start(spec serviceSpec) error {
	if s.unknown != nil {
		return s.unknown
	}
	for _, o := range s.others {
		if err := o.stop(); err != nil {
			return err
		}
	}
	if err := s.service.start(spec); err != nil {
		return err
	}
	var left []service
	for _, o := range s.others {
		if o.remove() != nil && o.installed() {
			left = append(left, o)
		}
	}
	s.others = left
	for _, path := range s.stale {
		_ = removeUnitFile(path)
	}
	return nil
}

func (s *nodeService) hint() string {
	hint := s.service.hint()
	if len(s.others) == 0 {
		return hint
	}
	note := "Could not remove what is " + s.othersNote()
	if hint == "" {
		return note
	}
	return note + "\n" + hint
}

// serviceFile is a service of the system's kind, by its file.
type serviceFile interface {
	service
	file() string
	// loadedFile is the file that the service manager has for the service's
	// name, or "" when it has none.
	loadedFile() (string, error)
}

// serviceKind is how a system's services are found.
type serviceKind struct {
	dirs  []string                      // where versions have put their files
	names *regexp.Regexp                // the files' names
	node  func(file string) string      // the data directory a file names, or ""
	at    func(path string) serviceFile // the service of a file
	named func(suffix string) serviceFile
	// unloaded says that a service counts as installed also when the
	// manager has no file for its name now.
	unloaded bool
}

// findService is the service for the node in dataDir: the one installed for
// it, whatever its name, or else one still to be installed, by a name no
// other node's service has.
func (k serviceKind) findService(dataDir string, unknown error) service {
	found := &nodeService{unknown: unknown}
	var installed []serviceFile
	for _, path := range k.filesFor(dataDir) {
		s := k.at(path)
		loaded, err := s.loadedFile()
		switch {
		case err != nil:
			found.unknown = errors.Join(found.unknown, err)
			installed = append(installed, s)
		case loaded == "" && k.unloaded, loaded != "" && realAbs(loaded) == realAbs(path):
			installed = append(installed, s)
		default:
			found.stale = append(found.stale, path)
		}
	}
	if len(installed) == 0 {
		suffix, err := freeSuffix(dataDir, func(suffix string) (bool, error) {
			s := k.named(suffix)
			if k.anothers(s.file(), dataDir) {
				return true, nil
			}
			loaded, err := s.loadedFile()
			return loaded != "" && k.anothers(loaded, dataDir), err
		})
		found.service, found.unknown = k.named(suffix), errors.Join(found.unknown, err)
	} else {
		use := 0
		if len(installed) > 1 && found.unknown == nil {
			for i, s := range installed {
				if _, running := s.state(context.Background()); running {
					use = i
					break
				}
			}
		}
		found.service = installed[use]
		for i, s := range installed {
			if i != use {
				found.others = append(found.others, s)
			}
		}
	}
	if found.unknown != nil {
		found.unknown = fmt.Errorf("cannot tell which background service is this node's: %w", found.unknown)
	}
	return found
}

// anothers says that the service file at path runs another node than the
// one in dataDir. One that does not say which node it runs is taken for
// the node's own.
func (k serviceKind) anothers(path, dataDir string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	d := k.node(string(b))
	return d != "" && realAbs(d) != realAbs(dataDir)
}

// filesFor are the service files, each once, that agentiscaled wrote for
// the node in dataDir, by their name and by the directory in them.
func (k serviceKind) filesFor(dataDir string) []string {
	var found []string
	seen := map[string]bool{}
	for _, dir := range k.dirs {
		if dir = realAbs(dir); seen[dir] {
			continue
		}
		seen[dir] = true
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !k.names.MatchString(e.Name()) {
				continue
			}
			path := filepath.Join(dir, e.Name())
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if d := k.node(string(b)); d != "" && realAbs(d) == realAbs(dataDir) {
				found = append(found, path)
			}
		}
	}
	return found
}

var (
	unitNames     = regexp.MustCompile(`^agentiscaled(-[0-9a-f]{8})?\.service$`)
	unitDataDir   = regexp.MustCompile(`(?m)^ExecStart="(?:[^"\\]|\\.)*" run -data-dir "((?:[^"\\]|\\.)*)"(?: .*)?$`)
	plistNames    = regexp.MustCompile(`^net\.agentiscale\.agentiscaled(\.[0-9a-f]{8})?\.plist$`)
	plistDataDir  = regexp.MustCompile(`<string>run</string>\s*<string>-data-dir</string>\s*<string>([^<]*)</string>`)
	systemdUnword = strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%", "$$", "$")
)

// findSystemdService finds units in the directory the manager reads, in
// ~/.config, under this process's XDG_CONFIG_HOME, and next to dataDir,
// where the default node of a shell with an XDG_CONFIG_HOME has both.
func findSystemdService(dataDir, home string) service {
	dir, err := managerUnitDir(home)
	config := []string{filepath.Join(home, ".config"), filepath.Dir(realAbs(dataDir))}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		config = append(config, xdg)
	}
	dirs := []string{dir}
	for _, c := range config {
		dirs = append(dirs, filepath.Join(c, "systemd", "user"))
	}
	return serviceKind{
		dirs: dirs, names: unitNames, node: unitNode,
		at: func(path string) serviceFile {
			return &systemdService{unit: filepath.Base(path), home: home, dir: filepath.Dir(path)}
		},
		named: func(suffix string) serviceFile {
			return &systemdService{unit: unitOf(suffix), home: home, dir: dir}
		},
	}.findService(dataDir, err)
}

func findLaunchdService(dataDir, home string) service {
	agent := func(label string) *launchdService {
		return &launchdService{label: label, home: home, uid: os.Getuid()}
	}
	return serviceKind{
		dirs: []string{filepath.Dir(agent("").plistPath())}, names: plistNames, node: plistNode,
		at: func(path string) serviceFile {
			return agent(strings.TrimSuffix(filepath.Base(path), ".plist"))
		},
		named: func(suffix string) serviceFile { return agent(labelOf(suffix)) },
		// launchd reads the directory at login alone.
		unloaded: true,
	}.findService(dataDir, nil)
}

// removeUnitFile removes a service file that the manager does not read, and
// the link that enables a unit.
func removeUnitFile(path string) error {
	link := filepath.Join(filepath.Dir(path), "default.target.wants", filepath.Base(path))
	if fi, err := os.Lstat(link); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(link); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// unitNode is the data directory of the node that a unit file written by
// systemdUnit runs, or "".
func unitNode(file string) string {
	if m := unitDataDir.FindStringSubmatch(file); m != nil {
		return systemdUnword.Replace(m[1])
	}
	return ""
}

// plistNode is unitNode for a LaunchAgent written by launchdPlist.
func plistNode(file string) string {
	if m := plistDataDir.FindStringSubmatch(file); m != nil {
		return html.UnescapeString(m[1])
	}
	return ""
}
