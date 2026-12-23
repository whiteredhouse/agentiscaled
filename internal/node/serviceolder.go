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
	"time"
)

// A node's service is the one whose file names the node's data directory,
// whatever its own name is. Older versions named a service after the
// directory as it was spelled, and put it under the XDG_CONFIG_HOME of the
// shell that installed it, so a node's service may have another name than
// this version gives it (serviceSuffix), and that name may be another
// node's service. A command acts on a service only once the file the
// service manager has for its name is known to be this node's.

// replacingService is a node's service together with what an older version
// installed for the same node. Every command acts on them as on the service
// itself, and start leaves only the service.
type replacingService struct {
	service
	dataDir string
	// older are the services that the manager has for the node under other
	// names.
	older []service
	// ran are those of older that ran when they were stopped.
	ran []service
	// stale are service files for the node that the manager does not read:
	// they run nothing, whatever unit has their name.
	stale []string
	// undone says that start failed and took the service back: the older
	// ones are the node's service still.
	undone bool
}

// serviceTrial is how a service that replaces an older one shows that it
// works: the node answers on its socket, or, as one that has no network yet
// or is halted does not, its process has run steadily for a while. It has
// until limit.
var serviceTrial = struct{ steady, limit, poll time.Duration }{10 * time.Second, 20 * time.Second, 250 * time.Millisecond}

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

func (s *replacingService) stopOlder() error {
	var errs []error
	for _, o := range s.older {
		if _, running := o.state(context.Background()); running {
			s.ran = append(s.ran, o)
		}
		errs = append(errs, o.stop())
	}
	return errors.Join(errs...)
}

