package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// userManager models the user's systemd. It has the units in dir alone, as
// systemd does with the XDG_CONFIG_HOME it was started with, each as it read
// its file until the next daemon-reload.
type userManager struct {
	t                *testing.T
	services         *serviceManager // what reaches it
	dir              string
	running, enabled map[string]bool
	retrying         map[string]bool      // failed, and systemd starts it again and again
	read             map[string][]string  // the command it read for a unit
	readAt           map[string]time.Time // when its file was from
	dropIn           map[string][]string  // the command that a drop-in gives a unit, once read
	noBus            bool                 // busctl has no session bus
	onStart          func()
	// calls counts the calls of systemctl. The one of number fail fails: with
	// late once it has done its work, and with stays all after it too.
	calls, fail int
	late, stays bool
	question    bool // the one that failed changes nothing
	wordsFailed bool // and was busctl's
}

func newUserManager(t *testing.T, dir string) *userManager {
	t.Helper()
	m := &userManager{t: t, dir: dir, running: map[string]bool{}, enabled: map[string]bool{}, retrying: map[string]bool{}, read: map[string][]string{}, readAt: map[string]time.Time{}, dropIn: map[string][]string{}}
	m.services = &serviceManager{booted: func() bool { return true }, home: os.UserHomeDir}
	m.services.command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "systemctl" && name != "busctl" {
			return []byte("yes\n"), nil
		}
		if name == "busctl" && m.noBus {
			return []byte("Failed to connect to bus: No such file"), errors.New("exit status 1")
		}
		m.calls++
		if m.fail == 0 || m.calls != m.fail && !(m.stays && m.calls > m.fail) {
			return m.systemctl(args[1:])
		}
		if m.calls == m.fail {
			_, m.question = findingUnits(m.dir, args[1:], m.active, nil, nil, nil)
			m.question = m.question || args[1] == "is-active"
			m.wordsFailed = name == "busctl"
		}
		if m.late {
			_, _ = m.systemctl(args[1:])
		}
		return []byte("Failed to connect to bus"), errors.New("exit status 1")
	}
	return m
}

// active is the ActiveState of a unit.
func (m *userManager) active(unit string) string {
	switch {
	case m.running[unit]:
		return "active"
	case m.retrying[unit]:
		return "activating"
	}
	return "inactive"
}

func (m *userManager) systemctl(args []string) ([]byte, error) {
	if out, ok := findingUnits(m.dir, args, m.active, m.read, m.readAt, m.dropIn); ok {
		return out, nil
	}
	unit := unitID(m.dir, args[len(args)-1])
	path := filepath.Join(m.dir, unit)
	known := exists(path)
	switch args[0] {
	case "daemon-reload":
		clear(m.read)
		clear(m.readAt)
	case "is-active":
		if m.running[unit] {
			return []byte("active\n"), nil
		}
		return []byte(m.active(unit) + "\n"), errors.New("exit status 3")
	case "stop", "disable":
		if !known {
			return []byte("Unit " + unit + " not loaded."), errors.New("exit status 5")
		}
		delete(m.running, unit)
		delete(m.retrying, unit)
		if args[0] == "disable" {
			delete(m.enabled, unit)
			// It removes every link to the unit, a linked one's own too.
			for _, name := range units(m.t, m.dir) {
				link := filepath.Join(m.dir, name)
				if fi, err := os.Lstat(link); err == nil && fi.Mode()&os.ModeSymlink != 0 && (name == unit || unitID(m.dir, name) == unit) {
					_ = os.Remove(link)
				}
			}
		}
	case "enable", "restart":
		if !known {
			return []byte("Unit file " + unit + " does not exist."), errors.New("exit status 1")
		}
		if args[0] == "enable" {
			m.enabled[unit] = true
			break
		}
		for other := range m.running {
			if other != unit && m.nodeOf(other) == m.nodeOf(unit) {
				m.t.Errorf("%s was started while %s runs the same node", unit, other)
			}
		}
		m.running[unit] = true
		delete(m.retrying, unit)
		if m.onStart != nil {
			m.onStart()
		}
	default:
		m.t.Errorf("unexpected systemctl %q", args)
	}
	return nil, nil
}

// unitID is the name of the unit in dir that name is, or is an alias of.
func unitID(dir, name string) string {
	if to, err := os.Readlink(filepath.Join(dir, name)); err == nil && (!strings.Contains(to, "/") || filepath.Dir(to) == dir) {
		return filepath.Base(to)
	}
	return name
}

// findingUnits answers systemctl's questions which units there are, with
// those in dir, as systemd 255 does. read has their commands as they were
// read before.
func findingUnits(dir string, args []string, active func(unit string) string, read map[string][]string, readAt map[string]time.Time, dropIn map[string][]string) ([]byte, bool) {
	entries, _ := os.ReadDir(dir)
	out := ""
	switch {
	case args[0] == "get-property": // busctl
		id := strings.TrimPrefix(args[2], "/org/freedesktop/systemd1/unit/")
		id = strings.NewReplacer("_2d", "-", "_2e", ".").Replace(id)
		command := read[id]
		if len(command) == 0 {
			b, _ := os.ReadFile(filepath.Join(dir, id))
			if command = unitCommand(string(b)); len(command) == 0 {
				return nil, true
			}
		}
		out = fmt.Sprintf(`a(sasbttttuii) 1 %q %d`, command[0], len(command))
		for _, word := range command {
			out += fmt.Sprintf(" %q", word)
		}
		out += " false 0 0 0 0 0 0 0\n"
	case args[0] == "list-unit-files":
		for _, e := range entries {
			if !e.IsDir() {
				out += e.Name() + " enabled enabled\n"
			}
		}
	case args[0] == "list-units":
		for unit := range read {
			out += unit + " loaded active running a node\n"
		}
	case args[0] == "show" && args[1] == "--property=UnitPath":
		out = dir + ".control " + dir + " /etc/systemd/user\n"
	case args[0] == "show":
		var blocks []string
		for _, name := range args[1:] {
			if strings.HasPrefix(name, "--") {
				continue
			}
			id := unitID(dir, name)
			path := filepath.Join(dir, id)
			command, known := read[id]
			changed := false
			if b, err := os.ReadFile(path); err == nil {
				now := unitCommand(string(b))
				fi, _ := os.Stat(path)
				drop, dropped := dropIn[id]
				if dropped {
					now = drop
				}
				if at, ok := readAt[id]; known {
					changed = ok && !at.Equal(fi.ModTime()) || dropped && !slices.Equal(command, drop)
				} else {
					command, known = now, true
					if read != nil {
						read[id], readAt[id] = command, fi.ModTime()
					}
				}
			}
			state := active(id)
			pid := map[bool]string{true: "824", false: "0"}[state == "active"]
			if !known {
				blocks = append(blocks, "Id="+id+"\nNames="+id+"\nLoadState=not-found\nActiveState="+state+"\nMainPID="+pid+"\nFragmentPath=")
				continue
			}
			names := id
			for _, e := range entries {
				if e.Name() != id && unitID(dir, e.Name()) == id {
					names += " " + e.Name()
				}
			}
			blocks = append(blocks, "ExecStart={ path="+command[0]+" ; argv[]="+strings.Join(command, " ")+" ; ignore_errors=no ; pid=0 }\nId="+id+"\nNames="+names+
				"\nLoadState=loaded\nActiveState="+state+"\nMainPID="+pid+"\nFragmentPath="+path+
				"\nNeedDaemonReload="+map[bool]string{true: "yes", false: "no"}[changed]+"\nDropInPaths="+map[bool]string{true: path + ".d/x.conf"}[slices.Equal(command, dropIn[id])])
		}
		out = strings.Join(blocks, "\n\n") + "\n"
	default:
		return nil, false
	}
	return []byte(out), true
}

