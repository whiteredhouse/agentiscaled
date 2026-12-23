package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// userManager models the user's systemd: it knows the units in dir alone,
// as systemd does with the XDG_CONFIG_HOME it was started with, and answers
// for the start of a unit's process, not for what becomes of it.
type userManager struct {
	dir              string
	running, enabled map[string]bool
	onStop, onStart  func()
	failStop         bool
	failRestart      bool
	// crashes are units whose process ends right after its start.
	crashes func(unit string) bool
}

func (m *userManager) install(t *testing.T) {
	t.Helper()
	old, oldTrial := commandRunner, serviceTrial
	serviceTrial.steady, serviceTrial.limit, serviceTrial.poll = 20*time.Millisecond, 200*time.Millisecond, time.Millisecond
	t.Cleanup(func() { commandRunner, serviceTrial = old, oldTrial })
	commandRunner = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "systemctl" {
			return []byte("yes\n"), nil
		}
		args = args[1:] // --user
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
			if m.failStop {
				return nil, errors.New("test stop failed")
			}
			if m.running[unit] && m.onStop != nil {
				m.onStop()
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
			if m.failRestart && unit != "agentiscaled.service" {
				return nil, errors.New("test restart failed")
			}
			if m.crashes == nil || !m.crashes(unit) {
				m.running[unit] = true
			}
			if m.onStart != nil {
				m.onStart()
			}
		default:
			t.Errorf("unexpected systemctl %q", args)
		}
		return nil, nil
	}
}

// add installs a unit for the node in dataDir, as an older version did, and
// starts it.
func (m *userManager) add(t *testing.T, unit, dataDir string) {
	t.Helper()
	write(t, filepath.Join(m.dir, unit), systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: dataDir}))
	m.running[unit], m.enabled[unit] = true, true
}

// want checks which units there are, all of them enabled and running.
func (m *userManager) want(t *testing.T, want ...string) {
	t.Helper()
	slices.Sort(want)
	for what, got := range map[string][]string{
		"installed": units(t, m.dir),
		"enabled":   slices.Sorted(maps.Keys(m.enabled)),
		"running":   slices.Sorted(maps.Keys(m.running)),
	} {
		if !slices.Equal(got, want) {
			t.Errorf("units %s: %q, want %q", what, got, want)
		}
	}
}

func newUserManager(t *testing.T, dir string) *userManager {
	t.Helper()
	m := &userManager{dir: dir, running: map[string]bool{}, enabled: map[string]bool{}}
	m.install(t)
	return m
}

// nodeWithOlderUnit is a node whose running service an older version
// installed as unit: for the default node of a shell with a custom
// XDG_CONFIG_HOME, which the user's service manager has too.
func nodeWithOlderUnit(t *testing.T) (dir string, m *userManager, unit string) {
	t.Helper()
	if goruntime.GOOS != "linux" {
		t.Skip("systemd user units")
	}
	withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	xdg := filepath.Join(t.TempDir(), "custom config")
	dir = filepath.Join(xdg, "agentiscale")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: "saved-network", MeshURL: mesh.srv.URL, Path: "/old/path"})
	unit = "agentiscaled.service"
	m = newUserManager(t, filepath.Join(xdg, "systemd", "user"))
	m.add(t, unit, dir)
	return dir, m, unit
}

func units(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// up stops the service an older version named otherwise before it opens the
// node's store, and leaves one service, where the manager finds it.
func TestUpReplacesAnOlderService(t *testing.T) {
	dir, m, old := nodeWithOlderUnit(t)
	store, err := meshnode.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m.onStop = func() { m.onStop = nil; store.Close() }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.onStart = cancel // no node runs here to wait for
	var out bytes.Buffer
	err = RunUp(ctx, []string{"-y", "-clients", "none", "-data-dir", dir}, &out)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("up: %v\n%s", err, &out)
	}
	if unitName(dir) == old {
		t.Fatalf("the service is still to be named %s", old)
	}
	m.want(t, unitName(dir))
}

