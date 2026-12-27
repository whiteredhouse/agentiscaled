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
	"strconv"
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
	// which node they run, and why.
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
	var notes []string
	if len(s.others) > 0 {
		names := make([]string, len(s.others))
		for i, o := range s.others {
			names[i] = o.name()
		}
		notes = append(notes, "installed for this node too, which 'agentiscaled up' removes: "+strings.Join(names, ", "))
	}
	if len(s.unclear) > 0 {
		notes = append(notes, "cannot tell which node these run: "+strings.Join(s.unclear, "; "))
	}
	return strings.Join(notes, "; ")
}

// serviceNote is the note on a node's service.
func serviceNote(svc service) string {
	if s, ok := svc.(*nodeService); ok {
		return s.note()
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
		s.others, s.stale = nil, append(s.stale, s.sources...)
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
	runs bool   // its process runs now, not only its restarts
	node string // the data directory it runs, or "" when that is not known
	why  string // why it is not
}

// chooseService is the service for the node in dataDir: the one of found
// that runs it, whatever its name, or else fresh, one still to be installed.
// Of several it is the one with a process.
func chooseService(dataDir string, found []foundService, fresh func() (service, error)) (*nodeService, error) {
	s := &nodeService{}
	for _, f := range found {
		switch {
		case f.node == "":
			s.unclear = append(s.unclear, fmt.Sprintf("%s (%s)", f.name(), f.why))
		case !runsNode(f.node, dataDir):
		case s.service == nil:
			s.service = f.service
		case f.runs:
			s.service, s.others = f.service, append(s.others, s.service)
		default:
			s.others = append(s.others, f.service)
		}
	}
	if s.service != nil {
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
	launchdNames  = regexp.MustCompile(`^net\.agentiscale\.agentiscaled(\.[0-9a-f]{8})?$`)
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
// node of a shell with an XDG_CONFIG_HOME has both; when dataDir is a link,
// next to the link too.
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

	config := []string{filepath.Join(home, ".config"), filepath.Dir(dataDir), filepath.Dir(realAbs(dataDir))}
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
			if !runsNode(unitNode(string(b)), dataDir) {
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
	if none {
		if len(stale) > 0 {
			// Another system may share these files, such as a container's host.
			return nil, fmt.Errorf("%w, but there is a unit file for this node: %s. Remove it if no other system uses it, or run the node with -foreground", err, strings.Join(stale, ", "))
		}
		return nil, nil
	}

	var found []foundService
	for _, u := range units {
		if !u.inert {
			found = append(found, foundService{service: &systemdService{unit: u.id, home: home, path: u.file}, runs: u.runs, node: u.node, why: u.why})
		}
	}
	s, err := chooseService(dataDir, found, func() (service, error) {
		suffix, err := freeSuffix(dataDir, func(suffix string) (bool, error) {
			there, err := isThere(filepath.Join(dir, unitOf(suffix)))
			return there || slices.ContainsFunc(units, func(u systemdUnitState) bool { return slices.Contains(u.names, unitOf(suffix)) }), err
		})
		return &systemdService{unit: unitOf(suffix), home: home, dir: dir}, err
	})
	s.stale, s.sources = stale, sources
	return s, err
}

func globQuote(dir string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(dir)
}

// systemdUnitState is what the user's service manager says of a unit.
type systemdUnitState struct {
	id    string   // the unit's own name, whichever of its names was asked for
	names []string // that and its aliases
	file  string   // where the manager has it from
	runs  bool     // it has a process, not only restarts
	inert bool     // masked: it only has the name
	node  string   // the data directory it runs, or "" when that is not known
	why   string   // why it is not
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
		"--property=ActiveState", "--property=MainPID", "--property=FragmentPath",
		"--property=NeedDaemonReload", "--property=DropInPaths", "--property=ExecStart"}, names...)...)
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
		// The name asked for can be an alias of a unit named otherwise.
		if u.id == "" || load == "" || active == "" {
			return nil, fmt.Errorf("systemctl --user show: unknown answer %q", block)
		}
		stopped := active == "inactive" || active == "failed"
		pid := one("MainPID")
		u.runs = pid != "" && pid != "0"
		u.inert = load == "masked" && stopped
		if slices.ContainsFunc(units, func(o systemdUnitState) bool { return o.id == u.id }) || load == "not-found" && stopped {
			continue
		}
		if _, err := os.Lstat(u.file); stopped && u.file != "" && errors.Is(err, os.ErrNotExist) {
			continue // uninstalled, and the manager not told yet
		}
		_, ferr := os.Lstat(u.file)
		switch gone := errors.Is(ferr, os.ErrNotExist); {
		case gone && stopped:
			u.why = "systemd can't load it: " + load
		case gone:
			u.why = "its file is gone; 'systemctl --user stop " + u.id + "' stops it"
		default:
			changed := one("NeedDaemonReload") != "no" || one("DropInPaths") != ""
			u.node, u.why = unitRuns(ctx, u, is["ExecStart"], changed)
		}
		units = append(units, u)
	}
	return units, nil
}