// unitCommand is the command that systemd reads from a unit: its words, with
// a $ still doubled.
func unitCommand(file string) (words []string) {
	_, command, _ := strings.Cut(file, "\nExecStart=")
	command, _, _ = strings.Cut(command, "\n")
	for _, m := range unitWord.FindAllStringSubmatch(command, -1) {
		words = append(words, unitUnquote.Replace(m[1])+m[2])
	}
	return words
}

var (
	unitWord    = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"|(\S+)`)
	unitUnquote = strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%")
)

// nodeOf is the data directory of the node that a unit runs.
func (m *userManager) nodeOf(unit string) string {
	b, _ := os.ReadFile(filepath.Join(m.dir, unit))
	if dir := unitNode(string(b)); dir != "" {
		return realAbs(dir)
	}
	return ""
}

// add installs a unit for the node in dataDir and starts it.
func (m *userManager) add(unit, dataDir string) {
	m.t.Helper()
	write(m.t, filepath.Join(m.dir, unit), systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: dataDir}))
	m.running[unit], m.enabled[unit] = true, true
}

// want checks which units there are, all of them enabled and running.
func (m *userManager) want(want ...string) {
	m.t.Helper()
	slices.Sort(want)
	for what, got := range map[string][]string{
		"installed": units(m.t, m.dir),
		"enabled":   slices.Sorted(maps.Keys(m.enabled)),
		"running":   slices.Sorted(maps.Keys(m.running)),
	} {
		if !slices.Equal(got, want) {
			m.t.Errorf("units %s: %q, want %q", what, got, want)
		}
	}
}

// everything is all there is of units, and the file at path.
func (m *userManager) everything(path string) string {
	m.t.Helper()
	out := fmt.Sprint(m.running, m.enabled)
	for _, p := range append(units(m.t, m.dir), path) {
		if !filepath.IsAbs(p) {
			p = filepath.Join(m.dir, p)
		}
		b, _ := os.ReadFile(p)
		to, _ := os.Readlink(p)
		out += fmt.Sprintf("\n%s -> %s %q", p, to, b)
	}
	return out
}

func units(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names
}

// realServices is the machine's service manager, before TestMain put another
// in its place.
var realServices = machineServices

// useServices makes services the machine's while the test runs, which can't be
// in parallel with others then.
func useServices(t *testing.T, services *serviceManager) {
	t.Helper()
	old := machineServices
	t.Cleanup(func() { machineServices = old })
	machineServices = services
}

// findNodeService is newService, which must find out.
func findNodeService(t *testing.T, dir string) service {
	t.Helper()
	svc, err := machineServices.newService(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// customNode is a node in the default directory of a shell with an
// XDG_CONFIG_HOME of its own, which the user's service manager has too. That
// is the machine's service manager while the test runs, and HOME is a
// directory of the test, so it can't run in parallel.
func customNode(t *testing.T) (dir string, m *userManager) {
	t.Helper()
	withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	dir, m = customNodeOf(t, os.Getenv("HOME"))
	useServices(t, m.services)
	return dir, m
}

// customNodeOf is customNode for a user with the given home, and changes
// nothing that other tests see: the test gives m.services to the commands.
func customNodeOf(t *testing.T, home string) (dir string, m *userManager) {
	t.Helper()
	if goruntime.GOOS != "linux" {
		t.Skip("systemd user units")
	}
	xdg := filepath.Join(t.TempDir(), "custom config")
	dir = filepath.Join(xdg, "agentiscale")
	seedSettledNode(t, dir)
	m = newUserManager(t, filepath.Join(xdg, "systemd", "user"))
	m.services.home = func() (string, error) { return home, nil }
	return dir, m
}

func seedSettledNode(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: "saved-network", MeshURL: mesh.srv.URL, Path: "/old/path"})
}

// plainUnit is the name that an older version gave the service of such a
// node, and that the service of the home's default node gets.
const plainUnit = "agentiscaled.service"

// handUnit is a unit that its owner wrote. Which node it runs is not known.
const handUnit = "[Service]\nExecStart=/usr/local/bin/agentiscaled run\n[Install]\nWantedBy=default.target\n"

// Whatever is installed for a node, and whichever call of systemctl fails,
// once or from then on: a command changes no service but the one that is
// verified to be the node's, and nothing at all in a conflict. It leaves a
// node that ran running unless it was to stop it, and says that it did what
// it did. Without a failure, and again after one, it leaves one service, or
// none.
func TestServiceCommandsInEveryState(t *testing.T) {
	var states []serviceState
	for _, units := range [][]string{nil, {ownUnit}, {plainUnit}, {linkUnit}, {ownUnit, plainUnit}, {linkUnit, ownUnit}, {linkUnit, ownUnit, plainUnit}} {
		for _, running := range append([]string{""}, units...) {
			for _, also := range []string{"", "stale", "linked", "alias", "other", "hand", "named", "unrelated", "retrying"} {
				hasPlain := slices.Contains(units, plainUnit)
				switch {
				case also != "" && len(units) == 3, also == "retrying" && (len(units) == 0 || running == units[0] && len(units) == 1),
					// Which of them runs is tried without these.
					(also == "linked" || also == "alias" || also == "stale") && len(units) > 0 && running != units[0],
					also == "linked" && !hasPlain, also == "alias" && len(units) == 0,
					hasPlain && (also == "other" || also == "hand" || also == "named" || also == "unrelated"):
					continue
				}
				states = append(states, serviceState{units, running, also})
			}
		}
	}

	// Each state has a node and a user of its own, so they are tried in
	// parallel. They share only the settings of the client, in a home that is
	// not this machine's.
	withDefaultDataDir(t)
	var runs atomic.Int64
	t.Cleanup(func() { t.Logf("%d states, %d runs", len(states), runs.Load()) })
	for _, s := range states {
		t.Run(fmt.Sprintf("%s,running=%s,also=%s", strings.Join(s.units, "+"), s.running, s.also), func(t *testing.T) {
			t.Parallel()
			runs.Add(int64(serviceCommandsIn(t, s)))
		})
	}
}

// The units of a serviceState.
const (
	ownUnit   = "OWN" // stands for the name that a new service of the node gets
	linkUnit  = "agentiscaled-4567abcd.service"
	otherUnit = "agentiscaled-0123abcd.service" // another node's
	namedUnit = "my-node.service"

	unrelatedUnit = "[Service]\nExecStart=/usr/local/bin/agentiscaled run -exit-on-halt \"--data-dir=/srv/another node\"\n"
)

// serviceState is what services there are before a command.
type serviceState struct {
	units   []string // installed for the node
	running string
	// also is what else there is: a file by the plain name that nothing
	// reads, or that the plain unit is a link to; a second name for the
	// first unit; a plain unit of another node, one written by hand that
	// may run the node, by its own name or as an alias, or that runs
	// another; or that those of the node that don't run keep failing.
	also string
}

