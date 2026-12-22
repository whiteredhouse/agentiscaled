package node

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// Re-running up must not silently remove the hosted agent or reset node flags.
func TestUpPreservesHostedAgent(t *testing.T) {
	dir := withDefaultDataDir(t)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	command := filepath.Join(t.TempDir(), "codex")
	write(t, command, "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(command, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agentProfileDir(dir, "helper"), "auth.json"), "{}")
	want := settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "debug", Agents: []agentConfig{{Runtime: "codex", Dir: t.TempDir(), Command: command, Name: "helper", UID: "a1", Description: "Helps", OwnConfig: true, Isolation: isolationNone, IgnoreDirSkills: true, Env: []string{"CODEX_HOME=/saved/config"}}}, PeerID: pid, NetworkID: "saved-network", MeshURL: mesh.srv.URL}
	writeSettings(t, dir, want)
	want.Clients, want.Foreground = "none", true // the choices this up is given
	var out bytes.Buffer
	for i := 0; i < 2; i++ {
		if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none"}, &out); err != nil {
			t.Fatal(err)
		}
		got, err := loadSettings(dir)
		if err != nil {
			t.Fatal(err)
		}
		got.Path, want.Path = "", ""
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("up changed settings:\ngot %+v\nwant %+v", got, want)
		}
	}
	// An agent saved before agent IDs gets one, and keeps the rest.
	want.Agents[0].UID = ""
	writeSettings(t, dir, want)
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none"}, &out); err != nil {
		t.Fatal(err)
	}
	got, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !caller.ValidAgentID(got.Agents[0].UID) {
		t.Fatalf("no agent ID: %+v", got.Agents)
	}
	got.Path, got.Agents[0].UID = "", ""
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("up changed settings:\ngot %+v\nwant %+v", got, want)
	}
}

func TestDefaultClientsIncludeHostedNode(t *testing.T) {
	t.Parallel()
	if len(selectClients(clientsAuto)) == 0 {
		t.Fatal("hosting an agent must not disable default local clients")
	}
	w, _ := testWizard("\n\n")
	got, err := w.chooseClients([]string{"claude-desktop", "codex"})
	if err != nil || got != "claude-desktop,codex" {
		t.Fatalf("clients = %q, %v", got, err)
	}
}

func TestWizardHostsAgentOnSelectedNode(t *testing.T) {
	dir := withDefaultDataDir(t)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	bin := t.TempDir()
	command := filepath.Join(bin, "codex")
	write(t, command, "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(command, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "owner-codex"))
	write(t, filepath.Join(os.Getenv("CODEX_HOME"), "auth.json"), "{}")
	// An old independent node must remain untouched.
	oldDir := filepath.Join(filepath.Dir(dir), "agentiscale-codex-2")
	write(t, filepath.Join(oldDir, settingsFile), "legacy node")
	workspace := t.TempDir()
	input, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if _, err := input.WriteString("y\n\n\n" + workspace + "\n\n\n\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	oldStdin, oldInteractive, oldRun := os.Stdin, interactive, runAttached
	os.Stdin, interactive = input, func() bool { return true }
	runAttached = func(_ context.Context, cmd *exec.Cmd) error {
		t.Fatalf("setup launched another process: %v", cmd.Args)
		return nil
	}
	t.Cleanup(func() { os.Stdin, interactive, runAttached = oldStdin, oldInteractive, oldRun })
	var out bytes.Buffer
	if err := RunUp(context.Background(), []string{"-foreground", "-clients", "none"}, &out); err != nil {
		t.Fatal(err)
	}
	got, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.PeerID != pid || len(got.Agents) != 1 || got.Agents[0].Runtime != "codex" || got.Agents[0].Dir != workspace || got.Agents[0].Name != "codex" || got.Agents[0].OwnConfig {
		t.Fatalf("selected node settings: %+v", got)
	}
	legacy, err := os.ReadFile(filepath.Join(oldDir, settingsFile))
	if err != nil || string(legacy) != "legacy node" {
		t.Fatalf("legacy node changed: %q %v", legacy, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "agentiscale-codex")); !os.IsNotExist(err) {
		t.Fatalf("created a second node: %v", err)
	}
}

func TestUpPreservesDefaultOwnerConfig(t *testing.T) {
	dir := withDefaultDataDir(t)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	command := filepath.Join(t.TempDir(), "codex")
	write(t, command, "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(command, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.Getenv("HOME"), ".codex", "auth.json"), "{}")
	original := settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", Agents: []agentConfig{{Runtime: "codex", Dir: t.TempDir(), Command: command, Name: "helper", UID: "a1"}}, PeerID: pid, MeshURL: mesh.srv.URL}
	writeSettings(t, dir, original)
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "different-owner"))
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none"}, io.Discard); err != nil {
		t.Fatalf("up switched away from the saved default owner configuration: %v", err)
	}
	got, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Agents) != 1 || len(got.Agents[0].Env) != 0 {
		t.Fatalf("captured another owner configuration: %+v", got.Agents)
	}
	// up leaves the agent to `agent add` and `agent remove`.
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none", "-agent="}, io.Discard); err == nil || !strings.Contains(err.Error(), "not defined") {
		t.Fatalf("up took -agent: %v", err)
	}
	// Explicit values still override the saved values, including false and empty.
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none", "-bind-addr="}, io.Discard); err != nil {
		t.Fatal(err)
	}
	got, err = loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.BindAddr != "" || !reflect.DeepEqual(got.Agents, original.Agents) {
		t.Fatalf("explicit overrides: %+v", got)
	}
}

// `up` keeps the owner's choice of agent clients and of the foreground: a
// flag given replaces the saved choice, and a plain `up` later, as after
// `down` or `reset`, neither connects clients the owner left out nor
// installs a login service for a foreground node. No client is connected
// here, so the test never touches a real client configuration.
func TestUpKeepsClientsAndForeground(t *testing.T) {
	dir := withDefaultDataDir(t)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", Clients: "codex", PeerID: pid, MeshURL: mesh.srv.URL})
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadSettings(dir); got.Clients != "none" || !got.Foreground {
		t.Fatalf("flags did not replace the saved choices: clients %q, foreground %t", got.Clients, got.Foreground)
	}
	var out bytes.Buffer
	if err := RunUp(context.Background(), []string{"-y"}, &out); err != nil {
		t.Fatalf("plain up: %v\n%s", err, &out)
	}
	got, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Clients != "none" || !got.Foreground {
		t.Fatalf("plain up dropped the saved choices: clients %q, foreground %t", got.Clients, got.Foreground)
	}
	if !strings.Contains(out.String(), "Run the node with:") || strings.Contains(out.String(), "background service") {
		t.Fatalf("plain up left the foreground:\n%s", &out)
	}
}
