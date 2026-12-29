package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	meshnode "github.com/google/agentmesh/export/node"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Model the OS supervisor, while retaining the real service config writes.
// Tests never invoke launchctl/systemctl on the user's machine.
type testSupervisor struct {
	running, unloaded         bool
	stops, starts, failStarts int
	onStop                    func()
}

func installTestSupervisor(t *testing.T, dir string, running bool) *testSupervisor {
	t.Helper()
	// No launchd retries: a bootstrap that fails here fails the start, as a
	// systemctl restart does.
	services := &serviceManager{booted: machineServices.booted, home: os.UserHomeDir, wait: launchdWait{unload: 200 * time.Millisecond, poll: time.Millisecond}}
	state := &testSupervisor{}
	services.command = func(_ context.Context, command string, args ...string) ([]byte, error) {
		if command == "systemctl" || command == "busctl" {
			units := filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user")
			if out, ok := findingUnits(units, args[1:], func(string) string { return map[bool]string{true: "active", false: "inactive"}[state.running] }, nil, nil, nil); ok {
				return out, nil
			}
		}
		action := ""
		if len(args) > 0 {
			action = args[0]
		}
		if command == "systemctl" && len(args) > 1 {
			action = args[1]
		}
		switch action {
		case "print":
			if state.unloaded {
				return []byte("Could not find service"), errors.New("test job not loaded")
			}
			job := map[bool]string{true: "\tstate = running\n", false: "\tstate = waiting\n"}[state.running]
			if b, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "Library", "LaunchAgents", filepath.Base(args[1])+".plist")); err == nil {
				job += "\targuments = {\n\t\t" + strings.Join(plistArgs(string(b)), "\n\t\t") + "\n\t}\n"
			}
			return []byte(job), nil
		case "is-active":
			if state.running {
				return []byte("active\n"), nil
			}
			return []byte("inactive\n"), nil
		case "bootout", "stop":
			state.running = false
			state.unloaded = command == "launchctl"
			state.stops++
			if state.onStop != nil {
				state.onStop()
			}
		case "bootstrap", "restart":
			state.starts++
			if state.failStarts > 0 {
				state.failStarts--
				return nil, errors.New("test service start failed")
			}
			state.running = true
			state.unloaded = false
		}
		return []byte("yes\n"), nil
	}
	useServices(t, services)
	svc, err := machineServices.newService(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if svc == nil {
		t.Skip("no supported user service")
	}
	if err := svc.start(serviceSpec{exe: "/old/agentiscaled", dataDir: dir, path: "/old/path"}); err != nil {
		t.Fatal(err)
	}
	state.running, state.starts, state.stops = running, 0, 0
	return state
}

func upWizardInput(t *testing.T, text string) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	oldInput, oldInteractive := os.Stdin, interactive
	os.Stdin, interactive = f, func() bool { return true }
	t.Cleanup(func() { os.Stdin, interactive = oldInput, oldInteractive; f.Close() })
}

func seededUpSettings(t *testing.T) (string, settings) {
	t.Helper()
	dir := withDefaultDataDir(t)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	saved := settings{Control: "https://control.test", BindAddr: "", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: "saved-network", MeshURL: mesh.srv.URL, Path: "/old/path"}
	writeSettings(t, dir, saved)
	return dir, saved
}

