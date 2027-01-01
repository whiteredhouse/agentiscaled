package node

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
)

// A node's service is the one that runs the node's data directory. Its own
// name says nothing: versions have made it in more than one way, so one
// node's service can have the name another node's would be given now. Every
// command finds the service by the directory and uses it under the name it
// has. A name is made only for a node that has no service yet.
//
// The search changes nothing. It asks the service manager which services
// there are, and gives one that is verified to run the node, or that there
// is none, or an error: a conflict between services that may run the node
// (conflictError), which is its owner's to settle, or that the service
// manager did not say.

// nodeService is the background service of one node, or one still to be
// installed when none may be the node's.
type nodeService struct {
	service
	// uncertain are other services that may run the node too.
	uncertain []foundService
	// leftover are service files for the node that systemd does not read.
	leftover []string
	// source is the file that the service's own is a link to.
	source string
}

// remove removes the service, and leaves what it was a link to.
func (s *nodeService) remove() error {
	if err := s.service.remove(); err != nil {
		return err
	}
	if s.source != "" {
		s.leftover, s.source = append(s.leftover, s.source), ""
	}
	return nil
}

// serviceNotes say what else there is for the node besides its service.
func serviceNotes(svc service) []string {
	s, ok := svc.(*nodeService)
	if !ok {
		return nil
	}
	var notes []string
	if len(s.uncertain) > 0 {
		notes = append(notes, "this may start the node too, and it cannot be told whether it does:"+describeServices(s.uncertain))
	}
	if len(s.leftover) > 0 {
		notes = append(notes, "systemd does not use these service files for this node, and they can be deleted: "+strings.Join(s.leftover, ", "))
	}
	return notes
}

// foundService is a service, by one of agentiscaled's names, that the
// service manager has or reads at the next login.
type foundService struct {
	service
	runs     bool       // its process runs now, not only its restarts
	node     string     // the data directory it is verified to run, or ""
	why      string     // why that is not known
	commands [][]string // each command that it may run, word by word; empty when not known
	look     string     // the shell command that shows it
	removal  string     // the shell command that removes it
}

// mayRun says whether a service of which the node is not known may run the
// one in dataDir: unless each of its commands names another directory.
func (f foundService) mayRun(dataDir string) bool {
	return len(f.commands) == 0 || slices.ContainsFunc(f.commands, func(c []string) bool { return commandMayRun(c, dataDir) })
}

// commandMayRun reads a command as agentiscaled does. What it can't read, or
// names no directory, may run any node.
func commandMayRun(command []string, dataDir string) bool {
	if len(command) < 2 || !isAgentiscaled(command[0]) {
		return true
	}
	fs, args := flag.NewFlagSet("", flag.ContinueOnError), command[1:]
	fs.SetOutput(io.Discard)
	if args[0] == "run" {
		runFlags(fs)
		args = args[1:]
	} else {
		foregroundFlags(fs, &config{})
	}
	if fs.Parse(args) != nil {
		return true
	}
	dir := ""
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "data-dir" {
			dir = f.Value.String()
		}
	})
	return !filepath.IsAbs(dir) || runsNode(dir, dataDir)
}

// isAgentiscaled says whether a program goes by agentiscaled's name, or by
// the one that this binary has.
func isAgentiscaled(program string) bool {
	self, err := cli.StableExecutable()
	return filepath.Base(program) == "agentiscaled" || err == nil && filepath.Base(program) == filepath.Base(self)
}

// conflictError says that services which may run a node have to be settled
// by its owner. No command changes a service or the node then.
type conflictError struct {
	why      string
	services []foundService
}

func (e *conflictError) Error() string {
	return fmt.Sprintf("%s:%s\nStop and remove those that are not needed. One that is to stay for another node has to name its directory: agentiscaled run -data-dir \"DIR\"", e.why, describeServices(e.services))
}