// serviceCommandsIn tries each command, and each failure of it, in one state,
// and returns how many times it ran one.
func serviceCommandsIn(t *testing.T, s serviceState) (tried int) {
	home := t.TempDir()
	dir, m := customNodeOf(t, home)
	own := unitName(dir)
	homeFile := filepath.Join(home, ".config", "systemd", "user", plainUnit)
	def := nodestate.HomeConfigDir()
	saved, err := loadSettings(dir)
	if err := errors.Join(err, os.MkdirAll(filepath.Dir(homeFile), 0o755)); err != nil {
		t.Fatal(err)
	}
	named := func(unit string) string { return strings.Replace(unit, ownUnit, own, 1) }
	set := func() {
		if err := os.RemoveAll(m.dir); err != nil {
			t.Fatal(err)
		}
		m.running, m.enabled, m.retrying, m.fail = map[string]bool{}, map[string]bool{}, map[string]bool{}, 0
		clear(m.read)
		clear(m.readAt)
		_ = os.Remove(homeFile)
		m.add(otherUnit, dir+"-2")
		for _, u := range s.units {
			m.add(named(u), dir)
			if u != s.running {
				delete(m.running, named(u))
				m.retrying[named(u)] = s.also == "retrying"
			}
		}
		if s.also == "stale" {
			write(t, homeFile, systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: dir}))
		}
		switch s.also {
		case "linked":
			if err := errors.Join(os.Rename(filepath.Join(m.dir, plainUnit), homeFile), os.Symlink(homeFile, filepath.Join(m.dir, plainUnit))); err != nil {
				t.Fatal(err)
			}
		case "alias":
			if err := os.Symlink(named(s.units[0]), filepath.Join(m.dir, "agentiscaled-89abcdef.service")); err != nil {
				t.Fatal(err)
			}
		case "other":
			m.add(plainUnit, def)
		case "hand":
			m.add(plainUnit, def)
			write(t, filepath.Join(m.dir, plainUnit), handUnit)
		case "unrelated":
			m.add(plainUnit, def)
			write(t, filepath.Join(m.dir, plainUnit), unrelatedUnit)
		case "named":
			m.add(namedUnit, def)
			write(t, filepath.Join(m.dir, namedUnit), handUnit)
			if err := os.Symlink(filepath.Join(m.dir, namedUnit), filepath.Join(m.dir, plainUnit)); err != nil {
				t.Fatal(err)
			}
		}
		// The manager has read them all.
		if _, err := m.systemctl(append([]string{"show", "--property=Id"}, units(t, m.dir)...)); err != nil {
			t.Fatal(err)
		}
		writeSettings(t, dir, saved)
	}
	ofNode := func(units []string) (own []string) {
		for _, u := range units {
			if unitID(m.dir, u) == u && m.nodeOf(u) == realAbs(dir) {
				own = append(own, u)
			}
		}
		return own
	}
	running := func() []string { return ofNode(slices.Sorted(maps.Keys(m.running))) }

	up := func() error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := false
		m.onStart = func() { started = true; cancel() } // no node runs here to wait for
		// Which node is current depends on the other states: -use=false.
		err := bringUp(ctx, m.services, []string{"-y", "-clients", "none", "-use=false", "-log-level", "debug", "-data-dir", dir}, io.Discard, upOptions{askClients: true, askAgent: true, skill: true})
		m.onStart = nil
		if started && errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	commands := []struct {
		name string
		run  func() error
		left int // services of the node after it
	}{
		{"up", up, 1},
		{"down", func() error { return takeDown(m.services, []string{"-data-dir", dir}, io.Discard) }, 0},
	}

	for _, c := range commands {
		handName := map[string]string{"hand": plainUnit, "named": namedUnit, "unrelated": plainUnit}[s.also]
		mayBe := s.also == "hand" || s.also == "named"
		conflict := len(s.units) > 1 || len(s.units) == 0 && mayBe
		for n := 2; ; n++ {
			// No failure first, then each call before its work, after it,
			// and all from it on.
			fail, late, stays := n/3, n%3 == 1, n%3 == 2 && n > 2
			if late && m.question {
				continue // it has no work
			}
			set()
			before := m.everything(homeFile)
			m.calls, m.fail, m.late, m.stays, m.wordsFailed = 0, fail, late, stays, false
			err := c.run()
			done := m.calls < fail // it has no such call
			m.fail = 0
			tried++
			bad := func(format string, args ...any) {
				t.Errorf("%s in %+v, call %d failing (late %v, stays %v): %v: %s", c.name, s, fail, late, stays, err, fmt.Sprintf(format, args...))
			}

			if !m.running[otherUnit] || !m.enabled[otherUnit] || m.nodeOf(otherUnit) != realAbs(dir+"-2") {
				bad("another node's unit was changed")
			}
			if s.also == "other" && (!m.running[plainUnit] || !m.enabled[plainUnit] || m.nodeOf(plainUnit) != realAbs(def)) {
				bad("the default node's unit was changed")
			}
			if handName != "" {
				if b, _ := os.ReadFile(filepath.Join(m.dir, plainUnit)); !m.running[handName] || !m.enabled[handName] || string(b) != handUnit && string(b) != unrelatedUnit {
					bad("the unit written by hand was changed")
				}
			}
			if (s.also == "stale" || s.also == "linked") && !exists(homeFile) {
				bad("the file in the home is gone")
			}
			now, lerr := loadSettings(dir)
			if lerr != nil {
				t.Fatal(lerr)
			}
			if conflict {
				if m.wordsFailed && err == nil {
					// One is not verified then, and the other is the node's:
					// that one alone may change.
					if left := ofNode(units(t, m.dir)); len(left) < len(s.units)-1+c.left {
						bad("more than one unit is gone: %q left", left)
					}
					continue
				}
				if after := m.everything(homeFile); err == nil || after != before || now.LogLevel != "info" {
					bad("a conflict, and there was\n%s\nand is\n%s", before, after)
				}
				if fail == 0 && !strings.Contains(err.Error(), map[bool]string{true: "To remove it: systemctl --user disable --now ", false: "To look at it: systemctl --user cat "}[len(s.units) > 1]) {
					bad("it does not say what to do")
				}
				if t.Failed() {
					return tried
				}
				if done {
					break
				}
				continue
			}
			switch runs := running(); {
			case err == nil && len(runs) != c.left:
				bad("running %q after it succeeded", runs)
			case err == nil && c.left == 0 && len(ofNode(units(t, m.dir))) > 0:
				bad("%q still installed after it succeeded", ofNode(units(t, m.dir)))
			case err == nil && c.name == "up" && len(s.units) > 0 && runs[0] != named(s.units[0]):
				bad("%s took the place of the one there was", runs[0])
			case err == nil && c.name == "up" && now.Service != runs[0]:
				bad("%s runs, and %q is saved", runs[0], now.Service)
			case err == nil && c.name == "up" && now.LogLevel != "debug":
				bad("the settings are not changed")
			case err != nil && c.name == "up" && s.running != "" && !stays && (len(runs) != 1 || now.LogLevel != "info"):
				bad("running %q with log level %s; the node ran before, with info", runs, now.LogLevel)
			case err != nil && fail == 0:
				bad("it failed")
			}
			// Once nothing fails, it is as it should be: at once, or when
			// the command is given again.
			if err != nil || fail > 0 {
				// Once the node's own is gone, the other may be its.
				gone := c.left == 0 && mayBe
				if err := c.run(); err != nil && !(gone && strings.Contains(err.Error(), "cannot tell whether a background service runs the node")) {
					bad("again: %v", err)
				}
			}
			if got := ofNode(units(t, m.dir)); len(got) != c.left || !slices.Equal(got, running()) || c.left == 1 && !m.enabled[got[0]] {
				bad("in the end installed %q, running %q, enabled %v", got, running(), m.enabled)
			}
			if t.Failed() {
				return tried
			}
			if done {
				break
			}
		}
	}
	return tried
}

