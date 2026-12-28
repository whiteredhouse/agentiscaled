package node

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// The node's own commands take their -data-dir default from
// AGENTISCALE_DATA_DIR, as the client commands do, so an exported variable
// never splits the node from its clients.
func TestDataDirFromEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	platformDir := nodestate.DefaultDataDir()
	envDir := filepath.Join(home, "environment node")
	flagDir := filepath.Join(home, "explicit node")
	for dir, name := range map[string]string{platformDir: "platform-agent", envDir: "environment-agent", flagDir: "explicit-agent"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeSettings(t, dir, settings{Agents: []agentConfig{{Runtime: "codex", Name: name, Dir: home}}})
	}
	for _, tc := range []struct {
		name string
		env  string
		args []string
		want string
	}{
		{"platform default", "", nil, "platform-agent"},
		{"environment", envDir, nil, "environment-agent"},
		{"explicit flag", envDir, []string{"-data-dir", flagDir}, "explicit-agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(nodestate.DataDirEnv, tc.env)
			var out bytes.Buffer
			if err := RunAgent(context.Background(), append([]string{"list"}, tc.args...), &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("agent list shows another node's agents, want %s:\n%s", tc.want, out.String())
			}
		})
	}
}

// A node in the variable's directory is still not the default node: its
// service, client entry and printed commands name its directory, so they
// work from a shell without the variable.
func TestDataDirFromEnvironmentIsNotDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	envDir := filepath.Join(home, "environment node")
	t.Setenv(nodestate.DataDirEnv, envDir)
	if got := upCommand(envDir); !strings.Contains(got, "-data-dir") {
		t.Errorf("upCommand(%q) = %q, want -data-dir", envDir, got)
	}
	if serviceSuffix(envDir) == "" {
		t.Errorf("serviceSuffix(%q) is the default node's", envDir)
	}
	if e := mcpEntryFor("/x/agentiscaled", envDir); len(e.Args) < 3 || e.Args[2] != envDir {
		t.Errorf("mcpEntryFor(%q) = %v, want -data-dir", envDir, e.Args)
	}
	if got := clientEntryName(envDir); got == "agentiscale" {
		t.Errorf("clientEntryName(%q) is the default node's", envDir)
	}
}

// The printed fix names the halted node's directory even for the default
// node: in a shell whose AGENTISCALE_DATA_DIR selects a second node, a
// bare 'agentiscaled reset' would clear the second node's enrollment.
func TestRecoveryCommandsNameTheDefaultNode(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, filepath.Join(t.TempDir(), "second node"))
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	h := newHalt(haltRemoved, "net-1", def)
	for _, want := range []string{resetCommand(def), upCommand(def), "reset -data-dir " + shellQuote(def), "up -data-dir " + shellQuote(def)} {
		if !strings.Contains(h.Message, want) {
			t.Errorf("halt line %q lacks %q", h.Message, want)
		}
	}
	if strings.Contains(h.Message, "'agentiscaled reset'") || strings.Contains(h.Message, "'agentiscaled up'") {
		t.Errorf("halt line has a bare command: %q", h.Message)
	}

	// A halt an older version saved, with bare commands, is worded anew
	// wherever it is read, the client commands' check before any other
	// read included, and reading never writes it: a reset between two
	// reads of status stays done.
	old := h
	old.Message = "This node stopped: it was removed from network net-1. Run 'agentiscaled reset', then 'agentiscaled up', to join again as a new node."
	if err := saveHalt(def, old); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(def, haltFile)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodestate.CheckHalt(def); err == nil || err.Error() != h.Message {
		t.Errorf("CheckHalt = %v, want %q", err, h.Message)
	}
	got, err := loadHalt(def)
	if err != nil || got == nil || got.Message != h.Message || !got.At.Equal(old.At) {
		t.Fatalf("loadHalt = %+v, %v; want message %q", got, err, h.Message)
	}
	statusOf(t, def)
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("reading the halt changed its file: %v\n%s", err, after)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	statusOf(t, def)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("status after reset brought the halt back: %v", err)
	}
}

