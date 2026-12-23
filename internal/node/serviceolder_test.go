package node

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	dir      string
	running  map[string]bool
	onStop   func()
	onStart  func()
	failStop bool
}

func (m *userManager) install(t *testing.T) {
	t.Helper()
	old := commandRunner
	t.Cleanup(func() { commandRunner = old })
	commandRunner = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "systemctl" {
			return []byte("yes\n"), nil
		}
		args = args[1:] // --user
		unit := args[len(args)-1]
		_, err := os.Stat(filepath.Join(m.dir, unit))
		known := err == nil
		switch args[0] {
		case "show":
			return []byte(m.dir + ".control " + m.dir + " /etc/systemd/user\n"), nil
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
		case "enable", "restart":
			if !known {
				return []byte("Unit file " + unit + " does not exist."), errors.New("exit status 1")
			}
			if args[0] == "restart" {
				m.running[unit] = true
				if m.onStart != nil {
					m.onStart()
				}
			}
		default:
			t.Errorf("unexpected systemctl %q", args)
		}
		return nil, nil
	}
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
	m = &userManager{dir: filepath.Join(xdg, "systemd", "user"), running: map[string]bool{unit: true}}
	write(t, filepath.Join(m.dir, unit), systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: dir}))
	m.install(t)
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
	unit := unitName(dir)
	if got := units(t, m.dir); unit == old || !slices.Equal(got, []string{unit}) {
		t.Errorf("units %q, want only %s", got, unit)
	}
	if len(m.running) != 1 || !m.running[unit] {
		t.Errorf("running %v, want only %s", m.running, unit)
	}
}

// An older service goes only once the one in its place runs.
func TestOlderServiceStaysUntilReplaced(t *testing.T) {
	dir, m, old := nodeWithOlderUnit(t)
	run := commandRunner
	commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if slices.Contains(args, "restart") {
			return nil, errors.New("test start failed")
		}
		return run(ctx, name, args...)
	}
	svc := newService(dir)
	if err := svc.start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir}); err == nil {
		t.Fatal("the start did not fail")
	}
	if !slices.Contains(units(t, m.dir), old) || m.running[old] {
		t.Errorf("units %q, running %v; want the older one stopped and installed", units(t, m.dir), m.running)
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
	if got := units(t, m.dir); !slices.Equal(got, []string{old}) || !m.running[old] {
		t.Errorf("units %q, running %v; want the older one as it was", got, m.running)
	}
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
			write(t, filepath.Join(m.dir, other), systemdUnit(serviceSpec{exe: "/old/agentiscaled", dataDir: dir + "-2"}))
			m.running[other] = true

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
			if got := units(t, m.dir); !slices.Equal(got, []string{other}) || m.running[old] || !m.running[other] {
				t.Errorf("units %q, running %v; want only the other node's", got, m.running)
			}
		})
	}
}

// A unit left where the manager does not look runs nothing: only its file
// goes.
func TestOlderUnitTheManagerDoesNotKnow(t *testing.T) {
	dir, m, old := nodeWithOlderUnit(t)
	left := filepath.Join(filepath.Dir(dir), "systemd", "user", old)
	m.dir = filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user")
	m.running = map[string]bool{}
	svc := newService(dir)
	if err := svc.start(serviceSpec{exe: "/new/agentiscaled", dataDir: dir}); err != nil {
		t.Fatal(err)
	}
	if exists(left) || !m.running[unitName(dir)] {
		t.Errorf("old unit there: %v; running %v", exists(left), m.running)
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
	got := olderLaunchdServices(s, dir)
	if len(got) != 1 || got[0].name() != "launchd agent "+older {
		t.Errorf("older services %v, want %s", got, older)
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