// up stops the node's service, whatever its name, before it opens the
// node's store, and starts it under the name it has.
func TestUpKeepsTheServicesName(t *testing.T) {
	dir, m := customNode(t)
	m.add(plainUnit, dir)
	if unitName(dir) == plainUnit {
		t.Fatalf("a new service would be named %s too", plainUnit)
	}
	store, err := meshnode.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	run := machineServices.command
	machineServices.command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if slices.Contains(args, "stop") {
			store.Close()
		}
		return run(ctx, name, args...)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.onStart = cancel // no node runs here to wait for
	var out bytes.Buffer
	if err := RunUp(ctx, []string{"-y", "-clients", "none", "-data-dir", dir}, &out); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("up: %v\n%s", err, &out)
	}
	m.want(plainUnit)
	if b, _ := os.ReadFile(filepath.Join(m.dir, plainUnit)); strings.Contains(string(b), "/old/agentiscaled") {
		t.Errorf("the service still runs the old executable:\n%s", b)
	}
}

// The settings keep the name of the service that a command selected to start,
// whatever gave it that name, until a command selects one of another name.
func TestTheServicesNameIsSaved(t *testing.T) {
	dir, m := customNode(t)
	saved := func(what, want string) {
		t.Helper()
		if s, err := loadSettings(dir); err != nil || s.Service != want {
			t.Errorf("%s: saved service %q, %v; want %q", what, s.Service, err, want)
		}
	}
	up := func(args ...string) {
		t.Helper()
		// No node runs here to wait for: up stops once it has started it.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m.onStart = cancel
		if err := RunUp(ctx, append([]string{"-y", "-clients", "none", "-data-dir", dir}, args...), io.Discard); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("up: %v", err)
		}
	}
	m.add(plainUnit, dir) // by an older version
	saved("before", "")

	// A change of the agents that restarts the service.
	s, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	by := &withRestart{serviceChange: serviceChange{dataDir: dir, out: io.Discard}, ctx: context.Background(), force: true}
	if err := (&settingsChange{dataDir: dir, before: s, after: s, warn: t.Logf}).apply(by); err != nil {
		t.Fatal(err)
	}
	saved("a change of the agents", plainUnit)

	s.Service = ""
	writeSettings(t, dir, s)
	up()
	saved("up", plainUnit)
	up("-foreground")
	saved("up -foreground", plainUnit)
	if err := RunDown([]string{"-data-dir", dir}, io.Discard); err != nil {
		t.Fatal(err)
	}
	saved("down", plainUnit)
	up("-foreground=false")
	saved("up of a new one", unitName(dir))
	m.want(unitName(dir))
}

// Another node may have the name that a node's service would be given.
func TestServiceNameOfAnotherNode(t *testing.T) {
	custom, m := customNode(t)
	m.add(plainUnit, custom)
	def := nodestate.HomeConfigDir()
	if unitName(def) != plainUnit {
		t.Fatalf("the default node's service is to be %s, not %s", unitName(def), plainUnit)
	}
	if svc := findNodeService(t, def); svc.installed() {
		t.Errorf("%s is taken for the default node's", svc.name())
	}
	var out bytes.Buffer
	if err := RunDown([]string{"-data-dir", def}, &out); err != nil || !strings.Contains(out.String(), "has no background service installed") {
		t.Errorf("down of a node without a service: %v\n%s", err, &out)
	}
	m.want(plainUnit)
	if err := findNodeService(t, def).start(serviceSpec{exe: "/new/agentiscaled", dataDir: def}); err != nil {
		t.Fatal(err)
	}
	own := unitOf(hashSuffix(realAbs(def)))
	m.want(plainUnit, own)
	if m.nodeOf(plainUnit) != realAbs(custom) || m.nodeOf(own) != realAbs(def) {
		t.Errorf("%s runs %s, and %s runs %s", plainUnit, m.nodeOf(plainUnit), own, m.nodeOf(own))
	}
	if svc := findNodeService(t, def); !svc.installed() || !strings.HasSuffix(svc.name(), own) {
		t.Errorf("the default node's service is not found again: %s", svc.name())
	}
}

// A unit file the manager does not read may have the name of another
// node's service.
func TestStaleUnitWithAnotherNodesName(t *testing.T) {
	var out bytes.Buffer
	for name, run := range map[string]func(dir string) error{
		"up": func(dir string) error {
			svc := findNodeService(t, dir)
			err := svc.start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir})
			printServiceNotes(&out, svc)
			return err
		},
		"down":  func(dir string) error { return RunDown([]string{"-data-dir", dir}, &out) },
		"reset": func(dir string) error { return RunReset(context.Background(), []string{"-data-dir", dir}, &out) },
	} {
		t.Run(name, func(t *testing.T) {
			out.Reset()
			dir, was := customNode(t)
			was.add(plainUnit, dir)
			stale := filepath.Join(was.dir, plainUnit)
			link := filepath.Join(was.dir, "default.target.wants", plainUnit)
			if err := os.Mkdir(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(stale, link); err != nil {
				t.Fatal(err)
			}
			// Now the manager runs without the XDG_CONFIG_HOME of that shell,
			// and has the home's default node under the name.
			m := newUserManager(t, filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user"))
			useServices(t, m.services)
			m.add(plainUnit, nodestate.HomeConfigDir())
			if err := run(dir); err != nil {
				t.Fatal(err)
			}
			want := []string{plainUnit}
			if name == "up" {
				want = append(want, unitName(dir))
			}
			m.want(want...)
			if _, err := os.Lstat(link); !exists(stale) || err != nil || !strings.Contains(out.String(), "can be deleted: "+stale+"\n") {
				t.Errorf("the file nothing reads is gone, or not named:\n%s", &out)
			}
		})
	}
}

// While the manager does not say which units it has, no command goes on as
// if there were none, wherever they are.
func TestServiceOfASilentManager(t *testing.T) {
	dir, m := customNode(t)
	m.add(plainUnit, dir)
	run := machineServices.command
	for _, silent := range []string{"--property=UnitPath", "list-unit-files", "list-units", "--property=FragmentPath"} {
		machineServices.command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if slices.Contains(args, silent) {
				return []byte("Failed to connect to bus"), errors.New("exit status 1")
			}
			return run(ctx, name, args...)
		}
		for what, command := range map[string]func(io.Writer) error{
			"up": func(out io.Writer) error {
				return RunUp(context.Background(), []string{"-y", "-clients", "none", "-data-dir", dir}, out)
			},
			"down":  func(out io.Writer) error { return RunDown([]string{"-data-dir", dir}, out) },
			"reset": func(out io.Writer) error { return RunReset(context.Background(), []string{"-data-dir", dir}, out) },
		} {
			if err := command(io.Discard); err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
				t.Errorf("%s without %s = %v, want the manager's failure", what, silent, err)
			}
		}
		if !hasIdentity(dir) || !nodeThere(machineServices, dir) {
			t.Errorf("without %s the node's identity is gone", silent)
		}
		var out bytes.Buffer
		if err := RunStatus(context.Background(), []string{"-data-dir", dir}, &out); err != nil || !strings.Contains(out.String(), "Service:  cannot tell which background service is this node's: systemctl") {
			t.Errorf("status without %s: %v\n%s", silent, err, &out)
		}
	}
	machineServices.command = run
	m.want(plainUnit)
}