func (s *replacingService) remove() error {
	if err := s.removeOlder(); err != nil {
		return err
	}
	if err := s.service.remove(); err != nil {
		return err
	}
	return s.removeStale()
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

func (s *replacingService) removeStale() error {
	for len(s.stale) > 0 {
		if err := removeUnitFile(s.stale[0]); err != nil {
			return err
		}
		s.stale = s.stale[1:]
	}
	return nil
}

// start stops the older services, which hold the node's store, and removes
// them only once the service works in their place. If it doesn't, start
// takes it back, so that never two services are left to start the node at
// login, and a start after that, with which a change is taken back too,
// starts what ran before.
func (s *replacingService) start(spec serviceSpec) error {
	if s.undone {
		return s.resume()
	}
	if err := s.stopOlder(); err != nil {
		return err
	}
	err := s.service.start(spec)
	if len(s.older) == 0 {
		if err == nil {
			// They run nothing: one that can't be removed is no reason to
			// fail.
			_ = s.removeStale()
		}
		return err
	}
	if err == nil {
		err = s.works()
	}
	if err == nil {
		err = s.removeOlder()
	}
	if err == nil {
		_ = s.removeStale()
		return nil
	}
	if uerr := s.undo(); uerr != nil {
		return errors.Join(err, fmt.Errorf("remove %s again: %w", s.service.name(), uerr))
	}
	s.undone = true
	return fmt.Errorf("replace %s: %w", s.older[0].name(), err)
}

// resume starts the older services again that ran, once start took the
// service back that was to replace them.
func (s *replacingService) resume() error {
	if !s.undone {
		return s.service.resume()
	}
	var errs []error
	for _, o := range s.ran {
		errs = append(errs, o.resume())
	}
	return errors.Join(errs...)
}

// works waits until the service that was started shows that it works
// (serviceTrial). Only the start of its process is what a service manager
// answers for.
func (s *replacingService) works() error {
	begin := time.Now()
	var since time.Time // when it was first seen running, without a break
	for {
		desc, running := s.service.state(context.Background())
		now := time.Now()
		switch {
		case !running:
			since = time.Time{}
		case since.IsZero():
			since = now
		}
		if running && (nodeListening(s.dataDir) || now.Sub(since) >= serviceTrial.steady) {
			return nil
		}
		if now.Sub(begin) >= serviceTrial.limit {
			log := filepath.Join(s.dataDir, logFile)
			if u, ok := s.service.(*systemdService); ok {
				log = "'journalctl --user -u " + u.unit + "'"
			}
			return fmt.Errorf("the node does not keep running as %s (%s); see %s", s.service.name(), desc, log)
		}
		time.Sleep(serviceTrial.poll)
	}
}

// undo stops and uninstalls the service, also one whose start failed half
// way, before the manager knew it.
func (s *replacingService) undo() error {
	err := s.service.stop()
	if _, running := s.service.state(context.Background()); running {
		return errors.Join(err, errors.New("it still runs"))
	}
	if err := s.service.remove(); err == nil {
		return nil
	} else if u, ok := s.service.(*systemdService); ok {
		return removeUnitFile(u.unitPath())
	} else {
		return err
	}
}

// removeUnitFile removes a unit file and the link that enables it, without
// the service manager.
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

var (
	unitNames     = regexp.MustCompile(`^agentiscaled(-[0-9a-f]{8})?\.service$`)
	unitDataDir   = regexp.MustCompile(`(?m)^ExecStart="(?:[^"\\]|\\.)*" run -data-dir "((?:[^"\\]|\\.)*)"(?: .*)?$`)
	plistNames    = regexp.MustCompile(`^net\.agentiscale\.agentiscaled(\.[0-9a-f]{8})?\.plist$`)
	plistDataDir  = regexp.MustCompile(`<string>run</string>\s*<string>-data-dir</string>\s*<string>([^<]*)</string>`)
	systemdUnword = strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%", "$$", "$")
)

// findSystemdService is the service for the node in dataDir, with the units
// an older version installed for it: in the directory the manager reads, in
// ~/.config, under this process's XDG_CONFIG_HOME, and next to dataDir,
// where the default node of a shell with an XDG_CONFIG_HOME has both.
func findSystemdService(dataDir, home string) service {
	dir := managerUnitDir(home)
	unit := func(suffix string) *systemdService {
		return &systemdService{unit: unitOf(suffix), home: home, dir: dir}
	}
	s := unit(freeSuffix(dataDir, func(suffix string) bool {
		u := unit(suffix)
		if anothers(u.unitPath(), dataDir, unitNode) {
			return true
		}
		loaded, err := u.loadedFile()
		return err == nil && loaded != "" && anothers(loaded, dataDir, unitNode)
	}))
	dirs := []string{dir, filepath.Join(home, ".config", "systemd", "user"),
		filepath.Join(filepath.Dir(realAbs(dataDir)), "systemd", "user")}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		dirs = append(dirs, filepath.Join(xdg, "systemd", "user"))
	}
	r := &replacingService{service: s, dataDir: dataDir}
	for _, path := range servicesFor(dirs, unitNames, dataDir, unitNode) {
		if realAbs(path) == realAbs(s.unitPath()) {
			continue
		}
		o := &systemdService{unit: filepath.Base(path), home: home, dir: filepath.Dir(path)}
		loaded, err := o.loadedFile()
		switch {
		case err == nil && (loaded == "" || realAbs(loaded) != realAbs(path)):
			r.stale = append(r.stale, path)
		case o.unit != s.unit:
			// Also when the manager does not answer: then a command fails,
			// rather than say that nothing runs.
			r.older = append(r.older, o)
		case !s.installed():
			// The service itself, where the manager has it.
			s.dir = o.dir
		}
	}
	return r
}

// findLaunchdService is the service for the node in dataDir, with the
// LaunchAgents an older version installed for it.
func findLaunchdService(dataDir, home string) service {
	agent := func(label string) *launchdService {
		return &launchdService{label: label, home: home, uid: os.Getuid()}
	}
	s := agent(labelOf(freeSuffix(dataDir, func(suffix string) bool {
		return anothers(agent(labelOf(suffix)).plistPath(), dataDir, plistNode)
	})))
	r := &replacingService{service: s, dataDir: dataDir}
	for _, path := range servicesFor([]string{filepath.Dir(s.plistPath())}, plistNames, dataDir, plistNode) {
		if label := strings.TrimSuffix(filepath.Base(path), ".plist"); label != s.label {
			r.older = append(r.older, agent(label))
		}
	}
	return r
}

// anothers says that the service file at path runs another node than the
// one in dataDir. One that does not say which node it runs is taken for
// this node's.
func anothers(path, dataDir string, node func(file string) string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	d := node(string(b))
	return d != "" && realAbs(d) != realAbs(dataDir)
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
