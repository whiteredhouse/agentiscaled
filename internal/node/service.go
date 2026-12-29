package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// The per-user background service that keeps a node running: a
// launchd LaunchAgent on macOS and a systemd user unit on Linux. Never root.

const logFile = "agentiscaled.log"

// serviceSpec is what the service runs: `<exe> run -data-dir <dataDir>`.
type serviceSpec struct {
	exe     string
	dataDir string
	path    string // PATH for the node and its agent CLI
}

type service interface {
	name() string
	// id is the name that the service manager knows it by.
	id() string
	// start installs the service, or replaces it, and starts it now and at
	// every login.
	start(serviceSpec) error
	// stop stops a running service and keeps it installed.
	stop() error
	// remove stops the service and uninstalls it.
	// ready checks, before an installed service is stopped, that it would run
	// the node in dataDir when it is started again.
	ready(dataDir string) error
	remove() error
	// installed says whether the service is installed.
	installed() bool
	// state says whether the service is installed and running, and
	// running whether its process runs now. It fails when the service
	// manager does not say. ctx ends the question to it.
	state(ctx context.Context) (desc string, running bool, err error)
	// hint is advice to print after start, if any.
	hint() string
}

// serviceManager is the user's service manager, launchd or systemd, as the
// commands that find and change a node's service reach it.
type serviceManager struct {
	// command runs a system command, which ctx ends.
	command func(ctx context.Context, name string, args ...string) ([]byte, error)
	// booted says whether systemd runs this system (sd_booted).
	booted func() bool
	// home is the home of the user whose services these are.
	home func() (string, error)
	// wait bounds how long a restart waits for launchd to unload the old job
	// (longer than launchd's default 20 seconds before it kills a job that
	// ignores SIGTERM) and how long it keeps trying to load the new one.
	wait launchdWait
}

type launchdWait struct{ unload, load, poll time.Duration }

// machineServices is this machine's service manager. The tests have one that
// answers as a machine without any (TestMain); a test that needs another
// gives its own to the command, or, when it does not run in parallel, puts it
// here (useServices).
var machineServices = &serviceManager{
	command: func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	},
	booted: func() bool {
		_, err := os.Stat("/run/systemd/system")
		return !errors.Is(err, os.ErrNotExist)
	},
	home: os.UserHomeDir,
	wait: launchdWait{unload: 30 * time.Second, load: 5 * time.Second, poll: 250 * time.Millisecond},
}

// newService returns the background service for a node's data directory on
// this system, installed or still to be, or nil where agentiscaled has none.
// It fails when services are in conflict, or the service manager does not
// say which there are: then the node may have one.
func (m *serviceManager) newService(ctx context.Context, dataDir string) (svc service, err error) {
	home, err := m.home()
	if err != nil {
		// Without HOME it is the account's. A container's user may have none.
		u, uerr := user.Current()
		switch {
		case uerr == nil && u.HomeDir != "":
			home = u.HomeDir
		case goruntime.GOOS == "linux" && !m.booted():
			return nil, nil
		default:
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, serviceFindWait)
	defer cancel()
	switch goruntime.GOOS {
	case "darwin":
		svc, err = m.findLaunchdService(ctx, dataDir, home)
	case "linux":
		svc, err = m.findSystemdService(ctx, dataDir, home)
	}
	if conflict := (*conflictError)(nil); errors.As(err, &conflict) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("cannot tell which background service is this node's: %w", err)
	}
	return svc, nil
}

// serviceSuffix tells apart the services of several nodes on one machine,
// each with its own data directory, when they are installed: the node in
// nodestate.HomeConfigDir has none. An installed service keeps its name,
// which another version may have made otherwise (chooseService).
func serviceSuffix(dataDir string) string {
	dir := realAbs(dataDir)
	if dir == realAbs(nodestate.HomeConfigDir()) {
		return ""
	}
	return hashSuffix(dir)
}

func hashSuffix(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return "-" + hex.EncodeToString(sum[:4])
}

// freeSuffix is serviceSuffix, unless a service has that name: then it is
// the next suffix that is not taken. An older version gave the plain name to
// the default node of a shell with an XDG_CONFIG_HOME of its own.
func freeSuffix(dataDir string, taken func(suffix string) (bool, error)) (string, error) {
	suffix, dir := serviceSuffix(dataDir), realAbs(dataDir)
	for n := 0; ; n++ {
		if is, err := taken(suffix); err != nil || !is {
			return suffix, err
		}
		suffix = hashSuffix(dir + strings.Repeat("/", n))
	}
}

func serviceLabel(dataDir string) string { return labelOf(serviceSuffix(dataDir)) }