// A system that does not run systemd, such as a container, has no service,
// and up says how to run the node, also when there is a file for one.
func TestServiceWithoutSystemd(t *testing.T) {
	dir, m := customNode(t)
	machineServices.command = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("not found") }
	if svc, err := machineServices.newService(context.Background(), dir); err == nil {
		t.Errorf("%s, installed %v, though systemd does not answer", svc.name(), svc.installed())
	}
	machineServices.booted = func() bool { return false }
	write(t, filepath.Join(m.dir, plainUnit), systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: dir}))
	if svc := findNodeService(t, dir); svc != nil {
		t.Errorf("%s, though systemd does not run", svc.name())
	}
	var out bytes.Buffer
	if err := RunUp(context.Background(), []string{"-y", "-clients", "none", "-data-dir", dir}, &out); err != nil || !strings.Contains(out.String(), "No background service on this system; run the node yourself:") {
		t.Errorf("up: %v\n%s", err, &out)
	}
	if files := units(t, filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user")); len(files) > 0 {
		t.Errorf("up wrote %q", files)
	}
}

// A directory for the services that can't be used ends the search for a
// name, rather than making every name look taken.
func TestServiceDirectoryThatCantBeUsed(t *testing.T) {
	dir, m := customNode(t)
	write(t, m.dir, "not a directory")
	if _, err := machineServices.newService(context.Background(), dir); err == nil || !strings.Contains(err.Error(), m.dir) {
		t.Errorf("units: %v", err)
	}
	home := t.TempDir()
	write(t, filepath.Join(home, "Library", "LaunchAgents"), "not a directory")
	machineServices.command = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Could not find service"), errors.New("exit status 113")
	}
	if _, err := machineServices.findLaunchdService(context.Background(), dir, home); err == nil {
		t.Error("agents: no error")
	}
}

// systemctl does not need the D-Bus session bus that busctl does. Without it
// a directory with spaces can't be verified; any other can.
func TestServiceWithoutASessionBus(t *testing.T) {
	spaces, m := customNode(t)
	m.noBus = true
	m.add(plainUnit, spaces)
	if _, err := machineServices.newService(context.Background(), spaces); err == nil || !strings.Contains(err.Error(), plainUnit) || !strings.Contains(err.Error(), "Failed to connect to bus: No such file") {
		t.Errorf("a directory with spaces: %v", err)
	}
	dir, err := os.MkdirTemp("/tmp", "plain") // $TMPDIR may have a space
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	seedSettledNode(t, dir)
	if svc := findNodeService(t, dir); svc.installed() {
		t.Errorf("%s is taken for the service of %s", svc.name(), dir)
	}
	m.add(unitName(dir), dir)
	if svc := findNodeService(t, dir); !svc.installed() || svc.remove() != nil {
		t.Errorf("%s is not found, or can't be removed", svc.name())
	}
	m.want(plainUnit)
}

// Another service may run the node beside its own one: that is a conflict
// when its own one does not run it and something does.
func TestServiceBesideAnUncertainOne(t *testing.T) {
	t.Parallel()
	const hand = "agentiscaled-0123abcd.service"
	for _, c := range []struct {
		name          string
		running, held bool
		conflict      bool
	}{
		{name: "it runs", running: true, held: true},
		{name: "nothing runs the node"},
		{name: "something else runs the node", held: true, conflict: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, m := customNodeOf(t, t.TempDir())
			m.add(plainUnit, dir)
			m.add(hand, dir)
			write(t, filepath.Join(m.dir, hand), handUnit)
			if !c.running {
				delete(m.running, plainUnit)
			}
			if c.held {
				store, err := meshnode.NewStore(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				run := m.services.command
				m.services.command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if slices.Contains(args, "disable") {
						store.Close()
					}
					return run(ctx, name, args...)
				}
			}
			before := m.everything(m.dir)
			var out bytes.Buffer
			err := takeDown(m.services, []string{"-data-dir", dir}, &out)
			if c.conflict {
				if err == nil || !strings.Contains(err.Error(), "runs, but not by its background service") || m.everything(m.dir) != before {
					t.Errorf("down: %v\n%s", err, &out)
				}
				return
			}
			if err != nil || !strings.Contains(out.String(), "Note: this may start the node too") || !strings.Contains(out.String(), "To look at it: systemctl --user cat "+hand) || strings.Contains(out.String(), "To remove it") {
				t.Errorf("down: %v, want it to warn of %s\n%s", err, hand, &out)
			}
			m.want(hand)
		})
	}
}

// A service that waited for the node's store has it once the node's own one
// stops: up fails then, starts the node's again, and names the other.
func TestUpNamesTheServiceThatTookTheStore(t *testing.T) {
	const hand = "agentiscaled-0123abcd.service"
	dir, m := customNode(t)
	m.add(plainUnit, dir)
	m.add(hand, dir)
	write(t, filepath.Join(m.dir, hand), handUnit)
	store, err := meshnode.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var out bytes.Buffer
	err = RunUp(context.Background(), []string{"-y", "-clients", "none", "-data-dir", dir}, &out)
	if err == nil || !strings.Contains(err.Error(), "another agentiscaled is using") || !strings.Contains(out.String(), "Note: this may start the node too") || !strings.Contains(out.String(), hand) {
		t.Errorf("up: %v\n%s", err, &out)
	}
	m.want(plainUnit, hand)
}

// What a command may run, read as agentiscaled reads it.
func TestCommandMayRun(t *testing.T) {
	const a = "/bin/agentiscaled"
	for _, c := range []struct {
		want    bool
		command []string
	}{
		{true, nil},
		{true, []string{a}},
		{true, []string{a, "run"}},
		{true, []string{a, "run", "-data-dir", "/srv/node"}},
		{true, []string{a, "run", "-exit-on-halt", "--data-dir=/srv/node/x/.."}},
		{true, []string{a, "run", "-data-dir", "node"}},
		{true, []string{a, "run", "-data-dir"}},
		{true, []string{a, "run", "-data-dir", "/srv/b", "-data-dir", "/srv/node"}},
		{true, []string{a, "-data-dir", "/srv/node", "-log-level", "debug"}},
		// A directory in the value of another flag, or after the flags.
		{true, []string{a, "-agent-description", "see -data-dir /srv/b"}},
		{true, []string{a, "-agent-description", "-data-dir=/srv/b"}},
		{true, []string{a, "run", "x", "-data-dir", "/srv/b"}},
		{true, []string{a, "run", "-not-a-flag", "-data-dir", "/srv/b"}},
		{true, []string{"/bin/sh", "-c", "agentiscaled run", "-data-dir", "/srv/b"}},
		{true, []string{"/bin/sh", "run", "-data-dir", "/srv/b"}},

		{false, []string{a, "run", "-data-dir", "/srv/node2"}},
		{false, []string{a, "run", "-exit-on-halt", "--data-dir=/srv/another node"}},
		{false, []string{a, "run", "-idle-exit", "5m", "-data-dir", "/srv/b"}},
		{false, []string{a, "-agent", "codex", "-data-dir", "/srv/b"}},
	} {
		if got := commandMayRun(c.command, "/srv/node"); got != c.want {
			t.Errorf("%q: %v, want %v", c.command, got, c.want)
		}
	}
}