// describeServices lists services. Only for one of several that are verified
// to run the node it gives the command that removes it: any other may be
// something that its owner needs.
func describeServices(services []foundService) string {
	verified := 0
	for _, f := range services {
		if f.node != "" {
			verified++
		}
	}
	var b strings.Builder
	for _, f := range services {
		switch {
		case f.node == "":
			fmt.Fprintf(&b, "\n  %s: %s. To look at it: %s", f.name(), f.why, f.look)
		case verified > 1:
			fmt.Fprintf(&b, "\n  %s: runs this node. To remove it: %s", f.name(), f.removal)
		default:
			fmt.Fprintf(&b, "\n  %s: this node's service. To look at it: %s", f.name(), f.look)
		}
	}
	return b.String()
}

// chooseService is the service for the node in dataDir: the one of found
// that is verified to run it, whatever its name, or else fresh, one still to
// be installed.
func chooseService(dataDir string, found []foundService, fresh func() (service, error)) (*nodeService, error) {
	var verified, uncertain []foundService
	for _, f := range found {
		switch {
		case f.node != "" && runsNode(f.node, dataDir):
			verified = append(verified, f)
		case f.node == "" && f.mayRun(dataDir):
			uncertain = append(uncertain, f)
		}
	}
	all := append(slices.Clone(verified), uncertain...)
	switch {
	case len(verified) > 1:
		return nil, &conflictError{"more than one background service runs the node in " + dataDir, all}
	case len(verified) == 1:
		// A process that runs either has the node's store or fails to get it
		// soon. down and up notice if another service then has the node.
		if len(uncertain) > 0 && !verified[0].runs {
			runs, err := nodeRuns(dataDir)
			if err != nil {
				return nil, err
			}
			if runs {
				return nil, &conflictError{"the node in " + dataDir + " runs, but not by its background service", all}
			}
		}
		return &nodeService{service: verified[0].service, uncertain: uncertain}, nil
	case len(uncertain) > 0:
		return nil, &conflictError{"cannot tell whether a background service runs the node in " + dataDir, all}
	}
	svc, err := fresh()
	if err != nil {
		return nil, err
	}
	return &nodeService{service: svc}, nil
}

// serviceFindWait bounds the questions to the service manager which
// services there are.
var serviceFindWait = 10 * time.Second

var (
	unitNames     = regexp.MustCompile(`^agentiscaled(-[0-9a-f]{8})?\.service$`)
	unitDataDir   = regexp.MustCompile(`(?m)^ExecStart="((?:[^"\\]|\\.)*)" run -data-dir "((?:[^"\\]|\\.)*)"$`)
	launchdNames  = regexp.MustCompile(`^net\.agentiscale\.agentiscaled(\.[0-9a-f]{8})?$`)
	plistCommand  = regexp.MustCompile(`<key>ProgramArguments</key>\s*<array>((?:\s*<string>[^<]*</string>)*)\s*</array>`)
	plistString   = regexp.MustCompile(`<string>([^<]*)</string>`)
	systemdUnword = strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%", "$$", "$")
)

// unitNode is the data directory of the node that a unit file written by
// systemdUnit runs, or "" for any other.
func unitNode(file string) string {
	if m := unitDataDir.FindAllStringSubmatch(file, -1); len(m) == 1 && isAgentiscaled(systemdUnword.Replace(m[0][1])) {
		return systemdUnword.Replace(m[0][2])
	}
	return ""
}

// plistNode is unitNode for a LaunchAgent written by launchdPlist.
func plistNode(file string) string {
	if c := plistArgs(file); len(c) == 4 && isAgentiscaled(c[0]) && c[1] == "run" && c[2] == "-data-dir" {
		return c[3]
	}
	return ""
}