// unitRuns is the data directory of the node that a unit runs, when its file
// is one that agentiscaled wrote and the manager has the same command from
// it: a file changed since, or a drop-in, can say otherwise. Else it is "",
// and why. changed says that systemd knows of such a change.
func unitRuns(ctx context.Context, u systemdUnitState, execStart []string, changed bool) (node, why string) {
	b, err := os.ReadFile(u.file)
	if err != nil {
		return "", err.Error()
	}
	if node = unitNode(string(b)); node == "" {
		return "", "agentiscaled did not write its command in " + u.file
	}
	// The program can be another than the file's, after an update. A $ stays
	// doubled in what systemd answers.
	args := []string{"run", "-data-dir", strings.ReplaceAll(node, "$", "$$")}
	other := "systemd has another command than " + u.file
	if len(execStart) != 1 {
		return "", other
	}
	program, argv, _ := strings.Cut(strings.TrimPrefix(execStart[0], "{ path="), " ; argv[]=")
	argv, _, _ = strings.Cut(argv, " ; ignore_errors=")
	if argv != program+" "+strings.Join(args, " ") {
		return "", other
	}
	// That was joined by spaces: with some in the directory, other arguments
	// can look the same.
	if len(strings.Fields(args[2])) == 1 && !strings.ContainsAny(args[2], " \t\n") {
		return node, ""
	}
	has, err := unitArgs(ctx, u.id)
	switch {
	case err != nil && changed:
		return "", fmt.Sprintf("%s may have changed since systemd read it: %v", u.file, err)
	case err == nil && (len(has) == 0 || !slices.Equal(has[1:], args)):
		return "", other
	}
	// Without a D-Bus session bus, which systemctl does not need, the file is
	// what systemd says it has.
	return node, ""
}

// unitArgs is the command that the manager has for a unit, word by word,
// which systemctl does not tell.
func unitArgs(ctx context.Context, unit string) ([]string, error) {
	path := ""
	for i, c := range []byte(unit) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' && i > 0 {
			path += string(rune(c))
		} else {
			path += fmt.Sprintf("_%02x", c)
		}
	}
	out, err := commandRunner(ctx, "busctl", "--user", "get-property", "org.freedesktop.systemd1",
		"/org/freedesktop/systemd1/unit/"+path, "org.freedesktop.systemd1.Service", "ExecStart")
	if err != nil {
		return nil, fmt.Errorf("busctl --user get-property: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// a(sasbttttuii) 1 "PROGRAM" 4 "PROGRAM" "run" "-data-dir" "DIR" false ...
	unknown := fmt.Errorf("busctl --user get-property: unknown answer %q", out)
	rest, ok := strings.CutPrefix(string(out), "a(sasbttttuii) 1 ")
	word := func() string {
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			ok = false
			return ""
		}
		rest = strings.TrimPrefix(rest[len(quoted):], " ")
		w, err := strconv.Unquote(quoted)
		ok = ok && err == nil
		return w
	}
	word()
	count, after, _ := strings.Cut(rest, " ")
	n, err := strconv.Atoi(count)
	if !ok || err != nil {
		return nil, unknown
	}
	rest = after
	var args []string
	for range n {
		args = append(args, word())
	}
	if !ok {
		return nil, unknown
	}
	return args, nil
}

// findLaunchdService finds the node's LaunchAgent among those that launchd
// reads at login and those that it has now, and files for the node that
// launchd has another job than, by the same label.
func findLaunchdService(ctx context.Context, dataDir, home string) (service, error) {
	agent := func(label string) *launchdService {
		return &launchdService{label: label, home: home, uid: os.Getuid()}
	}
	entries, err := os.ReadDir(filepath.Dir(agent("").plistPath()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// A job stays loaded without its file until the next login.
	labels, err := launchdLabels(ctx, os.Getuid())
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if label, ok := strings.CutSuffix(e.Name(), ".plist"); ok && launchdNames.MatchString(label) && !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
	}
	slices.Sort(labels)

	var found []foundService
	var stale, taken []string
	for _, label := range labels {
		s := agent(label)
		job, err := s.job(ctx)
		if err != nil {
			return nil, err
		}
		if path := s.plistPath(); job.file != "" && realAbs(job.file) != realAbs(path) {
			if b, err := os.ReadFile(path); err == nil && runsNode(plistNode(string(b)), dataDir) {
				stale = append(stale, path)
			}
			s.path = job.file
		}
		b, err := os.ReadFile(s.plistPath())
		if errors.Is(err, os.ErrNotExist) && !job.loaded {
			continue
		}
		taken = append(taken, label)
		s.loaded = job.loaded
		f := foundService{service: s, runs: job.state == "running"}
		f.node = plistNode(string(b))
		switch {
		case errors.Is(err, os.ErrNotExist) && len(job.args) == 4 && slices.Equal(job.args[1:3], []string{"run", "-data-dir"}):
			f.node = job.args[3]
		case errors.Is(err, os.ErrNotExist):
			f.why = "its file is gone; 'launchctl bootout " + s.target() + "' stops it"
		case err != nil:
			f.why = err.Error()
		case f.node == "":
			f.why = "agentiscaled did not write its command in " + s.plistPath()
		case len(job.args) > 0 && !slices.Equal(job.args[1:], []string{"run", "-data-dir", f.node}):
			f.node, f.why = "", "launchd has another command than "+s.plistPath()
		}
		found = append(found, f)
	}
	s, err := chooseService(dataDir, found, func() (service, error) {
		suffix, err := freeSuffix(dataDir, func(suffix string) (bool, error) {
			there, err := isThere(agent(labelOf(suffix)).plistPath())
			return there || slices.Contains(taken, labelOf(suffix)), err
		})
		return agent(labelOf(suffix)), err
	})
	s.stale = stale
	return s, err
}

// isThere says whether path is taken, also by a link that leads nowhere.
func isThere(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// runsNode says whether node, the data directory that a service file names
// or "", is dataDir.
func runsNode(node, dataDir string) bool { return node != "" && realAbs(node) == realAbs(dataDir) }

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