func TestUpAgentSetupFailureKeepsServiceRunning(t *testing.T) {
	for _, failure := range []string{"login cancelled", "invalid workspace"} {
		t.Run(failure, func(t *testing.T) {
			dir, saved := seededUpSettings(t)
			supervisor := installTestSupervisor(t, dir, true)
			home := filepath.Join(t.TempDir(), "codex-home")
			t.Setenv("CODEX_HOME", home)
			t.Setenv("CODEX_API_KEY", "")
			workspace := t.TempDir()
			if failure == "invalid workspace" {
				workspace = dir
				write(t, filepath.Join(home, "auth.json"), "{}")
			}
			upWizardInput(t, "y\n\n\n"+workspace+"\n\n\n\n")
			oldRun := runAttached
			runAttached = func(context.Context, *exec.Cmd) error {
				if !supervisor.running {
					t.Error("working node was stopped during runtime login")
				}
				return errors.New("login cancelled")
			}
			t.Cleanup(func() { runAttached = oldRun })
			if err := RunUp(context.Background(), []string{"-clients", "none"}, io.Discard); err == nil {
				t.Fatal("setup unexpectedly succeeded")
			}
			got, err := loadSettings(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !supervisor.running || supervisor.stops != 0 || !reflect.DeepEqual(got, saved) {
				t.Fatalf("setup disrupted working node: running=%v stops=%d settings=%+v", supervisor.running, supervisor.stops, got)
			}
		})
	}
}

func TestUpRestoresRunningServiceAfterStartFailure(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(map[bool]string{true: "running", false: "stopped"}[running], func(t *testing.T) {
			dir, saved := seededUpSettings(t)
			supervisor := installTestSupervisor(t, dir, running)
			supervisor.failStarts = 1
			err := RunUp(context.Background(), []string{"-y", "-clients", "none", "-log-level", "debug"}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "test service start failed") {
				t.Fatalf("startup failure = %v", err)
			}
			got, loadErr := loadSettings(dir)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if supervisor.running != running {
				t.Fatalf("running=%v, was %v", supervisor.running, running)
			}
			if running && (!reflect.DeepEqual(got, saved) || supervisor.starts != 2) {
				t.Fatalf("did not restore previous settings/service: %+v starts=%d", got, supervisor.starts)
			}
			if !running && supervisor.starts != 1 {
				t.Fatalf("restarted a previously stopped service: %d starts", supervisor.starts)
			}
		})
	}
}

// Rule I7: up changes the settings as one change too (TestAgentsChangeIsWhole):
// stopped or failing at each of its calls to the operating system in turn,
// it leaves the settings before it or those after, the service that runs has
// started with what they say, and one that ran before runs again unless the
// change is made. Only where no node ran do the settings stay when the service
// doesn't start.
func TestUpChangeIsWhole(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		fresh, running, unserv, off bool // fresh: no settings yet; unserv: the service can't start with the change; off: -foreground
		args                        []string
		fails, stays                bool
	}{
		{name: "running", running: true},
		{name: "running, not started", running: true, unserv: true, fails: true},
		{name: "running, not joined", running: true, args: []string{"-network", "another-network"}, fails: true},
		{name: "running, to the foreground", running: true, off: true},
		{name: "stopped"},
		{name: "stopped, not started", unserv: true, fails: true, stays: true},
		{name: "new", fresh: true},
		{name: "new, not started", fresh: true, unserv: true, fails: true, stays: true},
		{name: "running without settings, not started", fresh: true, running: true, unserv: true, fails: true, stays: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := func(t *testing.T) (change func() error, check func(stopped bool) (after bool)) {
				dir, _ := seededUpSettings(t)
				path := filepath.Join(dir, settingsFile)
				if tc.fresh {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
				before, _ := os.ReadFile(path)
				sup := installTestSupervisor(t, dir, tc.running)
				// No node runs here to wait for: up stops once it has started
				// the service with the change.
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				startedWith := before
				run := machineServices.command
				machineServices.command = func(c context.Context, command string, args ...string) ([]byte, error) {
					starts := sup.starts
					now, _ := os.ReadFile(path)
					changed := !bytes.Equal(now, before)
					if sup.failStarts = 0; tc.unserv && changed {
						sup.failStarts = 1
					}
					b, err := run(c, command, args...)
					if sup.starts > starts {
						startedWith = now
						if err == nil && changed {
							cancel()
						}
					}
					return b, err
				}
				args := append([]string{"-y", "-clients", "none", "-log-level", "debug"}, tc.args...)
				if tc.off {
					args = append(args, "-foreground")
				}
				return func() error {
						err := RunUp(ctx, args, io.Discard)
						if errors.Is(err, context.Canceled) && sup.running {
							return nil // after the change
						}
						return err
					}, func(stopped bool) bool {
						t.Helper()
						now, _ := os.ReadFile(path)
						after := !bytes.Equal(now, before)
						if s, err := loadSettings(dir); after && (err != nil || s.LogLevel != "debug" || s.PeerID == "") {
							t.Errorf("settings neither as before nor as after: %+v, %v", s, err)
						}
						if sup.running && !bytes.Equal(startedWith, now) {
							t.Errorf("the service runs with\n%s\nand the settings are\n%s", startedWith, now)
						}
						if tc.running && !tc.fresh && !after && !stopped && !sup.running {
							t.Error("the service was not started again")
						}
						return after
					}
			}

			change, check := start(t)
			steps := recordSteps(t)
			err := change()
			calls := slices.Clone(*steps)
			if after := check(false); (err != nil) != tc.fails || after != (!tc.fails || tc.stays) {
				t.Fatalf("up: %v; saved %v", err, after)
			}
			for n := 1; n <= len(calls); n++ {
				t.Run(fmt.Sprintf("call %d (%s)", n, calls[n-1].op), func(t *testing.T) {
					change, check := start(t)
					stop := stopOnSyncFailure(t)
					was := fileSteps
					failStep(t, n)
					err := runUntilStopped(change)
					fileSteps = was
					if after := check(*stop); err == nil && !*stop && !after {
						t.Error("the change was reported as made and is not")
					}
				})
			}
		})
	}
}