// An older service goes only once the one in its place works. Until then a
// failure leaves the node as it was: the older service alone, running, with
// the settings it had.
func TestOlderServiceStaysUntilReplaced(t *testing.T) {
	for name, fail := range map[string]func(m *userManager, old string){
		"restart fails after enable": func(m *userManager, old string) { m.failRestart = true },
		"node exits once started": func(m *userManager, old string) {
			m.crashes = func(unit string) bool { return unit != old }
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, m, old := nodeWithOlderUnit(t)
			fail(m, old)
			var out bytes.Buffer
			err := RunUp(context.Background(), []string{"-y", "-clients", "none", "-log-level", "debug", "-data-dir", dir}, &out)
			if err == nil || !strings.Contains(err.Error(), "The settings are as they were") {
				t.Fatalf("up = %v, want the failure taken back\n%s", err, &out)
			}
			m.want(t, old)
			if s, err := loadSettings(dir); err != nil || s.LogLevel != "info" {
				t.Errorf("settings %+v, %v; want them as they were", s, err)
			}
			// What failed can be tried again.
			m.failRestart, m.crashes = false, nil
			if err := newService(dir).start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir}); err != nil {
				t.Fatal(err)
			}
			m.want(t, unitName(dir))
		})
	}
}

// An up that was killed before it removed the older service leaves both, and
// the next one finishes.
func TestUpFinishesAReplacement(t *testing.T) {
	dir, m, _ := nodeWithOlderUnit(t)
	m.add(t, unitName(dir), dir)
	if err := newService(dir).start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir}); err != nil {
		t.Fatal(err)
	}
	m.want(t, unitName(dir))
}

// A node without a network answers on no socket: that its process keeps
// running is enough, and one that answers need not wait for that.
func TestServiceTrial(t *testing.T) {
	dir, _, _ := nodeWithOlderUnit(t)
	s := newService(dir).(*replacingService)
	s.service = s.older[0] // it runs
	begin := time.Now()
	if err := s.works(); err != nil || time.Since(begin) < serviceTrial.steady {
		t.Errorf("a silent node: %v after %s, want a steady run of %s", err, time.Since(begin), serviceTrial.steady)
	}
	serviceTrial.steady, serviceTrial.limit = time.Hour, 5*time.Second
	short := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(short, nodeclient.MeshSocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s.dataDir = short
	if err := s.works(); err != nil {
		t.Errorf("a node that answers: %v", err)
	}
}

// A unit file the manager does not read may have the name of another
// node's service, which is not to be stopped for it.
func TestStaleUnitWithAnotherNodesName(t *testing.T) {
	for name, run := range map[string]func(dir string) error{
		"up": func(dir string) error {
			return newService(dir).start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir})
		},
		"down": func(dir string) error { return RunDown([]string{"-data-dir", dir}, io.Discard) },
		"stop": func(dir string) error { return newService(dir).stop() },
	} {
		t.Run(name, func(t *testing.T) {
			dir, old, unit := nodeWithOlderUnit(t)
			stale := filepath.Join(old.dir, unit)
			link := filepath.Join(old.dir, "default.target.wants", unit)
			if err := os.Mkdir(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(stale, link); err != nil {
				t.Fatal(err)
			}
			// The manager runs without the XDG_CONFIG_HOME of that shell, and
			// has the home's default node under the name.
			m := newUserManager(t, filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user"))
			m.add(t, unit, nodestate.HomeConfigDir())
			m.onStop = func() { t.Error("another node's service was stopped") }
			if err := run(dir); err != nil {
				t.Fatal(err)
			}
			want := []string{unit}
			if name == "up" {
				want = append(want, unitName(dir))
			}
			m.want(t, want...)
			if _, err := os.Lstat(link); name != "stop" && (exists(stale) || err == nil) {
				t.Error("the file nothing reads is still there")
			}
		})
	}
}

// The name of a node's service may be taken by another node's, which an
// older version gave it.
func TestServiceNameOfAnotherNode(t *testing.T) {
	custom, m, taken := nodeWithOlderUnit(t)
	m.onStop = func() { t.Error("the other node's service was stopped") }
	def := nodestate.HomeConfigDir()
	if unitName(def) != taken {
		t.Fatalf("the default node's service is to be %s, not %s", unitName(def), taken)
	}
	if svc := newService(def); svc.installed() {
		t.Errorf("%s is taken for the default node's", svc.name())
	}
	if err := RunDown([]string{"-data-dir", def}, io.Discard); err != nil {
		t.Fatal(err)
	}
	m.want(t, taken)
	spec := serviceSpec{exe: "/new/agentiscaled", dataDir: def}
	if err := newService(def).start(spec); err != nil {
		t.Fatal(err)
	}
	own := unitOf(hashSuffix(realAbs(def)))
	m.want(t, taken, own)
	if b, _ := os.ReadFile(filepath.Join(m.dir, taken)); unitNode(string(b)) != custom {
		t.Errorf("the other node's unit was overwritten:\n%s", b)
	}
	if svc := newService(def); !svc.installed() || !strings.HasSuffix(svc.name(), own) {
		t.Errorf("the default node's service is not found again: %s", svc.name())
	}
	// Once the other node's service has its own name, the plain one is the
	// default node's.
	m.onStop = nil
	if err := newService(custom).start(serviceSpec{exe: "/new/agentiscaled", dataDir: custom}); err != nil {
		t.Fatal(err)
	}
	if err := newService(def).start(spec); err != nil {
		t.Fatal(err)
	}
	m.want(t, unitName(custom), taken)
}

// Where only the directory changed, the file left in the other one goes,
// and its name is the service's own.
func TestStaleUnitWithTheServicesName(t *testing.T) {
	dir, old, _ := nodeWithOlderUnit(t)
	unit := unitName(dir)
	old.add(t, unit, dir)
	m := newUserManager(t, filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user"))
	if svc := newService(dir); svc.installed() {
		t.Errorf("%s is taken for installed where the manager does not know it", svc.name())
	}
	if err := newService(dir).start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir}); err != nil {
		t.Fatal(err)
	}
	m.want(t, unit)
	if left := units(t, old.dir); len(left) != 0 {
		t.Errorf("left in %s: %q", old.dir, left)
	}
}

