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
	// start installs the service, or replaces it, and starts it now and at
	// every login.
	start(serviceSpec) error
	// stop stops a running service and keeps it installed.
	stop() error
	// remove stops the service and uninstalls it.
	remove() error
	// installed says whether the service is installed.
	installed() bool
	// state says whether the service is installed and running, and
	// running whether its process runs now. ctx ends the question to the
	// service manager.
	state(ctx context.Context) (desc string, running bool)
	// hint is advice to print after start, if any.
	hint() string
}

// launchdWait bounds how long a restart waits for launchd to unload the old
// job (longer than launchd's default 20 seconds before it kills a job that
// ignores SIGTERM) and how long it keeps trying to load the new one. Tests
// shorten it.
var launchdWait = struct{ unload, load, poll time.Duration }{30 * time.Second, 5 * time.Second, 250 * time.Millisecond}

// commandRunner runs a system command, which ctx ends; tests replace it.
var commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// newService returns the background service for a node's data directory on
// this system (findService), or nil where agentiscaled has none.
func newService(dataDir string) service {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	switch goruntime.GOOS {
	case "darwin":
		return findLaunchdService(dataDir, home)
	case "linux":
		return findSystemdService(dataDir, home)
	}
	return nil
}

// serviceSuffix tells apart the services of several nodes on one machine,
// each with its own data directory, when they are installed: the node in
// nodestate.HomeConfigDir has none. An installed service keeps its name,
// which another version may have made otherwise (findService).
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

// freeSuffix is serviceSuffix, unless a service of that name runs another
// node: then it is the next suffix that no other node's service has. An
// older version gave the plain name to the default node of a shell with an
// XDG_CONFIG_HOME of its own.
func freeSuffix(dataDir string, others func(suffix string) (bool, error)) (string, error) {
	suffix, dir := serviceSuffix(dataDir), realAbs(dataDir)
	for n := 0; ; n++ {
		if taken, err := others(suffix); err != nil || !taken {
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

// launchdService is a LaunchAgent in ~/Library/LaunchAgents, run in the
// user's GUI session.
type launchdService struct {
	label string
	home  string
	uid   int
}

func (s *launchdService) name() string { return "launchd agent " + s.label }

func (s *launchdService) plistPath() string {
	return filepath.Join(s.home, "Library", "LaunchAgents", s.label+".plist")
}

func (s *launchdService) target() string { return "gui/" + strconv.Itoa(s.uid) + "/" + s.label }

func (s *launchdService) start(spec serviceSpec) error {
	if err := os.MkdirAll(filepath.Dir(s.plistPath()), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(s.plistPath(), []byte(launchdPlist(s.label, spec)), 0o644); err != nil {
		return err
	}
	if err := s.stop(); err != nil {
		return err
	}
	// launchd can still refuse the job for a moment after it is gone, with
	// the same error 5, so try again until the wait is over.
	deadline := time.Now().Add(launchdWait.load)
	for {
		out, err := commandRunner(context.Background(), "launchctl", "bootstrap", "gui/"+strconv.Itoa(s.uid), s.plistPath())
		if err == nil {
			return nil
		}
		if s.loaded() || time.Now().After(deadline) {
			return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
		}
		time.Sleep(launchdWait.poll)
	}
}

// stop unloads the job and waits until launchd has let go of it.
// launchctl bootout can return while the job is still being torn down, and
// a bootstrap in that window fails with "Bootstrap failed: 5: Input/output
// error".
func (s *launchdService) stop() error {
	// bootout fails when the agent is not loaded, which is fine.
	_, _ = commandRunner(context.Background(), "launchctl", "bootout", s.target())
	deadline := time.Now().Add(launchdWait.unload)
	for s.loaded() {
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is still loaded %s after launchctl bootout", s.name(), launchdWait.unload)
		}
		time.Sleep(launchdWait.poll)
	}
	return nil
}

// loaded says whether launchd knows the job, running or not.
func (s *launchdService) loaded() bool {
	_, err := commandRunner(context.Background(), "launchctl", "print", s.target())
	return err == nil
}

func (s *launchdService) remove() error {
	_ = s.stop()
	if err := os.Remove(s.plistPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *launchdService) state(ctx context.Context) (string, bool) {
	if _, err := os.Stat(s.plistPath()); err != nil {
		return "not installed", false
	}
	out, err := commandRunner(ctx, "launchctl", "print", s.target())
	if err != nil {
		return "installed, not loaded", false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "state = "); ok {
			return "installed, " + v, v == "running"
		}
	}
	return "installed", false
}

func (s *launchdService) file() string { return s.plistPath() }

// loadedFile is the file that launchd has for the agent's label, or "" when
// it has none.
func (s *launchdService) loadedFile() (string, error) {
	out, _ := commandRunner(context.Background(), "launchctl", "print", s.target())
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "path = "); ok && filepath.IsAbs(v) {
			return v, nil
		}
	}
	return "", nil
}

func (s *launchdService) installed() bool {
	_, err := os.Stat(s.plistPath())
	return err == nil
}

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
	unit string
	home string
	dir  string // empty is ~/.config/systemd/user
}

