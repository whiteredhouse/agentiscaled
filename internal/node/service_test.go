package node

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeLaunchd models launchctl where bootout returns before launchd has let
// go of the job: print still finds it for a few more calls, and a bootstrap
// until then fails the way launchd does.
type fakeLaunchd struct {
	loaded     bool
	lingering  int // print calls that still find the job after bootout
	bootstraps int
	ran        []string
}

func (f *fakeLaunchd) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.ran = append(f.ran, args[0])
	switch args[0] {
	case "bootout":
		if !f.loaded {
			return []byte("Boot-out failed: 3: No such process"), errors.New("exit status 3")
		}
		f.loaded = false
	case "print":
		if f.lingering > 0 {
			f.lingering--
			return []byte("state = not running\n"), nil
		}
		if !f.loaded {
			return []byte("Could not find service"), errors.New("exit status 113")
		}
		return []byte("state = running\n"), nil
	case "bootstrap":
		f.bootstraps++
		if f.loaded || f.lingering > 0 {
			return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
		}
		f.loaded = true
	}
	return nil, nil
}

func fakeLaunchdService(t *testing.T, f *fakeLaunchd) *launchdService {
	t.Helper()
	services := &serviceManager{command: f.run, wait: launchdWait{unload: 30 * time.Second, load: 30 * time.Second, poll: time.Millisecond}}
	return &launchdService{manager: services, label: "net.agentiscale.agentiscaled", home: t.TempDir(), uid: 501}
}

// Restarting a running node waits until launchd has unloaded the old job
// before it loads the new one, instead of failing with error 5.
func TestLaunchdRestartWaitsForBootout(t *testing.T) {
	t.Parallel()
	f := &fakeLaunchd{loaded: true}
	svc := fakeLaunchdService(t, f)
	orig := f.run
	svc.manager.command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		out, err := orig(context.Background(), name, args...)
		if args[0] == "bootout" && err == nil {
			f.lingering = 3
		}
		return out, err
	}
	if err := svc.stop(); err != nil {
		t.Fatal(err)
	}
	if err := svc.start(serviceSpec{exe: "/usr/local/bin/agentiscaled", dataDir: "/Users/a/.config/agentiscale"}); err != nil {
		t.Fatalf("restart: %v (ran %v)", err, f.ran)
	}
	if !f.loaded || f.bootstraps != 1 {
		t.Fatalf("loaded %v after %d bootstraps; ran %v", f.loaded, f.bootstraps, f.ran)
	}
}

// launchd can refuse a bootstrap for a moment after the job is gone; start
// tries again within its wait.
func TestLaunchdStartRetriesBootstrap(t *testing.T) {
	t.Parallel()
	f := &fakeLaunchd{}
	svc := fakeLaunchdService(t, f)
	refusals := 2
	orig := f.run
	svc.manager.command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if args[0] == "bootstrap" && refusals > 0 {
			refusals--
			return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
		}
		return orig(context.Background(), name, args...)
	}
	if err := svc.start(serviceSpec{exe: "/usr/local/bin/agentiscaled", dataDir: "/Users/a/.config/agentiscale"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !f.loaded {
		t.Fatalf("not loaded; ran %v", f.ran)
	}
}

// A job that never unloads, and a bootstrap that keeps failing, are
// reported instead of waited on forever.
func TestLaunchdGivesUp(t *testing.T) {
	t.Parallel()
	f := &fakeLaunchd{loaded: true}
	svc := fakeLaunchdService(t, f)
	svc.manager.wait.unload = 50 * time.Millisecond
	svc.manager.command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if args[0] == "bootout" {
			return nil, nil // claims success, but the job stays
		}
		return f.run(context.Background(), name, args...)
	}
	if err := svc.stop(); err == nil || !strings.Contains(err.Error(), "still loaded") {
		t.Fatalf("stop of a job that stays: %v", err)
	}

	f = &fakeLaunchd{}
	svc = fakeLaunchdService(t, f)
	svc.manager.wait.load = 50 * time.Millisecond
	svc.manager.command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if args[0] == "bootstrap" {
			return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
		}
		return f.run(context.Background(), name, args...)
	}
	err := svc.start(serviceSpec{exe: "/usr/local/bin/agentiscaled", dataDir: "/Users/a/.config/agentiscale"})
	if err == nil || !strings.Contains(err.Error(), "Input/output error") {
		t.Fatalf("start with a bootstrap that keeps failing: %v", err)
	}
}