// What a unit that agentiscaled did not write may run is known from its words
// alone: joined with spaces, they can seem to name another directory.
func TestUnitThatOnlySeemsToNameAnotherNode(t *testing.T) {
	const hand = "agentiscaled-0123abcd.service"
	for name, c := range map[string]struct {
		command         string
		noBus, conflict bool
		reread          string
	}{
		"in another argument": {command: `/bin/agentiscaled -agent-description "see -data-dir /srv/b"`, conflict: true},
		"another program":     {command: `/bin/sh -c "agentiscaled run" -data-dir /srv/b`, conflict: true},
		"a variable":          {command: `/bin/agentiscaled run -data-dir /srv/$NODE`, conflict: true},
		"no bus":              {command: `/bin/agentiscaled run -data-dir /srv/b`, noBus: true, conflict: true},
		"changed since":       {command: `/bin/agentiscaled run -data-dir /srv/b`, reread: `/bin/agentiscaled run`, conflict: true},
		"names it":            {command: `/bin/agentiscaled run -exit-on-halt -data-dir /srv/b`},
	} {
		t.Run(name, func(t *testing.T) {
			dir, m := customNode(t)
			m.add(hand, dir)
			write(t, filepath.Join(m.dir, hand), "[Service]\nExecStart="+c.command+"\n")
			if m.noBus = c.noBus; c.reread != "" {
				m.read[hand], m.readAt[hand] = strings.Fields(c.command), time.Now().Add(-time.Hour)
				write(t, filepath.Join(m.dir, hand), "[Service]\nExecStart="+c.reread+"\n")
			}
			delete(m.running, hand) // it starts at the next login
			var out bytes.Buffer
			err := RunReset(context.Background(), []string{"-data-dir", dir}, &out)
			if !c.conflict {
				if err != nil {
					t.Errorf("reset: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "To look at it: systemctl --user cat "+hand) || strings.Contains(err.Error(), "To remove it") || !exists(filepath.Join(dir, meshnode.StoreFile)) {
				t.Errorf("reset: %v, want a conflict that changes nothing\n%s", err, &out)
			}
		})
	}
}

// systemd would start a unit with what it reads then, not with what it has:
// up and a change of the agents don't stop one that would run something else,
// and start none that does.
func TestUnitWithADropIn(t *testing.T) {
	elsewhere := []string{"/bin/agentiscaled", "run", "-data-dir", "/srv/b"}
	var dir string
	up := func() error {
		return RunUp(context.Background(), []string{"-y", "-clients", "none", "-log-level", "debug", "-data-dir", dir}, io.Discard)
	}
	for name, run := range map[string]func() error{
		"up": up,
		"a change of the agents": func() error {
			s, err := loadSettings(dir)
			if err != nil {
				return err
			}
			by := &withRestart{serviceChange: serviceChange{dataDir: dir, out: io.Discard}, ctx: context.Background(), force: true}
			after := s
			after.LogLevel = "debug"
			return (&settingsChange{dataDir: dir, before: s, after: after, warn: t.Logf}).apply(by)
		},
	} {
		var m *userManager
		dir, m = customNode(t)
		m.add(plainUnit, dir)
		findNodeService(t, dir) // systemd has read it
		m.dropIn[plainUnit] = elsewhere
		before := m.everything(m.dir)
		stops := 0
		sysctl := machineServices.command
		machineServices.command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if slices.Contains(args, "stop") || slices.Contains(args, "restart") {
				stops++
			}
			return sysctl(ctx, name, args...)
		}
		if err := run(); err == nil || !strings.Contains(err.Error(), plainUnit+" would not run the node in "+dir) || stops > 0 || m.everything(m.dir) != before {
			t.Errorf("%s with a drop-in that systemd has not read: %v, %d stops", name, err, stops)
		}
		if s, err := loadSettings(dir); err != nil || s.LogLevel != "info" {
			t.Errorf("%s: settings %+v, %v", name, s, err)
		}
	}

	// A unit that is not started is not left there: the node has none.
	for name, c := range map[string]struct {
		change func(m *userManager, unit string)
		why    string
	}{
		"a drop-in for the new unit": {func(m *userManager, unit string) { m.dropIn[unit] = elsewhere }, ".service.d/x.conf"},
		"no session bus":             {func(m *userManager, _ string) { m.noBus = true }, "Failed to connect to bus"},
	} {
		var m *userManager
		dir, m = customNode(t) // it has a space
		unit := findNodeService(t, dir).(*nodeService).service.(*systemdService).unit
		c.change(m, unit)
		if err := up(); err == nil || !strings.Contains(err.Error(), unit+" would not run the node in "+dir) || !strings.Contains(err.Error(), c.why) {
			t.Errorf("up with %s: %v", name, err)
		}
		m.want()
		if err := RunDown([]string{"-data-dir", dir}, io.Discard); err != nil {
			t.Errorf("down after up with %s: %v", name, err)
		}
		if err := RunReset(context.Background(), []string{"-data-dir", dir}, io.Discard); err != nil {
			t.Errorf("reset after up with %s: %v", name, err)
		}
	}
}

// down says when the node still runs, by something that it does not know,
// and when it can't tell.
func TestDownOfANodeThatRunsOn(t *testing.T) {
	t.Parallel()
	dir, m := customNodeOf(t, t.TempDir())
	m.add(plainUnit, dir)
	store, err := meshnode.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := takeDown(m.services, []string{"-data-dir", dir}, io.Discard); err == nil || !strings.Contains(err.Error(), "stopped systemd user unit "+plainUnit+", but the node in "+dir+" still runs") {
		t.Errorf("down of a node that runs on: %v", err)
	}
	store.Close()
	m.want()

	m.add(plainUnit, dir)
	write(t, filepath.Join(dir, meshnode.StoreFile), "not a store")
	if err := takeDown(m.services, []string{"-data-dir", dir}, io.Discard); err == nil || !strings.Contains(err.Error(), "stopped systemd user unit "+plainUnit+", but cannot tell whether the node in "+dir+" runs") {
		t.Errorf("down of a node whose store can't be read: %v", err)
	}
	m.want()
}

// The unit of a node set up by a link to its directory is next to the link.
func TestStaleUnitNextToALink(t *testing.T) {
	dir, m := customNode(t)
	link := filepath.Join(t.TempDir(), "old config", "agentiscale")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(filepath.Dir(link), "systemd", "user", plainUnit)
	write(t, stale, systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: link}))
	m.add(plainUnit, dir)
	var out bytes.Buffer
	if err := RunDown([]string{"-data-dir", link}, &out); err != nil || !strings.Contains(out.String(), stale) || !exists(stale) {
		t.Errorf("down: %v, without naming %s\n%s", err, stale, &out)
	}
	m.want()
}