// An agent up sets up starts out taking tasks (R11), also under an ID whose
// earlier agent was removed while its node went on serving it, which keeps
// that agent's drain.
func TestUpLiftsADrainLeftUnderItsNewAgentsID(t *testing.T) {
	dir, _ := seededUpSettings(t)
	installTestSupervisor(t, dir, false)
	home, command := t.TempDir(), filepath.Join(t.TempDir(), "codex")
	write(t, filepath.Join(home, "auth.json"), "{}")
	write(t, command, "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(command, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	t.Setenv("PATH", filepath.Dir(command)+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := saveDrain(dir, "codex", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	upWizardInput(t, "y\n\n\n"+t.TempDir()+"\n\n\n\n")
	var out bytes.Buffer
	if err := RunUp(t.Context(), []string{"-clients", "none", "-foreground", "-skill=false"}, &out); err != nil {
		t.Fatalf("up: %v\n%s", err, &out)
	}
	s, err := loadSettings(dir)
	if err != nil || len(s.Agents) != 1 || s.Agents[0].stateKey() != "codex" {
		t.Fatalf("agents %+v, %v\n%s", s.Agents, err, &out)
	}
	if loadDrain(drainPath(dir, "codex")) != nil {
		t.Error("the new agent starts out drained")
	}
}

// A service that failed to start and can't be stopped may run with the
// updated settings, so up leaves them: a node never runs with others than its
// settings.
func TestUpKeepsTheSettingsOfAServiceItCantStop(t *testing.T) {
	dir, _ := seededUpSettings(t)
	supervisor := installTestSupervisor(t, dir, true)
	run := machineServices.command
	machineServices.command = func(ctx context.Context, command string, args ...string) ([]byte, error) {
		starts := supervisor.starts
		if starts > 0 && (slices.Contains(args, "stop") || slices.Contains(args, "bootout")) {
			return nil, errors.New("test service stop failed")
		}
		b, err := run(ctx, command, args...)
		if supervisor.starts > starts {
			return nil, errors.New("test service start failed")
		}
		return b, err
	}
	err := RunUp(context.Background(), []string{"-y", "-clients", "none", "-log-level", "debug"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "test service start failed") || !strings.Contains(err.Error(), "The change is saved") {
		t.Fatalf("up: %v", err)
	}
	if got, err := loadSettings(dir); err != nil || got.LogLevel != "debug" || !supervisor.running || supervisor.starts != 1 {
		t.Fatalf("settings %+v, %v; running %v after %d starts", got, err, supervisor.running, supervisor.starts)
	}
}

func TestUpReportsRecoveryFailure(t *testing.T) {
	dir, _ := seededUpSettings(t)
	supervisor := installTestSupervisor(t, dir, true)
	supervisor.failStarts = 2
	err := RunUp(context.Background(), []string{"-y", "-clients", "none"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "previous") {
		t.Fatalf("recovery failure missing from error: %v", err)
	}
	if supervisor.running {
		t.Fatal("reported restored service despite restart failure")
	}
}

func TestUpUsesShellCodexHomeForClientSetup(t *testing.T) {
	for _, savedOverride := range []bool{true, false} {
		t.Run(map[bool]string{true: "saved override", false: "saved default"}[savedOverride], func(t *testing.T) {
			dir, saved := seededUpSettings(t)
			installTestSupervisor(t, dir, false)
			savedHome := filepath.Join(os.Getenv("HOME"), ".codex")
			var savedEnv []string
			if savedOverride {
				savedHome = filepath.Join(t.TempDir(), "hosted-config")
				savedEnv = []string{"CODEX_HOME=" + savedHome}
			}
			write(t, filepath.Join(savedHome, "auth.json"), "{}")
			clientHome := filepath.Join(t.TempDir(), "client-config")
			t.Setenv("CODEX_HOME", clientHome)
			logPath := filepath.Join(t.TempDir(), "client-env")
			bin := t.TempDir()
			command := filepath.Join(bin, "codex")
			write(t, command, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo codex-test; exit 0; fi\nprintf '%s\\n' \"$CODEX_HOME\" >> "+shellQuote(logPath)+"\nif [ \"$2\" = list ]; then echo '[]'; fi\n")
			if err := os.Chmod(command, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			saved.Agents = []agentConfig{{Runtime: "codex", Name: "codex", Dir: t.TempDir(), Command: command, Env: savedEnv}}
			writeSettings(t, dir, saved)
			var output bytes.Buffer
			if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "codex"}, &output); err != nil {
				t.Fatalf("up: %v\n%s", err, &output)
			}
			env, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("client was not connected: %v\n%s", err, &output)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(env)), "\n") {
				if line != clientHome {
					t.Errorf("client used CODEX_HOME %q, want %q", line, clientHome)
				}
			}
		})
	}
}