func labelOf(suffix string) string {
	return "net.agentiscale.agentiscaled" + strings.Replace(suffix, "-", ".", 1)
}

func unitName(dataDir string) string { return unitOf(serviceSuffix(dataDir)) }

func unitOf(suffix string) string { return "agentiscaled" + suffix + ".service" }

// writeServiceFile writes a service file in one step: half a file would not
// say whose service it is. A link stays one.
func writeServiceFile(path, text string) error {
	if to, err := filepath.EvalSymlinks(path); err == nil {
		path = to
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+newMark+"*")
	if err != nil {
		return err
	}
	defer dropTemp(f.Name())
	_, err = f.WriteString(text)
	if err := errors.Join(err, f.Chmod(0o644), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// launchdService is a LaunchAgent in ~/Library/LaunchAgents, run in the
// user's GUI session.
type launchdService struct {
	manager *serviceManager

	label string
	home  string
	uid   int
	path  string // the agent's file, when launchd has it from elsewhere
}

func (s *launchdService) name() string { return "launchd agent " + s.label }

func (s *launchdService) id() string { return s.label }

func (s *launchdService) plistPath() string {
	if s.path != "" {
		return s.path
	}
	return filepath.Join(s.home, "Library", "LaunchAgents", s.label+".plist")
}

func (s *launchdService) target() string { return "gui/" + strconv.Itoa(s.uid) + "/" + s.label }

func (s *launchdService) start(spec serviceSpec) error {
	if err := os.MkdirAll(filepath.Dir(s.plistPath()), 0o755); err != nil {
		return err
	}
	if err := writeServiceFile(s.plistPath(), launchdPlist(s.label, spec)); err != nil {
		return err
	}
	if err := s.stop(); err != nil {
		return err
	}
	// launchd can still refuse the job for a moment after it is gone, with
	// the same error 5, so try again until the wait is over.
	deadline := time.Now().Add(s.manager.wait.load)
	for {
		out, err := s.manager.command(context.Background(), "launchctl", "bootstrap", "gui/"+strconv.Itoa(s.uid), s.plistPath())
		if err == nil {
			return nil
		}
		if job, _ := s.job(context.Background()); job.loaded || time.Now().After(deadline) {
			return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
		}
		time.Sleep(s.manager.wait.poll)
	}
}

// stop unloads the job and waits until launchd has let go of it.
// launchctl bootout can return while the job is still being torn down, and
// a bootstrap in that window fails with "Bootstrap failed: 5: Input/output
// error".
func (s *launchdService) stop() error {
	// bootout fails when the agent is not loaded, which is fine.
	_, _ = s.manager.command(context.Background(), "launchctl", "bootout", s.target())
	deadline := time.Now().Add(s.manager.wait.unload)
	for {
		job, err := s.job(context.Background())
		if err == nil && !job.loaded {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%s is still loaded %s after launchctl bootout", s.name(), s.manager.wait.unload)
		}
		time.Sleep(s.manager.wait.poll)
	}
}

// launchdJob is what launchd says of a label.
type launchdJob struct {
	loaded bool   // launchd has the job, running or not
	file   string // the file it has it from, if it says so
	state  string
	args   []string // its command, if it says so: the program, and its arguments
}

// launchdHasNone says whether launchctl print answered that launchd has no
// such job, or no GUI session of this user to have it in.
func launchdHasNone(out []byte) bool {
	for _, no := range []string{"Could not find service", "Could not find domain", "Domain does not support specified action"} {
		if strings.Contains(string(out), no) {
			return true
		}
	}
	return false
}

// launchdLabels are the labels, by agentiscaled's names, that launchd knows
// in the user's GUI session: of jobs, and of ones only enabled or disabled.
func (m *serviceManager) launchdLabels(ctx context.Context, uid int) ([]string, error) {
	domain := "gui/" + strconv.Itoa(uid)
	out, err := m.command(ctx, "launchctl", "print", domain)
	if err != nil {
		if launchdHasNone(out) {
			return nil, nil
		}
		return nil, fmt.Errorf("launchctl print %s: %v: %s", domain, err, strings.TrimSpace(string(out)))
	}
	var labels []string
	for _, word := range strings.Fields(string(out)) {
		if word = strings.Trim(word, `"`); launchdNames.MatchString(word) && !slices.Contains(labels, word) {
			labels = append(labels, word)
		}
	}
	return labels, nil
}

// job asks launchd for the agent's job.
func (s *launchdService) job(ctx context.Context) (launchdJob, error) {
	out, err := s.manager.command(ctx, "launchctl", "print", s.target())
	if err != nil {
		if launchdHasNone(out) {
			return launchdJob{}, nil
		}
		return launchdJob{}, fmt.Errorf("launchctl print %s: %v: %s", s.target(), err, strings.TrimSpace(string(out)))
	}
	job := launchdJob{loaded: true}
	inArgs, broken, program := false, false, ""
	for _, line := range strings.Split(string(out), "\n") {
		if inArgs {
			if inArgs = line != "\t}"; inArgs {
				arg, ok := strings.CutPrefix(line, "\t\t")
				job.args, broken = append(job.args, arg), broken || !ok
			}
			continue
		}
		inArgs = line == "\targuments = {"
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "path = "); ok && job.file == "" && filepath.IsAbs(v) {
			job.file = v
		}
		if v, ok := strings.CutPrefix(line, "state = "); ok && job.state == "" {
			job.state = v
		}
		if v, ok := strings.CutPrefix(line, "program = "); ok && program == "" {
			program = v
		}
	}
	if broken { // an argument of several lines
		job.args = nil
	}
	if program != "" && len(job.args) > 0 {
		job.args[0] = program // which its first word need not be
	}
	return job, nil
}

func (s *launchdService) remove() error {
	if err := s.stop(); err != nil {
		return err
	}
	if err := os.Remove(s.plistPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *launchdService) state(ctx context.Context) (string, bool, error) {
	if !s.installed() {
		return "not installed", false, nil
	}
	job, err := s.job(ctx)
	switch {
	case err != nil:
		return "installed, state unknown", false, err
	case !job.loaded:
		return "installed, not loaded", false, nil
	case job.state == "":
		return "installed", false, nil
	}
	return "installed, " + job.state, job.state == "running", nil
}

// ready has nothing to check: start loads the file that it writes.
func (s *launchdService) ready(string) error { return nil }

func (s *launchdService) installed() bool { return exists(s.plistPath()) }

func (s *launchdService) hint() string { return "" }

// launchdPlist is the LaunchAgent of a node. Its ProcessType is Standard, not
// Background: the agents' runs are the node's children and inherit its
// priority, and a background one makes macOS throttle their CPU and disk use,
// which slowed a one-line Claude Code task from about 6 s to about a minute.
func launchdPlist(label string, spec serviceSpec) string {
	esc := html.EscapeString
	log := filepath.Join(spec.dataDir, logFile)
	var env string
	if spec.path != "" {
		env = "\t<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>PATH</key>\n\t\t<string>" + esc(spec.path) + "</string>\n\t</dict>\n"
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + esc(label) + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + esc(spec.exe) + `</string>
		<string>run</string>
		<string>-data-dir</string>
		<string>` + esc(spec.dataDir) + `</string>
	</array>
` + env + `	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ProcessType</key>
	<string>Standard</string>
	<key>StandardOutPath</key>
	<string>` + esc(log) + `</string>
	<key>StandardErrorPath</key>
	<string>` + esc(log) + `</string>
</dict>
</plist>
`
}

// systemdService is a systemd user unit in the directory where the user's
// service manager looks for its owner's units (managerUnitDir).
type systemdService struct {
	manager *serviceManager

	unit string
	home string
	dir  string // empty is ~/.config/systemd/user
	path string // the unit's file, when systemd has it from elsewhere
}

// managerUnitDir is the directory where the user's service manager looks
// for the units its owner installs: ~/.config/systemd/user, unless the
// manager itself runs with another XDG_CONFIG_HOME, and then only there. It
// is the manager's that counts, not this process's, so that systemd loads
// the unit, and every command finds the same one.
func (m *serviceManager) managerUnitDir(ctx context.Context, home string) (string, error) {
	dir := filepath.Join(home, ".config", "systemd", "user")
	out, err := m.askSystemctl(ctx, "show", "--property=UnitPath", "--value")
	if err != nil {
		return dir, err
	}
	// The first is the directory for what systemctl itself changes, next to
	// the one for the owner's units.
	managers, _, ok := strings.Cut(strings.TrimSpace(out), "/systemd/user.control")
	if !strings.Contains(out, "/systemd/user") || ok && !filepath.IsAbs(managers) {
		return dir, fmt.Errorf("systemctl --user show: unknown unit path %q", strings.TrimSpace(out))
	}
	if !ok {
		return dir, nil // systemd before 235 does not say
	}
	// A process with a HOME of its own still means its own ~/.config, when
	// the manager only has the default one.
	if u, err := user.Current(); err == nil && realAbs(managers) == realAbs(filepath.Join(u.HomeDir, ".config")) {
		return dir, nil
	}
	return filepath.Join(managers, "systemd", "user"), nil
}

func (s *systemdService) name() string { return "systemd user unit " + s.unit }

func (s *systemdService) id() string { return s.unit }

func (s *systemdService) unitPath() string {
	if s.path != "" {
		return s.path
	}
	if s.dir != "" {
		return filepath.Join(s.dir, s.unit)
	}
	return filepath.Join(s.home, ".config", "systemd", "user", s.unit)
}

func (s *systemdService) systemctl(args ...string) error {
	out, err := s.manager.command(context.Background(), "systemctl", append([]string{"--user"}, args...)...)
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *systemdService) start(spec serviceSpec) error {
	if err := os.MkdirAll(filepath.Dir(s.unitPath()), 0o755); err != nil {
		return err
	}
	fresh := !s.installed()
	if err := writeServiceFile(s.unitPath(), systemdUnit(spec)); err != nil {
		return err
	}
	if err := s.ready(spec.dataDir); err != nil {
		if fresh {
			// Left there, it would be in the way of the next command.
			if rerr := os.Remove(s.unitPath()); rerr != nil {
				return errors.Join(err, rerr)
			}
			// Until systemd reads that, it knows a unit that does not run.
			_ = s.systemctl("daemon-reload")
		}
		return err
	}
	if err := s.systemctl("enable", s.unit); err != nil {
		return err
	}
	return s.systemctl("restart", s.unit)
}

// ready has systemd read the unit, and checks that it then runs the node in
// dataDir. A drop-in that systemd has not read yet, or that was there before
// the unit, can have it run something else, and systemd does not always say
// that there is one (NeedDaemonReload).
func (s *systemdService) ready(dataDir string) error {
	if err := s.systemctl("daemon-reload"); err != nil {
		return err
	}
	units, err := s.manager.showUnits(context.Background(), []string{s.unit})
	if err != nil {
		return err
	}
	why := "systemd does not find it"
	if len(units) == 1 {
		if runsNode(units[0].node, dataDir) {
			return nil
		}
		why = units[0].why
		if units[0].dropIns != "" {
			why += "; it has drop-ins: " + units[0].dropIns
		}
	}
	return fmt.Errorf("%s would not run the node in %s: %s", s.name(), dataDir, why)
}

func (s *systemdService) stop() error {
	if !s.installed() {
		return nil
	}
	// Stopping a unit that is not running succeeds.
	return s.systemctl("stop", s.unit)
}

func (s *systemdService) remove() error {
	if !s.installed() {
		return nil
	}
	if err := s.systemctl("disable", "--now", s.unit); err != nil {
		return err
	}
	if err := os.Remove(s.unitPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.systemctl("daemon-reload")
}

func (s *systemdService) state(ctx context.Context) (string, bool, error) {
	if !s.installed() {
		return "not installed", false, nil
	}
	// It fails too for a unit that is not active, and then says so.
	out, err := s.manager.command(ctx, "systemctl", "--user", "is-active", s.unit)
	switch v := strings.TrimSpace(string(out)); v {
	case "active", "reloading", "refreshing", "inactive", "failed", "activating", "deactivating", "maintenance", "unknown":
		return "installed, " + v, v == "active", nil
	default:
		return "installed, state unknown", false, fmt.Errorf("systemctl --user is-active %s: %v: %s", s.unit, err, v)
	}
}

func (s *systemdService) installed() bool { return exists(s.unitPath()) }

// hint tells the owner of a server how to keep the node running after they
// log out: systemd stops a user's units then unless lingering is on.
func (s *systemdService) hint() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	out, err := s.manager.command(context.Background(), "loginctl", "show-user", u.Username, "--property=Linger", "--value")
	if err != nil || strings.TrimSpace(string(out)) == "yes" {
		return ""
	}
	return "To keep the node running after you log out (on a server, for example), run:\n  sudo loginctl enable-linger " + u.Username
}

func systemdUnit(spec serviceSpec) string {
	var env string
	if spec.path != "" {
		env = "Environment=" + systemdQuote("PATH="+spec.path) + "\n"
	}
	return `[Unit]
Description=agentiscale node (` + strings.ReplaceAll(spec.dataDir, "%", "%%") + `)
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=` + systemdQuote(spec.exe) + ` run -data-dir ` + systemdQuote(spec.dataDir) + `
` + env + `Restart=always
RestartSec=5
# The node gives each agent run a cgroup of its own below the unit's.
Delegate=yes

[Install]
WantedBy=default.target
`
}

// systemdQuote quotes one word for a unit file: double quotes, with
// backslashes, quotes and specifiers escaped.
func systemdQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$")
	return `"` + r.Replace(s) + `"`
}

// stableExecutable is the path the service should start. A Homebrew install
// runs from a versioned Cellar or Caskroom directory that `brew upgrade`
// removes, so the service starts Homebrew's stable link to it instead, and
// picks up upgrades.
func stableExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return stablePath(exe), nil
}

func stablePath(exe string) string {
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