// managerUnitDir is the directory where the user's service manager looks
// for the units its owner installs: ~/.config/systemd/user, unless the
// manager itself runs with another XDG_CONFIG_HOME, and then only there. It
// is the manager's that counts, not this process's, so that systemd loads
// the unit, and every command finds the same one.
func managerUnitDir(home string) (string, error) {
	dir := filepath.Join(home, ".config", "systemd", "user")
	ctx, cancel := context.WithTimeout(context.Background(), serviceStateWait)
	defer cancel()
	out, err := commandRunner(ctx, "systemctl", "--user", "show", "--property=UnitPath", "--value")
	if err != nil {
		return dir, fmt.Errorf("systemctl --user show: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// The first is the directory for what systemctl itself changes, next to
	// the one for the owner's units.
	managers, _, ok := strings.Cut(strings.TrimSpace(string(out)), "/systemd/user.control")
	if !ok || !filepath.IsAbs(managers) {
		return dir, nil
	}
	// A process with a HOME of its own still means its own ~/.config, when
	// the manager only has the default one.
	if u, err := user.Current(); err == nil && realAbs(managers) == realAbs(filepath.Join(u.HomeDir, ".config")) {
		return dir, nil
	}
	return filepath.Join(managers, "systemd", "user"), nil
}

func (s *systemdService) name() string { return "systemd user unit " + s.unit }

func (s *systemdService) unitPath() string {
	if s.dir != "" {
		return filepath.Join(s.dir, s.unit)
	}
	return filepath.Join(s.home, ".config", "systemd", "user", s.unit)
}

func (s *systemdService) systemctl(args ...string) error {
	out, err := commandRunner(context.Background(), "systemctl", append([]string{"--user"}, args...)...)
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *systemdService) start(spec serviceSpec) error {
	if err := os.MkdirAll(filepath.Dir(s.unitPath()), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(s.unitPath(), []byte(systemdUnit(spec)), 0o644); err != nil {
		return err
	}
	if err := s.systemctl("daemon-reload"); err != nil {
		return err
	}
	if err := s.systemctl("enable", s.unit); err != nil {
		return err
	}
	return s.systemctl("restart", s.unit)
}

func (s *systemdService) file() string { return s.unitPath() }

// loadedFile is the file that the service manager has for the unit's name,
// or "" when it has none. The name alone does not say which node a unit
// runs: the manager may have another file by it than the one at hand.
func (s *systemdService) loadedFile() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), serviceStateWait)
	defer cancel()
	out, err := commandRunner(ctx, "systemctl", "--user", "show", "--property=FragmentPath", "--value", s.unit)
	if err != nil {
		return "", fmt.Errorf("systemctl --user show %s: %v: %s", s.unit, err, strings.TrimSpace(string(out)))
	}
	path := strings.TrimSpace(string(out))
	if !filepath.IsAbs(path) {
		return "", nil
	}
	return path, nil
}

func (s *systemdService) stop() error {
	if _, err := os.Stat(s.unitPath()); err != nil {
		return nil
	}
	// Stopping a unit that is not running succeeds.
	return s.systemctl("stop", s.unit)
}

func (s *systemdService) remove() error {
	if _, err := os.Stat(s.unitPath()); err != nil {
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

func (s *systemdService) state(ctx context.Context) (string, bool) {
	if _, err := os.Stat(s.unitPath()); err != nil {
		return "not installed", false
	}
	out, _ := commandRunner(ctx, "systemctl", "--user", "is-active", s.unit)
	v := strings.TrimSpace(string(out))
	return "installed, " + v, v == "active"
}

func (s *systemdService) installed() bool {
	_, err := os.Stat(s.unitPath())
	return err == nil
}

// hint tells the owner of a server how to keep the node running after they
// log out: systemd stops a user's units then unless lingering is on.
func (s *systemdService) hint() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	out, err := commandRunner(context.Background(), "loginctl", "show-user", u.Username, "--property=Linger", "--value")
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