// Which node a unit runs is known only from a file that agentiscaled wrote
// and that systemd has as it is.
func TestUnitOfAnUnknownNode(t *testing.T) {
	dir, m := customNode(t)
	path := filepath.Join(m.dir, unitName(dir))
	written := systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: dir})
	for name, change := range map[string]func(){
		"by hand":                   func() { write(t, path, strings.Replace(written, " run ", " run -exit-on-halt ", 1)) },
		"unreadable":                func() { _ = os.Remove(path); _ = os.Mkdir(path, 0o755) },
		"another program":           func() { m.read[unitName(dir)] = []string{"/bin/sh", "run", "-data-dir", dir} },
		"a file of another program": func() { write(t, path, strings.Replace(written, "/old/agentiscaled", "/bin/sh", 1)) },
		"a drop-in":                 func() { m.read[unitName(dir)] = []string{"/bin/agentiscaled", "run", "-data-dir", dir + "-2"} },
		// systemctl shows this one as it shows the file's.
		"other words": func() {
			m.read[unitName(dir)] = append([]string{"/old/agentiscaled", "run", "-data-dir"}, strings.Fields(dir)...)
		},
		"other words, and no bus": func() {
			m.read[unitName(dir)] = append([]string{"/old/agentiscaled", "run", "-data-dir"}, strings.Fields(dir)...)
			m.noBus = true
		},
		"its file is gone while it runs": func() {
			_ = os.Remove(path)
			m.read[unitName(dir)] = []string{"/old/agentiscaled", "run", "-data-dir", dir}
		},
	} {
		_ = os.RemoveAll(path)
		clear(m.read)
		clear(m.readAt)
		m.noBus = false
		m.add(unitName(dir), dir)
		change()
		if name == "unreadable" {
			// systemd lists it, though a directory is no unit.
			m.read[unitName(dir)] = []string{"/old/agentiscaled", "run", "-data-dir", dir}
		}
		if _, err := machineServices.newService(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "cannot tell whether a background service runs the node") || !strings.Contains(err.Error(), unitName(dir)+": ") {
			t.Errorf("%s: %v, want a conflict that names the unit", name, err)
		}
		if !m.running[unitName(dir)] {
			t.Errorf("%s: the unit was stopped", name)
		}
	}
}

func TestStatusFindsTheService(t *testing.T) {
	dir, m := customNode(t)
	m.add(plainUnit, dir)
	status := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := RunStatus(context.Background(), []string{"-data-dir", dir}, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := status(); !strings.Contains(got, "systemd user unit "+plainUnit+", installed, active\n") {
		t.Errorf("status does not show the service:\n%s", got)
	}
	m.add("agentiscaled-0123abcd.service", dir)
	write(t, filepath.Join(m.dir, "agentiscaled-0123abcd.service"), handUnit)
	if got := status(); !strings.Contains(got, plainUnit+", installed, active\nNote: this may start the node too") || !strings.Contains(got, "agentiscaled-0123abcd.service: agentiscaled did not write the command") {
		t.Errorf("status does not warn of the other service:\n%s", got)
	}
	m.add(unitName(dir), dir)
	if got := status(); !strings.Contains(got, "Service:  more than one background service runs the node") || !strings.Contains(got, plainUnit+": runs this node") || !strings.Contains(got, unitName(dir)+": runs this node") {
		t.Errorf("status does not show both services:\n%s", got)
	}
}

func TestManagerUnitDir(t *testing.T) {
	home := t.TempDir()
	def := filepath.Join(home, ".config", "systemd", "user")
	// The manager's home is the account's, whatever HOME says here.
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	services := &serviceManager{booted: func() bool { return true }}
	bad := errors.New("exit status 1")
	for _, c := range []struct {
		name, paths, want string
		err               error
	}{
		{"custom", "/x/systemd/user.control /x/systemd/user /etc/systemd/user", "/x/systemd/user", nil},
		{"the user's own", u.HomeDir + "/.config/systemd/user.control " + u.HomeDir + "/.config/systemd/user", def, nil},
		{"no manager", "Failed to connect to bus", def, bad},
		{"another answer", "yes", def, bad},
		{"none", "", def, bad},
		{"an older systemd", "/run/user/1/systemd/transient /x/systemd/user", def, nil},
	} {
		services.command = func(context.Context, string, ...string) ([]byte, error) {
			if c.name == "no manager" {
				return []byte(c.paths + "\n"), c.err
			}
			return []byte(c.paths + "\n"), nil
		}
		if got, err := services.managerUnitDir(context.Background(), home); got != c.want || (err != nil) != (c.err != nil) {
			t.Errorf("%s: %s, %v, want %s", c.name, got, err, c.want)
		}
	}
}

// A LaunchAgent is found by the directory it runs a node from, however that
// was spelled, and not by its label.
func TestFindLaunchdService(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, `a & "b"`)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	jobs := map[string]string{} // what launchd has, by label
	silent := false
	services := &serviceManager{booted: func() bool { return true }, home: func() (string, error) { return home, nil }}
	services.command = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		_, label, isJob := strings.Cut(strings.TrimPrefix(args[1], "gui/"), "/")
		if args[0] == "bootout" {
			delete(jobs, label)
			return nil, nil
		}
		switch job, ok := jobs[label]; {
		case silent:
			return []byte("launchctl: timed out"), errors.New("signal: killed")
		case !isJob:
			out := "gui/501 = {\n\tservices = {\n"
			for label := range jobs {
				out += "\t\t     824      - \t" + label + "\n"
			}
			return []byte(out + "\t}\n\tdisabled services = {\n\t\t\"net.agentiscale.agentiscaled.76543210\" => disabled\n\t}\n}\n"), nil
		case ok:
			return []byte(job), nil
		}
		return []byte("Bad request.\nCould not find service \"" + label + "\" in domain for user gui: 501"), errors.New("exit status 113")
	}
	jobOf := func(path string, args ...string) string {
		return "gui/501/x = {\n\tactive count = 1\n\tpath = " + path + "\n\tstate = running\n\n\targuments = {\n\t\t" + strings.Join(args, "\n\t\t") + "\n\t}\n\n\tstdout path = /x\n}\n"
	}
	find := func() service {
		t.Helper()
		svc, err := services.findLaunchdService(context.Background(), dir, home)
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	agent := func(label, node string) *launchdService {
		s := &launchdService{manager: services, label: label, home: home, uid: os.Getuid()}
		write(t, s.plistPath(), launchdPlist(label, serviceSpec{exe: "/bin/agentiscaled", dataDir: node, path: "/bin"}))
		return s
	}
	// unclear checks that a conflict names the label, and what to do about it.
	unclear := func(what, label, do string) {
		t.Helper()
		_, err := services.findLaunchdService(context.Background(), dir, home)
		if conflict := (*conflictError)(nil); !errors.As(err, &conflict) || !strings.Contains(err.Error(), label+": ") || !strings.Contains(err.Error(), do) {
			t.Errorf("%s: %v, want a conflict that names %s", what, err, label)
		}
	}

	// The label it would be given is another node's.
	taken := agent(serviceLabel(dir), dir+"2")
	agent("net.agentiscale.agentiscaled.custom", dir)
	if got := find(); got.installed() || got.name() == taken.name() {
		t.Errorf("found %s, installed %v, for a node without a service", got.name(), got.installed())
	}
	silent = true
	if _, err := services.findLaunchdService(context.Background(), dir, home); err == nil {
		t.Error("a launchd that does not answer is taken to have no service")
	}
	silent = false
	// An agent that its owner wrote may be this node's.
	hand := agent("net.agentiscale.agentiscaled.89abcdef", dir)
	b, _ := os.ReadFile(hand.plistPath())
	write(t, hand.plistPath(), strings.Replace(string(b), "\t</array>", "\t\t<string>-debug</string>\n\t</array>", 1))
	unclear("written by hand", hand.label, "To look at it: plutil -p "+shellQuote(hand.plistPath()))
	handWith := func(args ...string) {
		words := ""
		for _, a := range args {
			words += "<string>" + html.EscapeString(a) + "</string>"
		}
		write(t, hand.plistPath(), "<plist><dict><key>ProgramArguments</key><array>"+words+"</array></dict></plist>")
	}
	handWith("/bin/agentiscaled", "-agent-description", "see -data-dir /srv/b")
	unclear("another directory in another argument", hand.label, "To look at it: plutil -p ")
	handWith("/bin/sh", "run", "-data-dir", dir)
	unclear("another program", hand.label, "To look at it: plutil -p ")
	handWith("/bin/agentiscaled", "run", "-exit-on-halt", "-data-dir", dir+"2")
	if got := find(); got.installed() {
		t.Errorf("%s, written by hand for another node, is taken for the node's", got.name())
	}
	if err := os.Remove(hand.plistPath()); err != nil {
		t.Fatal(err)
	}

	linked := agent("net.agentiscale.agentiscaled.0123abcd", link)
	found := func(what string) {
		t.Helper()
		if got := find(); !got.installed() || got.name() != linked.name() {
			t.Errorf("%s: found %s, installed %v, want %s", what, got.name(), got.installed(), linked.name())
		}
	}
	found("not loaded")
	jobs[linked.label] = jobOf(linked.plistPath(), "/bin/agentiscaled", "run", "-data-dir", link)
	found("loaded")
	remove, look := "To remove it: launchctl bootout "+linked.target()+" && rm ", "To look at it: launchctl print "+linked.target()
	second := agent("net.agentiscale.agentiscaled.00000000", dir)
	unclear("one of two", linked.label, remove)
	unclear("the other of two", second.label, "To remove it: rm ")
	if err := os.Remove(second.plistPath()); err != nil {
		t.Fatal(err)
	}
	jobs[linked.label] = jobOf(linked.plistPath(), "/bin/agentiscaled", "run", "-data-dir", dir+"2")
	unclear("loaded with another command", linked.label, look)
	jobs[linked.label] = jobOf(linked.plistPath(), "/bin/sh", "run", "-data-dir", link)
	unclear("loaded with another program", linked.label, look)
	jobs[linked.label] = strings.Replace(jobOf(linked.plistPath(), "/bin/agentiscaled", "run", "-data-dir", link), "\targuments", "\tprogram = /bin/sh\n\targuments", 1)
	unclear("loaded with another program than its words say", linked.label, look)
	jobs[linked.label] = strings.ReplaceAll(jobOf(linked.plistPath(), "x"), "arguments", "words")
	unclear("loaded with a command that is not told", linked.label, look)
	jobs[linked.label] = jobOf(linked.plistPath(), "/bin/agentiscaled", "run", "-data-dir", dir+"2")
	// launchd has the label from another file, which says whose it is.
	elsewhere := filepath.Join(home, "elsewhere.plist")
	write(t, elsewhere, launchdPlist(linked.label, serviceSpec{exe: "/bin/agentiscaled", dataDir: dir + "2"}))
	jobs[linked.label] = jobOf(elsewhere, "/bin/agentiscaled", "run", "-data-dir", dir+"2")
	unclear("its file read at the next login alone", linked.label, "To look at it: plutil -p "+shellQuote(linked.plistPath()))
	if err := os.Remove(linked.plistPath()); err != nil {
		t.Fatal(err)
	}
	if got := find(); got.installed() || got.name() == linked.name() {
		t.Errorf("another node's %s is taken for the node's", got.name())
	}
	// The job outlives its file. Its command does not say who wrote it, but can
	// say that it runs another node.
	jobs[linked.label] = jobOf(linked.plistPath(), "/bin/agentiscaled", "run")
	unclear("loaded without its file", linked.label, look)
	jobs[linked.label] = jobOf(linked.plistPath(), "/bin/agentiscaled", "run", "-data-dir", dir+"2")
	if got := find(); got.installed() || got.name() == linked.name() {
		t.Errorf("another node's job without a file, %s, is taken for the node's", got.name())
	}
	jobs[linked.label] = jobOf(linked.plistPath(), "/bin/agentiscaled", "run", "-data-dir", dir)
	unclear("loaded without its file, for this directory", linked.label, look)
	if err := takeDown(services, []string{"-data-dir", dir}, io.Discard); goruntime.GOOS == "darwin" && err == nil || len(jobs) != 1 {
		t.Errorf("down unloaded a job without its file: %v", err)
	}
}

