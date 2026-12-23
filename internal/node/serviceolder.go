package node

import (
	"context"
	"errors"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Older versions named a node's service after its data directory as it was
// spelled, and after the XDG_CONFIG_HOME of the shell that installed it, so
// the service that runs a node may not be the one this version gives it
// (serviceSuffix, managerUnitDir). Two services must never run one node.

// replacingService is a node's service together with those that an older
// version installed for the same node. Every command acts on them as on the
// service itself, and start leaves only the service.
type replacingService struct {
	service
	older []service
}

// replacing is s, together with the older services it stands in for.
func replacing(s service, older []service) service {
	if len(older) == 0 {
		return s
	}
	return &replacingService{service: s, older: older}
}

// name is the name of the service that is installed: an older one until
// start has replaced it.
func (s *replacingService) name() string {
	if len(s.older) > 0 && !s.service.installed() {
		return s.older[0].name()
	}
	return s.service.name()
}

func (s *replacingService) installed() bool {
	return len(s.older) > 0 || s.service.installed()
}

// state is that of the service that runs, if one does.
func (s *replacingService) state(ctx context.Context) (string, bool) {
	desc, running := s.service.state(ctx)
	if running {
		return desc, true
	}
	for i, o := range s.older {
		d, r := o.state(ctx)
		if r || i == 0 && !s.service.installed() {
			desc, running = d+" (installed by an older version; 'agentiscaled up' replaces it)", r
		}
		if r {
			break
		}
	}
	return desc, running
}

func (s *replacingService) stop() error {
	return errors.Join(s.service.stop(), s.stopOlder())
}

func (s *replacingService) remove() error {
	return errors.Join(s.removeOlder(), s.service.remove())
}

// start stops the older services, which hold the node's store, and removes
// them only once the service runs in their place: if it can't be started,
// they still start the node at the next login.
func (s *replacingService) start(spec serviceSpec) error {
	if err := s.stopOlder(); err != nil {
		return err
	}
	if err := s.service.start(spec); err != nil {
		return err
	}
	return s.removeOlder()
}

func (s *replacingService) stopOlder() error {
	var errs []error
	for _, o := range s.older {
		errs = append(errs, o.stop())
	}
	return errors.Join(errs...)
}

func (s *replacingService) removeOlder() error {
	for len(s.older) > 0 {
		if err := s.older[0].remove(); err != nil {
			return err
		}
		s.older = s.older[1:]
	}
	return nil
}

// olderSystemd is a unit an older version installed. The user's service
// manager may not know it, when it is in a directory the manager does not
// read: then it runs nothing, and only its file is there to remove.
type olderSystemd struct{ *systemdService }

func (s olderSystemd) stop() error {
	return s.unlessRunning(s.systemdService.stop())
}

func (s olderSystemd) remove() error {
	if err := s.unlessRunning(s.systemctl("disable", "--now", s.unit)); err != nil {
		return err
	}
	if err := os.Remove(s.unitPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.systemctl("daemon-reload")
}

// unlessRunning is err, a failure to stop the unit, or nil when systemd says
// that the unit does not run all the same.
func (s olderSystemd) unlessRunning(err error) error {
	if err == nil {
		return nil
	}
	out, _ := commandRunner(context.Background(), "systemctl", "--user", "is-active", s.unit)
	switch strings.TrimSpace(string(out)) {
	case "inactive", "failed", "unknown":
		return nil
	}
	return err
}

var (
	unitNames     = regexp.MustCompile(`^agentiscaled(-[0-9a-f]{8})?\.service$`)
	unitDataDir   = regexp.MustCompile(`(?m)^ExecStart="(?:[^"\\]|\\.)*" run -data-dir "((?:[^"\\]|\\.)*)"$`)
	plistNames    = regexp.MustCompile(`^net\.agentiscale\.agentiscaled(\.[0-9a-f]{8})?\.plist$`)
	plistDataDir  = regexp.MustCompile(`<string>run</string>\s*<string>-data-dir</string>\s*<string>([^<]*)</string>`)
	systemdUnword = strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%", "$$", "$")
)

// olderSystemdServices are the units other than s that run the node in
// dataDir: in s's directory, in ~/.config, under this process's
// XDG_CONFIG_HOME, and next to dataDir, where the default node of a shell
// with an XDG_CONFIG_HOME has both.
func olderSystemdServices(s *systemdService, dataDir string) []service {
	config := []string{filepath.Join(s.home, ".config"), filepath.Dir(realAbs(dataDir))}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		config = append(config, xdg)
	}
	dirs := []string{filepath.Dir(s.unitPath())}
	for _, c := range config {
		dirs = append(dirs, filepath.Join(c, "systemd", "user"))
	}
	var older []service
	for _, path := range servicesFor(dirs, unitNames, dataDir, unitNode) {
		o := &systemdService{unit: filepath.Base(path), home: s.home, dir: filepath.Dir(path)}
		// A file of the same name elsewhere is, to systemd, the same unit.
		if o.unit != s.unit {
			older = append(older, olderSystemd{o})
		}
	}
	return older
}

// olderLaunchdServices are the LaunchAgents other than s that run the node
// in dataDir.
func olderLaunchdServices(s *launchdService, dataDir string) []service {
	var older []service
	for _, path := range servicesFor([]string{filepath.Dir(s.plistPath())}, plistNames, dataDir, plistNode) {
		if label := strings.TrimSuffix(filepath.Base(path), ".plist"); label != s.label {
			older = append(older, &launchdService{label: label, home: s.home, uid: s.uid})
		}
	}
	return older
}

// servicesFor are the service files in dirs, each once, that agentiscaled
// wrote, by their name and by what node reads in them, for the node in
// dataDir.
func servicesFor(dirs []string, names *regexp.Regexp, dataDir string, node func(file string) string) []string {
	var found []string
	seen := map[string]bool{}
	for _, dir := range dirs {
		if dir = realAbs(dir); seen[dir] {
			continue
		}
		seen[dir] = true
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !names.MatchString(e.Name()) {
				continue
			}
			path := filepath.Join(dir, e.Name())
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if d := node(string(b)); d != "" && realAbs(d) == realAbs(dataDir) {
				found = append(found, path)
			}
		}
	}
	return found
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