// Codex can forward variables from its own environment (env_vars), whose
// values the node cannot see: an entry forwarding AGENTISCALE_DATA_DIR
// without -data-dir may serve any node, so disconnecting the default node
// leaves it alone.
func TestCodexForwardedDataDirIsNotTheDefaultNode(t *testing.T) {
	def := withDefaultDataDir(t)
	dir := t.TempDir()
	listFile, log := filepath.Join(dir, "list.json"), filepath.Join(dir, "calls")
	list := `[` +
		`{"name":"second","transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp"],"env_vars":["AGENTISCALE_DATA_DIR"]}},` +
		`{"name":"third","transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp"],"env_vars":[{"name":"AGENTISCALE_DATA_DIR","source":"local"}]}},` +
		`{"name":"home","transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp"],"env_vars":["HOME"]}},` +
		`{"name":"pinned","transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp","-data-dir",` + strconv.Quote(def) + `],"env_vars":["AGENTISCALE_DATA_DIR"]}}` +
		`]`
	if err := os.WriteFile(listFile, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$2\" in\nlist) cat " + shellQuote(listFile) + ";;\n*) shift; echo \"$*\" >> " + shellQuote(log) + ";;\nesac\n"
	cmd := filepath.Join(dir, "codex")
	if err := os.WriteFile(cmd, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	c := &codexClient{command: cmd, home: home}

	have, err := c.entries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"second": false, "third": false, "home": false, "pinned": true} {
		if got := servesNode(have[name], def); got != want {
			t.Errorf("servesNode(%s %+v, default) = %v, want %v", name, have[name], got, want)
		}
	}

	var out bytes.Buffer
	disconnectClients(context.Background(), &out, []agentClient{c}, def)
	b, _ := os.ReadFile(log)
	if calls := strings.TrimSpace(string(b)); calls != "remove pinned" {
		t.Errorf("codex calls %q, want only the pinned entry removed\n%s", calls, &out)
	}
}

// A named private check reaches the named agent's profile in the node that
// AGENTISCALE_DATA_DIR selects; an unnamed one keeps a new empty directory,
// so the variable never puts check profiles in a node's directory.
func TestRuntimeCheckDataDirFromEnvironment(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	data, fixtures := t.TempDir(), t.TempDir()
	t.Setenv(nodestate.DataDirEnv, data)
	script := filepath.Join(fixtures, "record-profile.sh")
	record := filepath.Join(fixtures, "observed")
	if err := os.WriteFile(script, []byte("printf '%s' \"$AGENTISCALE_CONFIG_DIR\" > \"$1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := "sh " + shellQuote(script) + " " + shellQuote(record)
	check := func(extra ...string) string {
		t.Helper()
		args := append([]string{"-owner-config=false", "-command", command}, extra...)
		if err := runRuntimeCheck(t.Context(), args, io.Discard); err == nil {
			t.Fatal("the recording agent did not reply to initialize")
		}
		raw, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if got, want := check("-name", "reviewer"), filepath.Join(data, "agents", "reviewer", "profile"); got != want {
		t.Errorf("named check profile %q, want %q", got, want)
	}
	if got := check(); strings.HasPrefix(got, data+string(filepath.Separator)) {
		t.Errorf("unnamed check put its profile in the node's directory: %q", got)
	}
	other := t.TempDir()
	if got, want := check("-name", "reviewer", "-data-dir", other), filepath.Join(other, "agents", "reviewer", "profile"); got != want {
		t.Errorf("-data-dir check profile %q, want %q", got, want)
	}
	// An explicit empty -data-dir still asks for a new directory.
	if got := check("-name", "reviewer", "-data-dir="); strings.HasPrefix(got, data+string(filepath.Separator)) {
		t.Errorf("-data-dir= check used the variable's node: %q", got)
	}

	// A renamed agent keeps the key of its first name, which another agent
	// can then take as its name: the check finds each by the settings.
	writeSettings(t, data, settings{Agents: []agentConfig{
		{Runtime: "acp", Name: "code-reviewer", ID: "reviewer", Command: "sh", Dir: fixtures},
		{Runtime: "acp", Name: "reviewer", ID: "reviewer-2", Command: "sh", Dir: fixtures},
	}})
	if got, want := check("-name", "reviewer"), filepath.Join(data, "agents", "reviewer-2", "profile"); got != want {
		t.Errorf("reused name's profile %q, want %q", got, want)
	}
	if got, want := check("-name", "code-reviewer"), filepath.Join(data, "agents", "reviewer", "profile"); got != want {
		t.Errorf("renamed agent's profile %q, want %q", got, want)
	}
	writeSettings(t, data, settings{Agents: []agentConfig{
		{Runtime: "acp", Name: "code-reviewer", ID: "reviewer", Command: "sh", Dir: fixtures},
	}})
	err := runRuntimeCheck(t.Context(), []string{"-owner-config=false", "-command", command, "-name", "reviewer"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), `"code-reviewer"`) {
		t.Errorf("a name that is another agent's key: %v", err)
	}

	// A check with the owner's configuration opens no profile, so neither
	// that name nor settings that don't parse stop it before launch.
	ownerCheck := func() {
		t.Helper()
		os.Remove(record)
		if err := runRuntimeCheck(t.Context(), []string{"-command", command, "-name", "reviewer", "-data-dir", data}, io.Discard); err == nil || strings.Contains(err.Error(), "code-reviewer") || strings.Contains(err.Error(), "load settings") {
			t.Errorf("owner-config check stopped on the node's settings: %v", err)
		}
		if _, err := os.Stat(record); err != nil {
			t.Errorf("owner-config check never launched the agent: %v", err)
		}
	}
	ownerCheck()
	if err := os.WriteFile(filepath.Join(data, settingsFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownerCheck()
}

// up makes the node it brings up agentiscale's current node, and a later
// command without -data-dir acts on it.
func TestUpMakesItsNodeCurrent(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	dir := filepath.Join(filepath.Dir(def), "agentiscale-second")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, MeshURL: mesh.srv.URL})
	var out bytes.Buffer
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none", "-data-dir", dir}, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if !strings.Contains(out.String(), `it is the current node, "second"`) {
		t.Fatalf("up does not say it switched the current node:\n%s", &out)
	}
	if got, _ := nodestate.CurrentDataDir(); got != dir {
		t.Fatalf("current node after up: %s, want %s", got, dir)
	}
	if got, err := nodestate.SelectedDataDir(); err != nil || got != dir {
		t.Fatalf("node commands without -data-dir act on %s, %v; want %s", got, err, dir)
	}
	out.Reset()
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none"}, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if strings.Contains(out.String(), "agentiscale now reaches") || !strings.Contains(out.String(), "Node: "+dir+` (the current node, context "second")`) {
		t.Fatalf("plain up did not say it brought the current node up again, or switched again:\n%s", &out)
	}
}

// A current node whose directory no longer holds a node is not set up again
// by a plain up, and the commands that find no node there say how to switch
// back.
func TestGoneCurrentNode(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	gone := filepath.Join(filepath.Dir(def), "agentiscale-gone")
	if _, _, err := nodestate.UseNode(gone); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none"}, &out)
	if err == nil || !strings.Contains(err.Error(), `context "gone", has no node in`) || !strings.Contains(err.Error(), "agentiscale context use default") {
		t.Fatalf("up on a gone current node: %v\n%s", err, &out)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Fatalf("up made the gone node's directory again: %v", err)
	}
	if err := RunReset(context.Background(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "agentiscale context use default") {
		t.Fatalf("reset on a gone current node: %v", err)
	}
	out.Reset()
	if err := RunStatus(context.Background(), nil, &out); err != nil || !strings.Contains(out.String(), "agentiscale context use default") {
		t.Fatalf("status on a gone current node: %v\n%s", err, &out)
	}
	// Named explicitly, the directory is set up as asked.
	if err := checkCurrentNodeThere(machineServices, def); err != nil {
		t.Fatalf("the default node: %v", err)
	}
}

// up says when it cannot make its node current, and leaves the current
// node as it was.
func TestMakeCurrentFailure(t *testing.T) {
	withDefaultDataDir(t)
	if err := os.MkdirAll(filepath.Dir(nodestate.ClientFilePath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nodestate.ClientFilePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	makeCurrent(&out, "/srv/agentiscale-second", nil)
	if !strings.Contains(out.String(), "Could not make this node agentiscale's current node") || !strings.Contains(out.String(), "-data-dir /srv/agentiscale-second") {
		t.Fatalf("makeCurrent on an unreadable file:\n%s", &out)
	}
	if b, _ := os.ReadFile(nodestate.ClientFilePath()); string(b) != "{" {
		t.Fatalf("makeCurrent wrote over the file: %q", b)
	}
}

// up switches from the current node it decided from, and keeps a switch
// made while its node started.
func TestMakeCurrentKeepsASwitchMadeMeanwhile(t *testing.T) {
	withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	t.Setenv(nodestate.ContextEnv, "")
	if _, err := nodestate.AddNode("/srv/agentiscale-third"); err != nil {
		t.Fatal(err)
	}
	c, err := chooseCurrent(machineServices, nil, "/srv/agentiscale-second", true, true, false)
	if err != nil || !c.use || c.from == nil || *c.from != nodestate.DefaultContext {
		t.Fatalf("choice: %+v, %v", c, err)
	}
	// Meanwhile: agentiscale context use third.
	if _, err := nodestate.UseContext("third"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	applyCurrent(&out, "/srv/agentiscale-second", c)
	if !strings.Contains(out.String(), `The current node changed to "third"`) || !strings.Contains(out.String(), "agentiscale context use second") {
		t.Fatalf("up did not say it kept the switch:\n%s", &out)
	}
	if cs, err := nodestate.LoadClientSettings(); err != nil || cs.CurrentName() != "third" {
		t.Fatalf("current after up: %q, %v", cs.CurrentName(), err)
	} else if _, ok := cs.Context("second"); !ok {
		t.Fatal("up did not add its node's context")
	}

	// Unchanged meanwhile, it switches.
	c, _ = chooseCurrent(machineServices, nil, "/srv/agentiscale-second", true, true, false)
	out.Reset()
	applyCurrent(&out, "/srv/agentiscale-second", c)
	if cs, _ := nodestate.LoadClientSettings(); cs.CurrentName() != "second" || !strings.Contains(out.String(), "agentiscale now reaches this node") {
		t.Fatalf("current %q after up:\n%s", cs.CurrentName(), &out)
	}
}

// up takes the agent apps away from a working current node only when told
// to: by -use, or by a yes in a terminal.
func TestChooseCurrent(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	second := filepath.Join(filepath.Dir(def), "agentiscale-second")
	if c, err := chooseCurrent(machineServices, nil, second, false, false, false); err != nil || !c.use {
		t.Fatalf("with no usable current node: %t, %v", c.use, err)
	}
	working := filepath.Join(filepath.Dir(def), "agentiscale-working")
	if err := os.MkdirAll(working, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, working, settings{})
	if _, _, err := nodestate.UseNode(working); err != nil {
		t.Fatal(err)
	}
	answer := func(line string) *wizard {
		return &wizard{in: bufio.NewReader(strings.NewReader(line)), out: io.Discard}
	}
	for _, tc := range []struct {
		name    string
		ask     *wizard
		dir     string
		given   bool
		use     bool
		newNode bool
		want    bool
	}{
		{"already current", nil, working, true, false, false, true},
		{"-use", nil, second, true, true, false, true},
		{"-use=false", answer("y\n"), second, true, false, true, false},
		{"nobody to ask", nil, second, false, false, true, false},
		{"yes", answer("y\n"), second, false, false, false, true},
		{"no", answer("n\n"), second, false, false, true, false},
		{"default for a new node", answer("\n"), second, false, false, true, true},
		{"default for a node set up before", answer("\n"), second, false, false, false, false},
	} {
		if c, err := chooseCurrent(machineServices, tc.ask, tc.dir, tc.given, tc.use, tc.newNode); err != nil || c.use != tc.want {
			t.Errorf("%s: %t, %v; want %t", tc.name, c.use, err, tc.want)
		}
	}
}

// With a working current node, up -y on another node leaves it current and
// says how to switch; -use switches.
func TestUpKeepsAWorkingCurrentNode(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	working := filepath.Join(filepath.Dir(def), "agentiscale-working")
	if err := os.MkdirAll(working, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, working, settings{})
	if _, _, err := nodestate.UseNode(working); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(filepath.Dir(def), "agentiscale-bot")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, MeshURL: mesh.srv.URL})
	var out bytes.Buffer
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none", "-data-dir", dir}, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if got, _ := nodestate.CurrentDataDir(); got != working {
		t.Fatalf("up -y switched the current node to %s", got)
	}
	if !strings.Contains(out.String(), "run 'agentiscale context use bot'") {
		t.Fatalf("up -y does not say how to switch:\n%s", &out)
	}
	out.Reset()
	if err := RunUp(context.Background(), []string{"-y", "-use", "-foreground", "-clients", "none", "-data-dir", dir}, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if got, _ := nodestate.CurrentDataDir(); got != dir {
		t.Fatalf("up -use left the current node at %s\n%s", got, &out)
	}
}