// The service with the launchd of a real Mac. It adds an agent to the
// session of whoever runs the test, so only CI does.
func TestRealLaunchd(t *testing.T) {
	if goruntime.GOOS != "darwin" || os.Getenv("CI") != "true" {
		t.Skip("launchd, in CI")
	}
	useServices(t, realServices)
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, `a "b" & c`)
	exe := filepath.Join(home, "agentiscaled")
	write(t, filepath.Join(dir, "x"), "")
	write(t, exe, "#!/bin/sh\nexec sleep 600\n")
	if err := os.Chmod(exe, 0o755); err != nil {
		t.Fatal(err)
	}
	spec := serviceSpec{exe: exe, dataDir: dir, path: "/usr/bin:/bin"}
	job := &launchdService{manager: machineServices, label: serviceLabel(dir), home: home, uid: os.Getuid()}
	defer func() { _ = job.remove() }()
	want := func(what string, installed bool) service {
		t.Helper()
		svc := findNodeService(t, dir)
		if svc.installed() != installed || svc.name() != job.name() {
			t.Fatalf("%s: %s, installed %v; want %s, %v", what, svc.name(), svc.installed(), job.name(), installed)
		}
		return svc
	}

	svc := want("at first", false)
	for range 2 { // up, and up again
		if err := svc.start(spec); err != nil {
			t.Fatal(err)
		}
		svc = want("started", true)
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			desc, running, err := svc.state(context.Background())
			if running {
				break
			}
			if time.Now().After(deadline) {
				out, _ := exec.Command("launchctl", "print", job.target()).CombinedOutput()
				t.Fatalf("not running: %s, %v\n%s", desc, err, out)
			}
		}
		got, err := job.job(context.Background())
		if err != nil || realAbs(got.file) != realAbs(job.plistPath()) || !slices.Equal(got.args, []string{exe, "run", "-data-dir", dir}) {
			t.Fatalf("launchd's job: %+v, %v", got, err)
		}
	}
	// Its file is removed while it runs.
	b, err := os.ReadFile(job.plistPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(job.plistPath()); err != nil {
		t.Fatal(err)
	}
	var conflict *conflictError
	if _, err := machineServices.newService(context.Background(), dir); !errors.As(err, &conflict) || !strings.Contains(err.Error(), "launchctl print "+job.target()) {
		t.Fatalf("without its file: %v, want a conflict that names it", err)
	}
	if err := job.remove(); err != nil {
		t.Fatal(err)
	}
	want("removed without its file", false)
	write(t, job.plistPath(), string(b))
	if err := want("with a file and no job", true).remove(); err != nil {
		t.Fatal(err)
	}
	want("removed", false)
}

func TestUnitNode(t *testing.T) {
	for _, dir := range []string{"/srv/node", `/srv/a "b" \ 100% $HOME/node`} {
		if got := unitNode(systemdUnit(serviceSpec{exe: `/opt/a "b"/agentiscaled`, dataDir: dir, path: "/bin"})); got != dir {
			t.Errorf("unitNode = %q, want %q", got, dir)
		}
	}
	if got := unitNode("[Service]\nExecStart=/usr/bin/other -data-dir /srv/node\n"); got != "" {
		t.Errorf("another program's unit is taken for the node in %q", got)
	}
}
