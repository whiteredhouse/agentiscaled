package node

import (
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A node's service is the one that runs the node's data directory. Its own
// name says nothing: versions have made it in more than one way, so one
// node's service can have the name another node's would be given now. Every
// command finds the service by the directory and uses it under the name it
// has. A name is made only for a node that has no service yet, so no
// installed service is ever moved to another name.
//
// Which services there are is the service manager's to say, and each
// question has three answers: yes, no, and not known. Not known is never
// taken for no. A manager that does not answer is an error of newService,
// and a service that can't be read is unclear: its name is taken, and it is
// not touched.

// nodeService is the background service of one node (chooseService).
type nodeService struct {
	service
	// others are services installed for the node besides, as when it was set
	// up by two spellings of its directory. They stop and go with the
	// service, and up leaves only the service.
	others []service
	// stale are service files for the node that the service manager does not
	// read. They run nothing, whatever service has their name, unless the
	// manager's configuration changes.
	stale []string
	// sources are the files that the node's own units are links to. They go
	// with the service.
	sources []string
	// unclear are services by agentiscaled's names of which it can't be told
	// which node they run, and why, when none is known to be this node's.
	unclear []string
}

func (s *nodeService) installed() bool { return s.service.installed() || len(s.others) > 0 }

func (s *nodeService) state(ctx context.Context) (string, bool, error) {
	desc, running, err := s.service.state(ctx)
	if note := s.note(); note != "" {
		desc += "; " + note
	}
	return desc, running, err
}

// note says what else there is besides the service, if anything.
func (s *nodeService) note() string {
	if len(s.others) > 0 {
		names := make([]string, len(s.others))
		for i, o := range s.others {
			names[i] = o.name()
		}
		return "installed for this node too, which 'agentiscaled up' removes: " + strings.Join(names, ", ")
	}
	if len(s.unclear) > 0 {
		return "cannot tell which node these run: " + strings.Join(s.unclear, "; ")
	}
	return ""
}

func (s *nodeService) stop() error {
	if !s.installed() {
		return nil
	}
	errs := []error{s.service.stop()}
	for _, o := range s.others {
		errs = append(errs, o.stop())
	}
	return errors.Join(errs...)
}

// remove leaves nothing that starts the node, also when no service is
// installed and only files are left. It fails when another service may.
func (s *nodeService) remove() error {
	var errs []error
	if !s.installed() && len(s.unclear) > 0 {
		errs = append(errs, fmt.Errorf("no background service is known to be this node's, but %s. Remove what is not needed, or end its command with: run -data-dir \"DIR\"", s.note()))
	}
	if s.installed() {
		errs = append(errs, s.service.remove())
		for _, o := range s.others {
			errs = append(errs, o.remove())
		}
	}
	if errors.Join(errs...) == nil {
		s.stale = append(s.stale, s.sources...)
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
	hint, note := s.service.hint(), s.note()
	switch {
	case note == "":
		return hint
	case hint == "":
		return "Note: " + note
	}
	return "Note: " + note + "\n" + hint
}

// foundService is a service, by one of agentiscaled's names, that the
// service manager has or reads at the next login.
type foundService struct {
	service
	running bool
	node    string // the data directory it runs, or "" when that is not known
	why     string // why it is not
}

// chooseService is the service for the node in dataDir: the one of found
// that runs it, whatever its name, or else fresh, one still to be installed.
func chooseService(dataDir string, found []foundService, fresh func() (service, error)) (*nodeService, error) {
	s := &nodeService{}
	for _, f := range found {
		switch {
		case f.node == "":
			s.unclear = append(s.unclear, fmt.Sprintf("%s (%s)", f.name(), f.why))
		case realAbs(f.node) != realAbs(dataDir):
		case s.service == nil:
			s.service = f.service
		case f.running:
			s.service, s.others = f.service, append(s.others, s.service)
		default:
			s.others = append(s.others, f.service)
		}
	}
	if s.service != nil {
		s.unclear = nil
		return s, nil
	}
	var err error
	s.service, err = fresh()
	return s, err
}

// serviceFindWait bounds the questions to the service manager which
// services there are.
var serviceFindWait = 10 * time.Second

var (
	unitNames     = regexp.MustCompile(`^agentiscaled(-[0-9a-f]{8})?\.service$`)
	unitDataDir   = regexp.MustCompile(`(?m)^ExecStart="(?:[^"\\]|\\.)*" run -data-dir "((?:[^"\\]|\\.)*)"$`)
	plistNames    = regexp.MustCompile(`^net\.agentiscale\.agentiscaled(\.[0-9a-f]{8})?\.plist$`)
	plistDataDir  = regexp.MustCompile(`<string>run</string>\s*<string>-data-dir</string>\s*<string>([^<]*)</string>\s*</array>`)
	systemdUnword = strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%", "$$", "$")
)

// unitNode is the data directory of the node that a unit file written by
// systemdUnit runs, or "" for any other.
func unitNode(file string) string {
	if m := unitDataDir.FindAllStringSubmatch(file, -1); len(m) == 1 {
		return systemdUnword.Replace(m[0][1])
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

// errNoManager says that this system does not run systemd at all, as in a
// container. No unit runs then.
var errNoManager = errors.New("systemd does not run on this system")

// systemdBooted says whether systemd runs this system (sd_booted).
var systemdBooted = func() bool {
	_, err := os.Stat("/run/systemd/system")
	return !errors.Is(err, os.ErrNotExist)
}

// askSystemctl asks the user's service manager a question.
func askSystemctl(ctx context.Context, args ...string) (string, error) {
	out, err := commandRunner(ctx, "systemctl", append([]string{"--user"}, args...)...)
	if err == nil {
		return string(out), nil
	}
	err = fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	if !systemdBooted() {
		err = fmt.Errorf("%w (%v)", errNoManager, err)
	}
	return "", err
}

// findSystemdService finds the node's unit among those of the manager, and
// files for the node that the manager does not read: in ~/.config, under
// this process's XDG_CONFIG_HOME, and next to dataDir, where the default
// node of a shell with an XDG_CONFIG_HOME has both.
func findSystemdService(ctx context.Context, dataDir, home string) (service, error) {
	dir, err := managerUnitDir(ctx, home)
	var units []systemdUnitState
	if err == nil {
		units, err = systemdUnits(ctx)
	}
	none := errors.Is(err, errNoManager)
	if err != nil && !none {
		return nil, err
	}

	config := []string{filepath.Join(home, ".config"), filepath.Dir(realAbs(dataDir))}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		config = append(config, xdg)
	}
	var stale, sources []string
	for _, c := range config {
		// A directory that can't be read has nothing that systemd runs.
		files, _ := filepath.Glob(filepath.Join(globQuote(realAbs(c)), "systemd", "user", "agentiscaled*.service"))
		for _, path := range files {
			b, err := os.ReadFile(path)
			if err != nil || !unitNames.MatchString(filepath.Base(path)) || slices.Contains(stale, path) || slices.Contains(sources, path) {
				continue
			}
			if d := unitNode(string(b)); d == "" || realAbs(d) != realAbs(dataDir) {
				continue
			}
			i := slices.IndexFunc(units, func(u systemdUnitState) bool { return u.file != "" && realAbs(u.file) == realAbs(path) })
			switch {
			case i < 0:
				stale = append(stale, path)
			case units[i].node != "" && realAbs(filepath.Dir(units[i].file)) != filepath.Dir(path):
				sources = append(sources, path)
			}
		}
	}
	if none && len(stale) > 0 {
		// Another system may share these files, such as a container's host.
		return nil, fmt.Errorf("%w, and %s is a service for this node", err, strings.Join(stale, ", "))
	}

	var found []foundService
	for _, u := range units {
		if !u.inert {
			found = append(found, foundService{service: &systemdService{unit: u.id, home: home, path: u.file}, running: u.running, node: u.node, why: u.why})
		}
	}
	s, err := chooseService(dataDir, found, func() (service, error) {
		s := &systemdService{home: home, dir: dir}
		s.unit = unitOf(freeSuffix(dataDir, func(suffix string) bool {
			s.unit = unitOf(suffix)
			if _, err := os.Lstat(s.unitPath()); !errors.Is(err, os.ErrNotExist) {
				return true
			}
			return slices.ContainsFunc(units, func(u systemdUnitState) bool { return slices.Contains(u.names, s.unit) })
		}))
		return s, nil
	})
	s.stale, s.sources = stale, sources
	return s, err
}

func globQuote(dir string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(dir)
}

// systemdUnitState is what the user's service manager says of a unit.
type systemdUnitState struct {
	id      string   // the unit's own name, whichever of its names was asked for
	names   []string // that and its aliases
	file    string   // where the manager has it from
	running bool
	inert   bool   // masked: it only has the name
	node    string // the data directory it runs, or "" when that is not known
	why     string // why it is not
}

// systemdUnits are the units by agentiscaled's names, each once however many
// names, links and files it has.
func systemdUnits(ctx context.Context) ([]systemdUnitState, error) {
	var names []string
	for _, list := range [][]string{
		// All services, since no match for a pattern is a failure too.
		{"list-unit-files", "--type=service", "--full", "--no-legend", "--no-pager"},
		// A unit that runs is known also once its file is gone.
		{"list-units", "--all", "--type=service", "--full", "--plain", "--no-legend", "--no-pager"},
	} {
		out, err := askSystemctl(ctx, list...)
		if err != nil {
			return nil, err
		}
		for _, word := range strings.Fields(out) {
			if unitNames.MatchString(word) && !slices.Contains(names, word) {
				names = append(names, word)
			}
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	slices.Sort(names)
	out, err := askSystemctl(ctx, append([]string{"show", "--property=Id", "--property=Names", "--property=LoadState",
		"--property=ActiveState", "--property=FragmentPath", "--property=ExecStart"}, names...)...)
	if err != nil {
		return nil, err
	}
	blocks := strings.Split(strings.TrimSpace(out), "\n\n")
	if len(blocks) != len(names) {
		return nil, fmt.Errorf("systemctl --user show: %d answers for %d units", len(blocks), len(names))
	}
	var units []systemdUnitState
	for _, block := range blocks {
		is := map[string][]string{}
		for _, line := range strings.Split(block, "\n") {
			if k, v, ok := strings.Cut(line, "="); ok && v != "" {
				is[k] = append(is[k], v)
			}
		}
		one := func(k string) string { return strings.Join(is[k], "\n") }
		u := systemdUnitState{id: one("Id"), names: strings.Fields(one("Names")), file: one("FragmentPath")}
		load, active := one("LoadState"), one("ActiveState")
		if !unitNames.MatchString(u.id) || load == "" || active == "" {
			return nil, fmt.Errorf("systemctl --user show: unknown answer %q", block)
		}
		stopped := active == "inactive" || active == "failed"
		u.running = !stopped
		u.inert = load == "masked" && stopped
		if slices.ContainsFunc(units, func(o systemdUnitState) bool { return o.id == u.id }) || load == "not-found" && stopped {
			continue
		}
		if _, err := os.Lstat(u.file); stopped && u.file != "" && errors.Is(err, os.ErrNotExist) {
			continue // uninstalled, and the manager not told yet
		}
		u.node, u.why = unitRuns(u.file, is["ExecStart"])
		units = append(units, u)
	}
	return units, nil
}

// unitRuns is the data directory of the node that a unit runs, when its file
// is one that agentiscaled wrote and the manager has the same from it: a
// file changed since, or a drop-in, can say otherwise. Else it is "", and
// why.
func unitRuns(file string, execStart []string) (node, why string) {
	if file == "" {
		return "", "its file is gone"
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err.Error()
	}
	if node = unitNode(string(b)); node == "" {
		return "", "agentiscaled did not write its command in " + file
	}
	argv := ""
	if len(execStart) == 1 {
		_, argv, _ = strings.Cut(execStart[0], " argv[]=")
		argv, _, _ = strings.Cut(argv, " ; ignore_errors=")
	}
	// The program is another after an update. A $ stays doubled here.
	if !strings.HasSuffix(argv, " run -data-dir "+strings.ReplaceAll(node, "$", "$$")) {
		return "", "systemd has another command than " + file
	}
	return node, ""
}

// findLaunchdService finds the node's LaunchAgent among those that launchd
// reads at login, unless it now has the label from another file.
func findLaunchdService(ctx context.Context, dataDir, home string) (service, error) {
	agent := func(label string) *launchdService {
		return &launchdService{label: label, home: home, uid: os.Getuid()}
	}
	entries, err := os.ReadDir(filepath.Dir(agent("").plistPath()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var found []foundService
	var stale []string
	for _, e := range entries {
		if !plistNames.MatchString(e.Name()) {
			continue
		}
		s := agent(strings.TrimSuffix(e.Name(), ".plist"))
		f := foundService{service: s}
		b, err := os.ReadFile(s.plistPath())
		if err != nil {
			f.why = err.Error()
		} else if f.node = plistNode(string(b)); f.node == "" {
			f.why = "agentiscaled did not write its command in " + s.plistPath()
		}
		if f.node != "" && realAbs(f.node) == realAbs(dataDir) {
			job, err := s.job(ctx)
			if err != nil {
				return nil, err
			}
			if job.file != "" && realAbs(job.file) != realAbs(s.plistPath()) {
				stale = append(stale, s.plistPath())
				continue
			}
			f.running = job.state == "running"
		}
		found = append(found, f)
	}
	s, err := chooseService(dataDir, found, func() (service, error) {
		var s *launchdService
		var asked error
		freeSuffix(dataDir, func(suffix string) bool {
			s = agent(labelOf(suffix))
			if _, err := os.Lstat(s.plistPath()); !errors.Is(err, os.ErrNotExist) {
				return true
			}
			job, err := s.job(ctx)
			asked = err
			return err == nil && job.loaded
		})
		return s, asked
	})
	s.stale = stale
	return s, err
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
