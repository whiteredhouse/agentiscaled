package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// userManager models the user's systemd: it knows the units in dir alone,
// as systemd does with the XDG_CONFIG_HOME it was started with.
type userManager struct {
	t                *testing.T
	dir              string
	running, enabled map[string]bool
	onStart          func()
	// calls counts the calls of systemctl. The one of number fail fails: with
	// late, once it has done its work.
	calls, fail int
	late        bool
}

func newUserManager(t *testing.T, dir string) *userManager {
	t.Helper()
	m := &userManager{t: t, dir: dir, running: map[string]bool{}, enabled: map[string]bool{}}
	old := commandRunner
	t.Cleanup(func() { commandRunner = old })
	commandRunner = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "systemctl" {
			return []byte("yes\n"), nil
		}
		m.calls++
		if m.calls != m.fail {
			return m.systemctl(args[1:])
		}
		if m.late {
			_, _ = m.systemctl(args[1:])
		}
		return []byte("Failed to connect to bus"), errors.New("exit status 1")
	}
	return m
}

func (m *userManager) systemctl(args []string) ([]byte, error) {
	unit := args[len(args)-1]
	path := filepath.Join(m.dir, unit)
	known := exists(path)
	switch args[0] {
	case "show":
		switch {
		case args[1] == "--property=UnitPath":
			return []byte(m.dir + ".control " + m.dir + " /etc/systemd/user\n"), nil
		case known:
			return []byte(path + "\n"), nil
		}
		return []byte("\n"), nil
	case "daemon-reload":
	case "is-active":
		if m.running[unit] {
			return []byte("active\n"), nil
		}
		return []byte("inactive\n"), errors.New("exit status 3")
	case "stop", "disable":
		if !known {
			return []byte("Unit " + unit + " not loaded."), errors.New("exit status 5")
		}
		delete(m.running, unit)
		if args[0] == "disable" {
			delete(m.enabled, unit)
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
		if m.onStart != nil {
			m.onStart()
		}
	default:
		m.t.Errorf("unexpected systemctl %q", args)
	}
	return nil, nil
}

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

// customNode is a node in the default directory of a shell with an
// XDG_CONFIG_HOME of its own, which the user's service manager has too.
func customNode(t *testing.T) (dir string, m *userManager) {
	t.Helper()
	if goruntime.GOOS != "linux" {
		t.Skip("systemd user units")
	}
	withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	xdg := filepath.Join(t.TempDir(), "custom config")
	dir = filepath.Join(xdg, "agentiscale")
	seedSettledNode(t, dir)
	return dir, newUserManager(t, filepath.Join(xdg, "systemd", "user"))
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

// Whatever is installed for a node, and whichever call of systemctl fails:
// a command never touches another node's service, never runs two for one
// node, leaves a node that ran running unless it was to stop it, and says
// that it did what it did. Without a failure, and again after one, it
// leaves one service, or none.
func TestServiceCommandsInEveryState(t *testing.T) {
	const otherUnit, linkUnit = "agentiscaled-0123abcd.service", "agentiscaled-4567abcd.service"
	type state struct {
		units   []string // installed for the node
		running string
		stale   bool // a file nothing reads, by the plain name
		plain   bool // the plain name is another node's
	}
	var states []state
	own := "OWN"
	for _, units := range [][]string{nil, {own}, {plainUnit}, {linkUnit}, {own, plainUnit}, {linkUnit, own}, {linkUnit, own, plainUnit}} {
		for _, running := range append([]string{""}, units...) {
			for _, stale := range []bool{false, true} {
				for _, plain := range []bool{false, true} {
					if !plain || !slices.Contains(units, plainUnit) {
						states = append(states, state{units, running, stale, plain})
					}
				}
			}
		}
	}

	dir, m := customNode(t)
	own = unitName(dir)
	staleFile := filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user", plainUnit)
	def := nodestate.HomeConfigDir()
	saved, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	named := func(unit string) string { return strings.Replace(unit, "OWN", own, 1) }
	set := func(s state) {
		if err := os.RemoveAll(m.dir); err != nil {
			t.Fatal(err)
		}
		m.running, m.enabled = map[string]bool{}, map[string]bool{}
		m.add(otherUnit, dir+"-2")
		if s.plain {
			m.add(plainUnit, def)
		}
		for _, u := range s.units {
			m.add(named(u), dir)
			if u != s.running {
				delete(m.running, named(u))
			}
		}
		_ = os.Remove(staleFile)
		if s.stale {
			write(t, staleFile, systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: dir}))
		}
		writeSettings(t, dir, saved)
	}
	ofNode := func(units []string) (own []string) {
		for _, u := range units {
			if m.nodeOf(u) == realAbs(dir) {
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
		err := RunUp(ctx, []string{"-y", "-clients", "none", "-log-level", "debug", "-data-dir", dir}, io.Discard)
		m.onStart = nil
		if started && errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	down := func() error { return RunDown([]string{"-data-dir", dir}, io.Discard) }
	commands := []struct {
		name string
		run  func() error
		left int // services of the node after it
	}{{"up", up, 1}, {"down", down, 0}, {"remove", func() error { return newService(dir).remove() }, 0}}

	for _, s := range states {
		for _, c := range commands {
			for n := 1; ; n++ {
				// No failure first, then each call before and after its work.
				fail, late := n/2, n%2 == 1 && n > 1
				set(s)
				m.calls, m.fail, m.late = 0, fail, late
				err := c.run()
				done := m.calls < fail // it has no such call
				m.fail = 0
				at := fmt.Sprintf("%s in %+v, call %d failing (late %v): %v", c.name, s, fail, late, err)
				bad := func(format string, args ...any) { t.Errorf("%s: %s", at, fmt.Sprintf(format, args...)) }

				others := []string{otherUnit}
				if s.plain {
					others = append(others, plainUnit)
				}
				for _, u := range others {
					if !m.running[u] || !m.enabled[u] || m.nodeOf(u) == "" || m.nodeOf(u) == realAbs(dir) {
						bad("%s, another node's, was changed", u)
					}
				}
				now, lerr := loadSettings(dir)
				if lerr != nil {
					t.Fatal(lerr)
				}
				switch runs := running(); {
				case err == nil && len(runs) != c.left:
					bad("running %q after it succeeded", runs)
				case err == nil && c.left == 0 && len(ofNode(units(t, m.dir))) > 0:
					bad("%q still installed after it succeeded", ofNode(units(t, m.dir)))
				case err == nil && c.name == "up" && now.LogLevel != "debug":
					bad("the settings are not changed")
				case err != nil && c.name == "up" && s.running != "" && (len(runs) != 1 || now.LogLevel != "info"):
					bad("running %q with log level %s; the node ran before, with info", runs, now.LogLevel)
				case err != nil && fail == 0:
					bad("it failed")
				}
				// Once nothing fails, it is as it should be: at once, or when
				// the command is given again.
				if err != nil || fail > 0 {
					if err := c.run(); err != nil {
						bad("again: %v", err)
					}
				}
				if got := ofNode(units(t, m.dir)); len(got) != c.left || !slices.Equal(got, running()) || c.left == 1 && !m.enabled[got[0]] {
					bad("in the end installed %q, running %q, enabled %v", got, running(), m.enabled)
				}
				if exists(staleFile) {
					bad("the file nothing reads is left")
				}
				if t.Failed() {
					return
				}
				if done {
					break
				}
			}
		}
	}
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
	run := commandRunner
	commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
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

// Another node may have the name that a node's service would be given.
func TestServiceNameOfAnotherNode(t *testing.T) {
	custom, m := customNode(t)
	m.add(plainUnit, custom)
	def := nodestate.HomeConfigDir()
	if unitName(def) != plainUnit {
		t.Fatalf("the default node's service is to be %s, not %s", unitName(def), plainUnit)
	}
	if svc := newService(def); svc.installed() {
		t.Errorf("%s is taken for the default node's", svc.name())
	}
	var out bytes.Buffer
	if err := RunDown([]string{"-data-dir", def}, &out); err != nil || !strings.Contains(out.String(), "has no background service installed") {
		t.Errorf("down of a node without a service: %v\n%s", err, &out)
	}
	m.want(plainUnit)
	if err := newService(def).start(serviceSpec{exe: "/new/agentiscaled", dataDir: def}); err != nil {
		t.Fatal(err)
	}
	own := unitOf(hashSuffix(realAbs(def)))
	m.want(plainUnit, own)
	if m.nodeOf(plainUnit) != realAbs(custom) || m.nodeOf(own) != realAbs(def) {
		t.Errorf("%s runs %s, and %s runs %s", plainUnit, m.nodeOf(plainUnit), own, m.nodeOf(own))
	}
	if svc := newService(def); !svc.installed() || !strings.HasSuffix(svc.name(), own) {
		t.Errorf("the default node's service is not found again: %s", svc.name())
	}
}

// A unit file the manager does not read may have the name of another
// node's service.
func TestStaleUnitWithAnotherNodesName(t *testing.T) {
	for name, run := range map[string]func(dir string) error{
		"up": func(dir string) error {
			return newService(dir).start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir})
		},
		"down":  func(dir string) error { return RunDown([]string{"-data-dir", dir}, io.Discard) },
		"reset": func(dir string) error { return RunReset(context.Background(), []string{"-data-dir", dir}, io.Discard) },
	} {
		t.Run(name, func(t *testing.T) {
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
			m.add(plainUnit, nodestate.HomeConfigDir())
			if err := run(dir); err != nil {
				t.Fatal(err)
			}
			want := []string{plainUnit}
			if name == "up" {
				want = append(want, unitName(dir))
			}
			m.want(want...)
			if _, err := os.Lstat(link); exists(stale) || err == nil {
				t.Error("the file nothing reads is still there")
			}
		})
	}
}

// While the manager does not say which file it has for a unit, no command
// acts on the unit, also when the manager answers again.
func TestServiceOfASilentManager(t *testing.T) {
	dir, m := customNode(t)
	m.add(plainUnit, dir)
	for _, silent := range []string{"--property=UnitPath", "--property=FragmentPath"} {
		run := commandRunner
		commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if slices.Contains(args, silent) {
				return []byte("Failed to connect to bus"), errors.New("exit status 1")
			}
			return run(ctx, name, args...)
		}
		svc := newService(dir)
		commandRunner = run
		for what, err := range map[string]error{
			"stop": svc.stop(), "remove": svc.remove(), "start": svc.start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir}),
		} {
			if err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
				t.Errorf("%s without %s = %v, want the manager's failure", what, silent, err)
			}
		}
		if desc, running := svc.state(context.Background()); running || !strings.Contains(desc, "state unknown") {
			t.Errorf("state without %s = %q, %v", silent, desc, running)
		}
		m.want(plainUnit)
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
	m.add(unitName(dir), dir)
	delete(m.running, unitName(dir))
	if got := status(); !strings.Contains(got, plainUnit+", installed, active; installed for this node too") || !strings.Contains(got, unitName(dir)) {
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
	old := commandRunner
	defer func() { commandRunner = old }()
	for _, c := range []struct {
		name, paths, want string
		err               error
	}{
		{"custom", "/x/systemd/user.control /x/systemd/user /etc/systemd/user", "/x/systemd/user", nil},
		{"the user's own", u.HomeDir + "/.config/systemd/user.control " + u.HomeDir + "/.config/systemd/user", def, nil},
		{"no manager", "Failed to connect to bus", def, errors.New("exit status 1")},
		{"another answer", "yes", def, nil},
		{"none", "", def, nil},
	} {
		commandRunner = func(context.Context, string, ...string) ([]byte, error) { return []byte(c.paths + "\n"), c.err }
		if got, err := managerUnitDir(home); got != c.want || (err != nil) != (c.err != nil) {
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
	loaded := ""
	old := commandRunner
	defer func() { commandRunner = old }()
	commandRunner = func(context.Context, string, ...string) ([]byte, error) { return []byte(loaded), nil }

	agent := func(label, node string) *launchdService {
		s := &launchdService{label: label, home: home, uid: os.Getuid()}
		write(t, s.plistPath(), launchdPlist(label, serviceSpec{exe: "/bin/agentiscaled", dataDir: node, path: "/bin"}))
		return s
	}
	// The label it would be given is another node's.
	taken := agent(serviceLabel(dir), dir+"2")
	agent("net.agentiscale.agentiscaled.custom", dir)
	if got := findLaunchdService(dir, home); got.installed() || got.name() == taken.name() {
		t.Errorf("found %s, installed %v, for a node without a service", got.name(), got.installed())
	}
	linked := agent("net.agentiscale.agentiscaled.0123abcd", link)
	got := findLaunchdService(dir, home)
	if !got.installed() || got.name() != linked.name() {
		t.Errorf("found %s, installed %v, want %s", got.name(), got.installed(), linked.name())
	}
	// launchd has the label from another file: that job is not this node's.
	loaded = "\tpath = " + filepath.Join(home, "elsewhere.plist") + "\n\tstate = running\n"
	if got := findLaunchdService(dir, home); got.installed() {
		t.Errorf("%s, which launchd has from another file, is taken for the node's", got.name())
	}
	loaded = "\tpath = " + linked.plistPath() + "\n\tstate = running\n"
	if got := findLaunchdService(dir, home); !got.installed() {
		t.Error("the loaded service is not found")
	}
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

// Commands that change the current node's agents say which node that is when
// nothing named it, also when they then fail.
func TestAgentCommandsNameTheCurrentNode(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	dir := filepath.Join(filepath.Dir(def), "agentiscale-second")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, dir, settings{})
	if _, _, err := nodestate.UseNode(dir); err != nil {
		t.Fatal(err)
	}
	note := "Node: " + dir + ` (the current node, context "second").`
	for _, args := range [][]string{
		{"add", "codex", "-y"}, {"set", "a", "-model", "m"}, {"rename", "a", "b"},
		{"remove", "a"}, {"drain"}, {"undrain"},
	} {
		var out bytes.Buffer
		_ = RunAgent(context.Background(), args, &out)
		if strings.Count(out.String(), note) != 1 {
			t.Errorf("agent %s does not say once which node it changes:\n%s", args[0], &out)
		}
		out.Reset()
		_ = RunAgent(context.Background(), append(args, "-data-dir", dir), &out)
		if strings.Contains(out.String(), "Node: ") {
			t.Errorf("agent %s -data-dir says the node it was given:\n%s", args[0], &out)
		}
	}
}