// plistArgs is the command in a LaunchAgent's file, word by word, or nil when
// it can't be told.
func plistArgs(file string) []string {
	if strings.Contains(file, "<!--") || strings.Contains(file, "<key>Program</key>") || strings.Count(file, "<key>ProgramArguments</key>") != 1 {
		return nil
	}
	var words []string
	if m := plistCommand.FindStringSubmatch(file); m != nil {
		for _, w := range plistString.FindAllStringSubmatch(m[1], -1) {
			words = append(words, html.UnescapeString(w[1]))
		}
	}
	return words
}

// errNoManager says that this system does not run systemd at all, as in a
// container. No unit runs then.
var errNoManager = errors.New("systemd does not run on this system")

// askSystemctl asks the user's service manager a question.
func (m *serviceManager) askSystemctl(ctx context.Context, args ...string) (string, error) {
	out, err := m.command(ctx, "systemctl", append([]string{"--user"}, args...)...)
	if err == nil {
		return string(out), nil
	}
	err = fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	if !m.booted() {
		err = fmt.Errorf("%w (%v)", errNoManager, err)
	}
	return "", err
}

// findSystemdService finds the node's unit among those of the manager, and
// files for the node that the manager does not read: in ~/.config, under
// this process's XDG_CONFIG_HOME, and next to dataDir, where the default
// node of a shell with an XDG_CONFIG_HOME has both; when dataDir is a link,
// next to the link too. It is nil on a system without systemd.
func (m *serviceManager) findSystemdService(ctx context.Context, dataDir, home string) (service, error) {
	dir, err := m.managerUnitDir(ctx, home)
	var units []systemdUnitState
	if err == nil {
		units, err = m.systemdUnits(ctx)
	}
	if errors.Is(err, errNoManager) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []foundService
	for _, u := range units {
		if u.inert {
			continue
		}
		f := foundService{service: &systemdService{manager: m, unit: u.id, home: home, path: u.file}, runs: u.runs, node: u.node, why: u.why, commands: u.commands}
		f.removal = "systemctl --user disable --now " + u.id + " && rm " + shellQuote(u.file)
		f.look = "systemctl --user cat " + u.id
		if !exists(u.file) {
			f.look = "systemctl --user status " + u.id
		}
		found = append(found, f)
	}
	s, err := chooseService(dataDir, found, func() (service, error) {
		suffix, err := freeSuffix(dataDir, func(suffix string) (bool, error) {
			there, err := isThere(filepath.Join(dir, unitOf(suffix)))
			return there || slices.ContainsFunc(units, func(u systemdUnitState) bool { return slices.Contains(u.names, unitOf(suffix)) }), err
		})
		return &systemdService{manager: m, unit: unitOf(suffix), home: home, dir: dir}, err
	})
	if err != nil {
		return nil, err
	}

	config := []string{filepath.Join(home, ".config"), filepath.Dir(dataDir), filepath.Dir(realAbs(dataDir))}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		config = append(config, xdg)
	}
	for _, c := range config {
		// A directory that can't be read has nothing that systemd runs.
		files, _ := filepath.Glob(filepath.Join(globQuote(realAbs(c)), "systemd", "user", "agentiscaled*.service"))
		for _, path := range files {
			b, err := os.ReadFile(path)
			if err != nil || !unitNames.MatchString(filepath.Base(path)) || !runsNode(unitNode(string(b)), dataDir) {
				continue
			}
			i := slices.IndexFunc(units, func(u systemdUnitState) bool { return u.file != "" && realAbs(u.file) == realAbs(path) })
			switch {
			case i < 0 && !slices.Contains(s.leftover, path):
				s.leftover = append(s.leftover, path)
			case i >= 0 && runsNode(units[i].node, dataDir) && realAbs(filepath.Dir(units[i].file)) != filepath.Dir(path):
				s.source = path
			}
		}
	}
	return s, nil
}

func globQuote(dir string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(dir)
}

// systemdUnitState is what the user's service manager says of a unit.
type systemdUnitState struct {
	id       string     // the unit's own name, whichever of its names was asked for
	names    []string   // that and its aliases
	file     string     // where the manager has it from
	dropIns  string     // the files that change it
	runs     bool       // it has a process, not only restarts
	inert    bool       // masked: it only has the name
	node     string     // the data directory it is verified to run, or ""
	why      string     // why that is not known
	commands [][]string // foundService.commands
}