// A manager that does not answer may still run the older service, so no
// command says that it stopped it.
func TestOlderServiceOfASilentManager(t *testing.T) {
	dir, m, old := nodeWithOlderUnit(t)
	commandRunner = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Failed to connect to bus"), errors.New("exit status 1")
	}
	if err := RunDown([]string{"-data-dir", dir}, io.Discard); err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Errorf("down = %v, want the manager's failure", err)
	}
	if !exists(filepath.Join(m.dir, old)) {
		t.Error("the unit file is gone")
	}
}

// up changes nothing when it can't stop the older service.
func TestUpKeepsAnOlderServiceItCantStop(t *testing.T) {
	dir, m, old := nodeWithOlderUnit(t)
	m.failStop = true
	err := RunUp(context.Background(), []string{"-y", "-clients", "none", "-log-level", "debug", "-data-dir", dir}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "test stop failed") {
		t.Fatalf("up = %v, want the failed stop", err)
	}
	m.want(t, old)
	if s, err := loadSettings(dir); err != nil || s.LogLevel != "info" {
		t.Errorf("settings changed: %+v, %v", s, err)
	}
}

func TestCommandsFindAnOlderService(t *testing.T) {
	for name, run := range map[string]func(dir string, out io.Writer) error{
		"down": func(dir string, out io.Writer) error { return RunDown([]string{"-data-dir", dir}, out) },
		"reset": func(dir string, out io.Writer) error {
			return RunReset(context.Background(), []string{"-data-dir", dir}, out)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, m, old := nodeWithOlderUnit(t)
			// The node of another directory has its own.
			other := "agentiscaled-0123abcd.service"
			m.add(t, other, dir+"-2")

			var out bytes.Buffer
			if err := RunStatus(context.Background(), []string{"-data-dir", dir}, &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "systemd user unit "+old+", installed, active (installed by an older version") {
				t.Errorf("status does not show the older service:\n%s", &out)
			}
			out.Reset()
			if err := run(dir, &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "systemd user unit "+old) {
				t.Errorf("does not name the service it stopped:\n%s", &out)
			}
			m.want(t, other)
		})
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
		if got := managerUnitDir(home); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// Before links were resolved, a LaunchAgent was named after the directory as
// it was spelled.
func TestOlderLaunchdServices(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, `a & "b"`)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	s := &launchdService{label: serviceLabel(dir), home: home}
	agents := filepath.Dir(s.plistPath())
	older := "net.agentiscale.agentiscaled.0123abcd"
	for label, node := range map[string]string{
		s.label:                                 dir,
		older:                                   link,
		"net.agentiscale.agentiscaled.4567abcd": dir + "2",
		"net.agentiscale.agentiscaled.custom":   dir,
	} {
		write(t, filepath.Join(agents, label+".plist"), launchdPlist(label, serviceSpec{exe: "/bin/agentiscaled", dataDir: node, path: "/bin"}))
	}
	got := findLaunchdService(dir, home).(*replacingService)
	if got.service.name() != s.name() || len(got.older) != 1 || got.older[0].name() != "launchd agent "+older {
		t.Errorf("found %s and older %v, want %s and %s", got.service.name(), got.older, s.name(), older)
	}
	// Another node's agent under this one's name is not this node's.
	write(t, s.plistPath(), launchdPlist(s.label, serviceSpec{exe: "/bin/agentiscaled", dataDir: dir + "2"}))
	got = findLaunchdService(dir, home).(*replacingService)
	if got.service.name() == s.name() || got.service.installed() {
		t.Errorf("another node's %s is taken for this one's", s.name())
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