func TestUpRestoresServiceAfterSettingsSaveFailure(t *testing.T) {
	dir, saved := seededUpSettings(t)
	supervisor := installTestSupervisor(t, dir, true)
	supervisor.onStop = func() {
		supervisor.onStop = nil
		failRenamesTo(t, filepath.Join(dir, settingsFile))
	}
	err := RunUp(context.Background(), []string{"-y", "-clients", "none", "-log-level", "debug"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "save settings") {
		t.Fatalf("save error = %v", err)
	}
	got, loadErr := loadSettings(dir)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if !supervisor.running || supervisor.starts != 1 || !reflect.DeepEqual(got, saved) {
		t.Fatalf("save failure did not restore service: running=%v starts=%d settings=%+v", supervisor.running, supervisor.starts, got)
	}
}

func TestUpStopsInstalledServiceBeforeStoreAccess(t *testing.T) {
	dir, _ := seededUpSettings(t)
	supervisor := installTestSupervisor(t, dir, false)
	// A restartable job can be between attempts while its last process is
	// releasing the store. Stopping the installed job must settle that first.
	store, err := meshnode.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	supervisor.onStop = func() { supervisor.onStop = nil; store.Close() }
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if supervisor.stops != 1 || supervisor.starts != 0 {
		t.Fatalf("service transitions: stops=%d starts=%d", supervisor.stops, supervisor.starts)
	}
}

// Stopping up after the updated node has started, as with Ctrl-C at a
// client's prompt, leaves that node running with its new settings.
func TestUpStoppedAfterStartKeepsTheNewNode(t *testing.T) {
	dir, saved := seededUpSettings(t)
	supervisor := installTestSupervisor(t, dir, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := machineServices.command
	machineServices.command = func(c context.Context, command string, args ...string) ([]byte, error) {
		b, err := run(c, command, args...)
		if supervisor.starts == 1 {
			cancel()
		}
		return b, err
	}
	err := RunUp(ctx, []string{"-y", "-clients", "codex", "-log-level", "debug"}, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("up = %v, want it stopped", err)
	}
	got, loadErr := loadSettings(dir)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if !supervisor.running || supervisor.starts != 1 || got.LogLevel != "debug" || reflect.DeepEqual(got, saved) {
		t.Fatalf("rolled back the started node: running=%v starts=%d settings=%+v", supervisor.running, supervisor.starts, got)
	}
}

// A saved agent that can't start doesn't keep the node, and so its other
// agents, from starting with up: it is left as saved, and up says why. A
// name no node can serve still fails up before the working node stops.
func TestUpStartsTheNodeBesideAnAgentThatCantStart(t *testing.T) {
	dir, saved := seededUpSettings(t)
	command := filepath.Join(t.TempDir(), "codex")
	write(t, command, "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(command, 0o700); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	write(t, filepath.Join(home, "auth.json"), "{}")
	broken := agentConfig{Runtime: "codex", Name: "broken", ID: "broken", UID: "u-broken", Command: command, Dir: filepath.Join(t.TempDir(), "gone")}
	held := agentConfig{Runtime: "agy", Name: "held", ID: "held", UID: "u-held", Command: command, Dir: t.TempDir(), OwnConfig: true}
	good := agentConfig{Runtime: "codex", Name: "good", ID: "good", UID: "u-good", Command: command, Dir: t.TempDir(), Env: []string{"CODEX_HOME=" + home}}
	saved.Agents = []agentConfig{broken, held, good}
	writeSettings(t, dir, saved)
	supervisor := installTestSupervisor(t, dir, true)

	// No node runs here to wait for: up stops once it has started the service.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := machineServices.command
	machineServices.command = func(c context.Context, command string, args ...string) ([]byte, error) {
		b, err := run(c, command, args...)
		if supervisor.starts == 1 {
			cancel()
		}
		return b, err
	}
	var out bytes.Buffer
	if err := RunUp(ctx, []string{"-y", "-clients", "none"}, &out); !errors.Is(err, context.Canceled) {
		t.Fatalf("up: %v\n%s", err, &out)
	}
	for _, want := range []string{"Agent broken has a problem", "is not a directory", "Agent held has a problem", "can't run at -isolation os"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, &out)
		}
	}
	if strings.Contains(out.String(), "Agent good") {
		t.Errorf("the working agent was reported:\n%s", &out)
	}
	if !supervisor.running || supervisor.starts != 1 {
		t.Fatalf("running %v after %d starts", supervisor.running, supervisor.starts)
	}
	if got, err := loadSettings(dir); err != nil || !reflect.DeepEqual(got.Agents, saved.Agents) {
		t.Fatalf("saved agents %+v, %v", got.Agents, err)
	}

	saved.Agents = []agentConfig{good, {Runtime: "codex", Name: "Bad Name", ID: "bad", UID: "u-bad", Command: command, Dir: t.TempDir()}}
	writeSettings(t, dir, saved)
	supervisor.stops = 0
	if err := RunUp(t.Context(), []string{"-y", "-clients", "none"}, io.Discard); err == nil || !strings.Contains(err.Error(), "agent name") || supervisor.stops != 0 {
		t.Fatalf("a name no node can serve: %v, %d stops", err, supervisor.stops)
	}
}