// systemdUnits are the units by agentiscaled's names, each once however many
// names, links and files it has.
func (m *serviceManager) systemdUnits(ctx context.Context) ([]systemdUnitState, error) {
	var names []string
	for _, list := range [][]string{
		// All services, since no match for a pattern is a failure too.
		{"list-unit-files", "--type=service", "--full", "--no-legend", "--no-pager"},
		// A unit that runs is known also once its file is gone.
		{"list-units", "--all", "--type=service", "--full", "--plain", "--no-legend", "--no-pager"},
	} {
		out, err := m.askSystemctl(ctx, list...)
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
	return m.showUnits(ctx, names)
}

// showUnits are the units that names are of.
func (m *serviceManager) showUnits(ctx context.Context, names []string) ([]systemdUnitState, error) {
	out, err := m.askSystemctl(ctx, append([]string{"show", "--property=Id", "--property=Names", "--property=LoadState",
		"--property=ActiveState", "--property=MainPID", "--property=FragmentPath", "--property=DropInPaths", "--property=NeedDaemonReload", "--property=ExecStart"}, names...)...)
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
		u := systemdUnitState{id: one("Id"), names: strings.Fields(one("Names")), file: one("FragmentPath"), dropIns: one("DropInPaths")}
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
			u.why = "it runs, but its file is gone"
		default:
			u.node, u.why, u.commands = m.unitRuns(ctx, u, is["ExecStart"], one("NeedDaemonReload") == "yes")
		}
		units = append(units, u)
	}
	return units, nil
}

// unitRuns is the data directory of the node that a unit runs, when its file
// is one that agentiscaled wrote and the manager has the same command from
// it: a drop-in can say otherwise. Else it is "",
// with why, and what its command may be.
func (m *serviceManager) unitRuns(ctx context.Context, u systemdUnitState, execStart []string, changed bool) (node, why string, commands [][]string) {
	b, err := os.ReadFile(u.file)
	if err != nil {
		return "", err.Error(), nil
	}
	node = unitNode(string(b))
	// A $ stays doubled in what systemd answers.
	args := []string{"run", "-data-dir", strings.ReplaceAll(node, "$", "$$")}
	// The program is agentiscaled too, but can be where it was before an
	// update that wrote the file and got no further.
	text := ""
	if len(execStart) == 1 {
		program, argv, _ := strings.Cut(strings.TrimPrefix(execStart[0], "{ path="), " ; argv[]=")
		argv, _, _ = strings.Cut(argv, " ; ignore_errors=")
		if isAgentiscaled(program) {
			text, _ = strings.CutPrefix(argv, program+" ")
		}
	}
	same := node != "" && text == strings.Join(args, " ")
	if same && !strings.ContainsAny(node, " \t") {
		return node, "", nil
	}

	// systemctl joined the words with spaces, so that others can look the same.
	has, err := m.unitArgs(ctx, u.id)
	switch {
	case same && err != nil:
		// It runs that node, or one whose directory the first of these words name.
		for end, c := range node + " " {
			if c == ' ' || c == '\t' {
				commands = append(commands, []string{"agentiscaled", "run", "-data-dir", node[:end]})
			}
		}
		return "", fmt.Sprintf("its data directory has spaces, and systemd's own words for its command could not be read: %v", err), commands
	case same && isAgentiscaled(has[0]) && slices.Equal(has[1:], args):
		return node, "", nil
	case node != "":
		why = "systemd has another command than " + u.file
	default:
		why = "agentiscaled did not write the command in " + u.file
	}
	if err != nil {
		return "", fmt.Sprintf("%s, and it could not be read: %v", why, err), nil
	}
	// The command can change once systemd reads the unit again, or with a
	// variable.
	if node == "" && changed || strings.Contains(strings.Join(has, ""), "$") {
		return "", why, nil
	}
	commands = [][]string{has}
	if node != "" {
		commands = append(commands, []string{"agentiscaled", "run", "-data-dir", node})
	}
	return "", why, commands
}

// unitArgs is the one command that the manager has for a unit, word by word,
// which systemctl does not tell: the program, and its arguments.
func (m *serviceManager) unitArgs(ctx context.Context, unit string) ([]string, error) {
	path := ""
	for i, c := range []byte(unit) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' && i > 0 {
			path += string(rune(c))
		} else {
			path += fmt.Sprintf("_%02x", c)
		}
	}
	out, err := m.command(ctx, "busctl", "--user", "get-property", "org.freedesktop.systemd1",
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
	program := word()
	count, after, _ := strings.Cut(rest, " ")
	n, err := strconv.Atoi(count)
	if !ok || err != nil || n < 1 {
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
	args[0] = program // which its first word need not be
	return args, nil
}

// findLaunchdService finds the node's LaunchAgent among those that launchd
// reads at login and those that it has now.
func (m *serviceManager) findLaunchdService(ctx context.Context, dataDir, home string) (service, error) {
	agent := func(label string) *launchdService {
		return &launchdService{manager: m, label: label, home: home, uid: os.Getuid()}
	}
	entries, err := os.ReadDir(filepath.Dir(agent("").plistPath()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// A job stays loaded without its file until the next login.
	labels, err := m.launchdLabels(ctx, os.Getuid())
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
	for _, label := range labels {
		s := agent(label)
		job, err := s.job(ctx)
		if err != nil {
			return nil, err
		}
		if path := s.plistPath(); job.file != "" && realAbs(job.file) != realAbs(path) {
			// The file here is the one that launchd reads at the next login.
			if b, err := os.ReadFile(path); !errors.Is(err, os.ErrNotExist) {
				found = append(found, foundService{service: agent(label), why: "launchd has this label from " + job.file + " now",
					commands: [][]string{plistArgs(string(b))}, look: "plutil -p " + shellQuote(path)})
			}
			s.path = job.file
		}
		b, err := os.ReadFile(s.plistPath())
		gone := errors.Is(err, os.ErrNotExist)
		if gone && !job.loaded {
			continue
		}
		file := plistArgs(string(b))
		f := foundService{service: s, runs: job.state == "running", look: "plutil -p " + shellQuote(s.plistPath()), removal: "rm " + shellQuote(s.plistPath())}
		if !gone {
			f.commands = append(f.commands, file)
		}
		if job.loaded {
			f.commands = append(f.commands, job.args)
			f.look, f.removal = "launchctl print "+s.target(), "launchctl bootout "+s.target()+" && "+f.removal
		}
		switch node := plistNode(string(b)); {
		case gone:
			// Its command alone does not say who wrote it.
			f.why = "it is loaded, but its file is gone"
		case err != nil:
			f.why = err.Error()
		case node == "":
			f.why = "agentiscaled did not write the command in " + s.plistPath()
		case job.loaded && len(job.args) == 0:
			f.why = "launchd does not say which command it has"
		case job.loaded && !(isAgentiscaled(job.args[0]) && slices.Equal(job.args[1:], file[1:])): // as in unitRuns
			f.why = "launchd has another command than " + s.plistPath()
		default:
			f.node = node
		}
		found = append(found, f)
	}
	s, err := chooseService(dataDir, found, func() (service, error) {
		suffix, err := freeSuffix(dataDir, func(suffix string) (bool, error) {
			there, err := isThere(agent(labelOf(suffix)).plistPath())
			return there || slices.ContainsFunc(found, func(f foundService) bool { return f.name() == agent(labelOf(suffix)).name() }), err
		})
		return agent(labelOf(suffix)), err
	})
	if err != nil {
		return nil, err
	}
	return s, nil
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
