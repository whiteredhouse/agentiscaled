package node

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/whiteredhouse/agentiscaled/agentrules"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// ownVMAgent is an agent that exec -own-vm can run, as edit changes it.
func ownVMAgent(edit func(*agentConfig)) agentConfig {
	a := agentConfig{Name: "helper", UID: "uid-1", Runtime: "claude", OwnConfig: true, NoNetwork: true, Isolation: isolationVM, ownVM: true}
	if edit != nil {
		edit(&a)
	}
	return a
}

// TestOwnVMRefusal: the node runs an agent at vm only on a machine it was
// told is the agent's own, and there only an agent whose runtime's own
// settings hold its runs read-only (RT-LVL-9). Every agent it refuses the
// level takes no channel's events either.
func TestOwnVMRefusal(t *testing.T) {
	system := levelSystem
	t.Cleanup(func() { levelSystem = system })
	levelSystem = "linux"
	if err := isolationRefusal(ownVMAgent(nil)); err != nil {
		t.Errorf("claude on its own machine: %v", err)
	}
	if got := triggersOf(ownVMAgent(nil)); !slices.Equal(got, []string{triggerGitHub, triggerSlack, triggerWebhook}) {
		t.Errorf("claude on its own machine takes %q", got)
	}
	if err := isolationRefusal(ownVMAgent(func(a *agentConfig) { a.ownVM = false })); err == nil || !strings.Contains(err.Error(), "vm yet") {
		t.Errorf("vm without -own-vm: %v", err)
	}
	for what, c := range map[string]struct {
		edit func(*agentConfig)
		want string
	}{
		"the owner's configuration": {func(a *agentConfig) { a.OwnConfig = false }, "own configuration"},
		"ACP":                       {func(a *agentConfig) { a.ACP = true }, "ACP"},
		"codex":                     {func(a *agentConfig) { a.Runtime = "codex" }, "can't run codex"},
		"agy":                       {func(a *agentConfig) { a.Runtime = "agy" }, "can't run agy"},
		"opencode":                  {func(a *agentConfig) { a.Runtime = "opencode" }, "can't run opencode"},
		"grok":                      {func(a *agentConfig) { a.Runtime = "grok" }, "can't run grok"},
	} {
		a := ownVMAgent(c.edit)
		if err := isolationRefusal(a); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want it to say %q", what, err, c.want)
		}
		if got := triggersOf(a); got != nil {
			t.Errorf("%s: takes %q", what, got)
		}
	}
	levelSystem = "darwin"
	if err := isolationRefusal(ownVMAgent(nil)); err == nil || !strings.Contains(err.Error(), "on darwin") {
		t.Errorf("claude on its own machine on macOS: %v", err)
	}
}

// TestOwnVMRulesReadTheSavedSettings: a program that checks an agent's saved
// settings with agentrules gets the node's own answer.
func TestOwnVMRulesReadTheSavedSettings(t *testing.T) {
	system := levelSystem
	t.Cleanup(func() { levelSystem = system })
	levelSystem = "linux"
	for _, rt := range slices.Sorted(maps.Keys(runtimes)) {
		for _, acp := range []bool{false, true} {
			for _, own := range []bool{false, true} {
				a := agentConfig{Name: "helper", UID: "uid-1", Runtime: rt, ACP: acp, OwnConfig: own}
				saved, err := json.Marshal(a)
				if err != nil {
					t.Fatal(err)
				}
				var read agentrules.OwnVMAgent
				if err := json.Unmarshal(saved, &read); err != nil {
					t.Fatal(err)
				}
				a.Isolation, a.ownVM = isolationVM, true
				node, rules := isolationRefusal(a), agentrules.CheckOwnVM("linux", read)
				if (node == nil) != (rules == nil) {
					t.Errorf("%s: the node says %v, agentrules %v", saved, node, rules)
				}
			}
		}
	}
}

// ownVMFixture is a data directory whose agent is a Claude Code one, saved
// as edit changes it, signed in with its token as at os.
// onAuth is shell that the CLI also runs when asked whether it is signed in.
func ownVMFixture(t *testing.T, onAuth string, edit func(*agentConfig)) (dataDir, record string) {
	t.Helper()
	command, record := writeFakeCLI(t, fakeDir(t), fakeCLI{name: "claude", version: "9.9.9 (Claude Code)", promptFromStdin: true,
		// Signed in only with the agent's token or a gateway's key, as its
		// CLI would be.
		commands: `--help) echo --restricted --permission-prompts; exit 0;;
auth) ` + onAuth + `
test "$CLAUDE_CODE_OAUTH_TOKEN$ANTHROPIC_AUTH_TOKEN" = sk-ant-oat01-agent -o "$CLAUDE_CODE_OAUTH_TOKEN$ANTHROPIC_AUTH_TOKEN" = gateway-key && echo '{"loggedIn":true}' || echo '{"loggedIn":false}'; exit 0;;`},
		fakeOutput{Out: claudeTurn("looks good", false)})
	var a agentConfig
	dataDir, _ = execFixtureAs(t, func(saved *agentConfig) {
		saved.Runtime, saved.Command, saved.Isolation = "claude", command, ""
		if edit != nil {
			edit(saved)
		}
		a = *saved
	})
	if err := writeToken(agentProfileDir(dataDir, a.stateKey()), isolationManifests["claude"].token, "sk-ant-oat01-agent"); err != nil {
		t.Fatal(err)
	}
	return dataDir, record
}

// runOwnVMEvent runs the executor c describes until its agent has answered
// one event.
func runOwnVMEvent(t *testing.T, c execConfig) {
	t.Helper()
	f := newFarEnd(t, "helper")
	pub, err := crypto.UnmarshalEd25519PublicKey(f.key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := peer.IDFromPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	f.info.PeerID, f.info.NetworkID = pid.String(), testNetwork
	inbox := newFakeInbox(t, pub)
	ev := webhookEvent(1, "deploy.finished")
	ev.Agent = "uid-1"
	inbox.events = []inboxEvent{ev}
	inbox.webhookBodies = map[int64][]byte{1: []byte(`{"env":"prod"}`)}
	inbox.leaseAgent = "uid-1" // exec acts for its agent alone
	f.info.ControlURL = inbox.srv.URL
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, c, f)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		inbox.mu.Lock()
		acked, retried, deferred, ended := len(inbox.acked), len(inbox.retried), len(inbox.deferred), len(inbox.ended)
		inbox.mu.Unlock()
		if retried+deferred+ended > 0 {
			t.Fatalf("the event did not run: retried %d, deferred %d, ended %d", retried, deferred, ended)
		}
		if acked > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the event was never handled")
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("exec = %v", err)
	}
	// Its result went to its run, signed through the link.
	inbox.mu.Lock()
	result, resultAgent := inbox.webhookResults[1], inbox.resultAgents[1]
	inbox.mu.Unlock()
	if result != "looks good" || resultAgent != "uid-1" {
		t.Errorf("result kept %q for %q", result, resultAgent)
	}
}

// On a machine of the agent's own, an executor runs an event end to end: it
// pulls it for its agent, runs the agent's CLI outside any sandbox, with
// its own settings and sign-in token, hands in its result and says that
// the event ended. The
// agent is saved at its default level, os, which this machine can't hold.
func TestExecOwnVMRunsAnEvent(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "owner-key")
	dataDir, record := ownVMFixture(t, "", nil)
	runOwnVMEvent(t, execConfig{dataDir: dataDir, idleExit: time.Hour, ownVM: true})
	args := " " + strings.ReplaceAll(readRecord(t, record+".args"), "\n", " ")
	for _, want := range []string{" --restricted ", " --strict-mcp-config ", " --tools Read,Grep,Glob ", " --permission-mode dontAsk "} {
		if !strings.Contains(args, want) {
			t.Errorf("claude arguments %q lack %q", args, want)
		}
	}
	env := readRecord(t, record+".env")
	for _, want := range []string{"CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-agent\n", "DISABLE_AUTOUPDATER=1\n", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("the run lacks %q", want)
		}
	}
	// A check of the CLI gets what a run does, and nothing else.
	if check := readRecord(t, record+".version.env"); strings.Contains(check, "owner-key") || !strings.Contains(check, "DISABLE_AUTOUPDATER=1\n") {
		t.Errorf("the CLI was checked with\n%s", check)
	}
	if strings.Contains(env, "owner-key") {
		t.Error("the owner's credential reached the run")
	}
	// The level is this machine's, not the owner's choice.
	if s, err := loadSettings(dataDir); err != nil || len(s.Agents) != 1 || s.Agents[0].Isolation != "" {
		t.Errorf("saved after the run: %+v, %v", s.Agents, err)
	}
}

// With a model gateway the agent needs no sign-in: its runs and the checks
// of its CLI get the gateway's address and key and its CA, and neither the
// machine's proxy nor a sign-in token the agent has all the same.
func TestExecRunsThroughAModelGateway(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "owner-key")
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY"} {
		t.Setenv(k, "http://task:proxy-secret@proxy.test:3128")
	}
	for _, signedIn := range []bool{false, true} {
		dataDir, record := ownVMFixture(t, `env > "$rec.auth.env"`, nil)
		s, err := loadSettings(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if !signedIn {
			if err := os.Remove(tokenPath(agentProfileDir(dataDir, s.Agents[0].stateKey()), isolationManifests["claude"].token)); err != nil {
				t.Fatal(err)
			}
		}
		runOwnVMEvent(t, execConfig{dataDir: dataDir, idleExit: time.Hour, ownVM: true, gateway: &modelGateway{url: "https://gateway.test:8443/anthropic", key: "gateway-key", caPath: "/run/gateway-ca.pem"}})
		for _, what := range []string{".env", ".version.env", ".auth.env"} {
			env := readRecord(t, record+what)
			for _, want := range []string{"ANTHROPIC_BASE_URL=https://gateway.test:8443/anthropic\n", "ANTHROPIC_AUTH_TOKEN=gateway-key\n", "NODE_EXTRA_CA_CERTS=/run/gateway-ca.pem\n", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1\n"} {
				if !strings.Contains(env, want) {
					t.Errorf("%s lacks %q", what, want)
				}
			}
			for _, avoid := range []string{"proxy-secret", "owner-key", "sk-ant-oat01-agent"} {
				if strings.Contains(env, avoid) {
					t.Errorf("%s has %q", what, avoid)
				}
			}
		}
	}
}

// What is wrong with a gateway stops the executor before it reads, and so
// deletes, a credential.
func TestExecRefusesAWrongModelGateway(t *testing.T) {
	files := t.TempDir()
	f := newFarEnd(t, "helper")
	path := func(name string) string { return filepath.Join(files, name) }
	key := []string{"-model-gateway-key-path", path("key")}
	for what, c := range map[string]struct {
		args []string
		want string
	}{
		"without -own-vm": {append([]string{"-model-gateway", "https://g.test"}, key...), "needs -own-vm"},
		"without a key":   {[]string{"-own-vm", "-model-gateway", "https://g.test"}, "go together"},
		"only a key":      {append([]string{"-own-vm"}, key...), "go together"},
		"only a CA":       {[]string{"-own-vm", "-model-gateway-ca-path", path("ca.pem")}, "needs -model-gateway"},
	} {
		writeFiles(t, files, map[string]string{"token": f.token, "ca.pem": string(f.ca()), "key": "gateway-key"})
		args := append([]string{"-data-dir", t.TempDir(), "-link", f.srv.URL, "-link-token-path", path("token"), "-link-ca-path", path("ca.pem")}, c.args...)
		if err := RunExec(t.Context(), args); ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want it to say %q", what, err, c.want)
		}
		for _, kept := range []string{"token", "key"} {
			if _, err := os.Stat(path(kept)); err != nil {
				t.Errorf("%s: %v", what, err)
			}
		}
	}
	for _, url := range []string{"http://g.test", "https://", "https://user@g.test", "https://g.test?q=1", "g.test"} {
		if _, err := newModelGateway(url, ""); err == nil {
			t.Errorf("%s was taken", url)
		}
	}
	writeFiles(t, files, map[string]string{"no.pem": "no certificate"})
	for _, ca := range []string{path("no.pem"), path("none")} {
		if _, err := newModelGateway("https://g.test", ca); err == nil {
			t.Errorf("CA file %s was taken", ca)
		}
	}
	if g, err := newModelGateway("https://g.test:8443/anthropic/", path("ca.pem")); err != nil || g.url != "https://g.test:8443/anthropic" || g.caPath != path("ca.pem") {
		t.Errorf("gateway %+v, %v", g, err)
	}
}

// An agent -own-vm can't run is listed as unavailable, with why, and takes
// no channel's events; nothing of its CLI runs.
func TestExecOwnVMRefusesTheAgent(t *testing.T) {
	for what, edit := range map[string]func(*agentConfig){
		"the owner's configuration": func(a *agentConfig) { a.OwnConfig = false },
		"codex":                     func(a *agentConfig) { a.Runtime = "codex" },
	} {
		t.Run(what, func(t *testing.T) {
			dataDir, record := ownVMFixture(t, "touch \"$rec.ran\"", edit)
			f := newFarEnd(t, "helper")
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			run, stop := context.WithCancel(ctx)
			defer stop()
			done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour, ownVM: true}, f)
			var md map[string]any
			for ; md == nil; time.Sleep(20 * time.Millisecond) {
				if ctx.Err() != nil {
					t.Fatal("the agent was never listed")
				}
				f.mu.Lock()
				if len(f.services) > 0 {
					md, _ = f.services[0]["metadata"].(map[string]any)
				}
				f.mu.Unlock()
			}
			if why, _ := md[caller.UnavailableMetadataKey].(string); !strings.Contains(why, "-own-vm") || md[caller.TriggersMetadataKey] != nil {
				t.Errorf("listed with %v", md)
			}
			stop()
			if err := <-done; err != nil {
				t.Fatalf("exec = %v", err)
			}
			for _, ran := range []string{".ran", ".args"} {
				if _, err := os.Stat(record + ran); err == nil {
					t.Errorf("the agent's CLI ran (%s)", ran)
				}
			}
		})
	}
}

// The link's credential is gone from its file once the executor has read
// it, through a link too; one it can't delete, or too long, stops it. A pipe
// has nothing to delete.
func TestTakeSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	link := filepath.Join(dir, "link")
	for _, p := range []string{path, link} {
		if err := os.WriteFile(path, []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Symlink(path, link)
		if got, err := takeSecret(p); err != nil || got != "secret" {
			t.Fatalf("%s: %q, %v", p, got, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s: the file is still there: %v", p, err)
		}
	}
	if err := os.WriteFile(path, make([]byte, maxToken+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := takeSecret(path); err == nil {
		t.Error("a file too long for a credential was taken")
	}
	if _, err := takeSecret(filepath.Join(dir, "none")); err == nil {
		t.Error("no file, no error")
	}
	if os.Getuid() != 0 {
		locked := filepath.Join(dir, "locked")
		writeFiles(t, locked, map[string]string{"token": "secret"})
		if err := os.Chmod(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		if _, err := takeSecret(filepath.Join(locked, "token")); err == nil {
			t.Error("a file that stays was taken")
		}
	}
}

// What the agent's CLI starts runs as the executor's user on a machine of
// the agent's own, and finds the link's credential neither in its file nor
// in the executor's memory or environment (RT-LVL-9).
func TestExecHidesItsCredential(t *testing.T) {
	if goruntime.GOOS != "linux" {
		t.Skip("an executor runs no agent as its own user without a sandbox here")
	}
	if err := memoryStaysHidden(); err != nil {
		t.Skip(err)
	}
	for _, c := range []struct {
		what string
		open bool // the token's file is handed over open, as /dev/fd/3
	}{{"by its path", false}, {"as an open file", true}} {
		t.Run(c.what, func(t *testing.T) { testExecHidesItsCredential(t, c.open) })
	}
}

func testExecHidesItsCredential(t *testing.T, handOpen bool) {
	files := t.TempDir()
	tokenPath, caPath, seen := filepath.Join(files, "token"), filepath.Join(files, "ca.pem"), filepath.Join(files, "seen")
	dataDir, record := ownVMFixture(t, `{
cat `+shellQuote(tokenPath)+` && echo "read the token file"
(cat /proc/self/fd/3) && echo "read the open token file"
tr '\0' '\n' < /proc/$PPID/environ && echo "read the executor's environment"
(exec 3< /proc/$PPID/mem) && echo "opened the executor's memory"
tr '\0' '\n' < /proc/$$/environ > /dev/null && echo "read the CLI's environment"
grep PPid /proc/$$/status
} > `+shellQuote(seen)+` 2>&1`, nil)
	f := newFarEnd(t, "helper")
	// The agent's CLI is checked before the link opens; that is enough.
	f.refuse = 401
	writeFiles(t, files, map[string]string{"token": f.token, "ca.pem": string(f.ca())})
	path := tokenPath
	var handed []*os.File
	if handOpen {
		token, err := os.Open(tokenPath)
		if err != nil {
			t.Fatal(err)
		}
		defer token.Close()
		path, handed = "/dev/fd/3", []*os.File{token}
	}
	cmd := execProcess(t, dataDir, f.srv.URL, path, caPath)
	cmd.Env = append(cmd.Env, "START_SECRET=in-the-environment")
	cmd.ExtraFiles = handed
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != ExecExitRefused {
		t.Fatalf("exec exited %d:\n%s", code, out)
	}
	got := readRecord(t, seen)
	if !strings.Contains(got, "PPid:\t"+strconv.Itoa(cmd.Process.Pid)+"\n") || !strings.Contains(got, "read the CLI's environment") {
		t.Fatalf("the CLI did not look at the executor (%d):\n%s", cmd.Process.Pid, got)
	}
	for _, avoid := range []string{f.token, "in-the-environment", "read the token file", "read the open token file", "read the executor's environment", "opened the executor's memory"} {
		if strings.Contains(got, avoid) {
			t.Errorf("the agent's CLI saw %q:\n%s", avoid, got)
		}
	}
	// Nor is it given the environment by a check of its version.
	if check := readRecord(t, record+".version.env"); strings.Contains(check, "in-the-environment") {
		t.Errorf("the CLI was checked with the executor's environment:\n%s", check)
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Errorf("the token file is still there: %v", err)
	}
}

// execProcess is agentiscaled exec -own-vm as its own process.
func execProcess(t *testing.T, dataDir, link, tokenPath, caPath string) *exec.Cmd {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-data-dir", dataDir, "-link", link, "-link-token-path", tokenPath, "-link-ca-path", caPath, "-own-vm")
	cmd.Env = append(os.Environ(), "AGENTISCALED_TEST_EXEC=1")
	return cmd
}

// The rest of the link is checked before the credential is read, which
// deletes it: a wrong setting can be fixed and exec started again.
func TestExecKeepsTheCredentialOfAWrongLink(t *testing.T) {
	files := t.TempDir()
	tokenPath, caPath := filepath.Join(files, "token"), filepath.Join(files, "ca.pem")
	f := newFarEnd(t, "helper")
	for what, c := range map[string]struct{ url, ca string }{
		"the CA":  {f.srv.URL, "no certificate"},
		"the URL": {"http://plain", string(f.ca())},
	} {
		writeFiles(t, files, map[string]string{"token": f.token, "ca.pem": c.ca})
		cmd := execProcess(t, t.TempDir(), c.url, tokenPath, caPath)
		// Not -own-vm, which a test run as root would stop at.
		cmd.Args = slices.DeleteFunc(cmd.Args, func(a string) bool { return a == "-own-vm" })
		out, _ := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != ExecExitSetup || !strings.Contains(string(out), "-link") {
			t.Errorf("%s: exec exited %d:\n%s", what, code, out)
		}
		if _, err := os.Stat(tokenPath); err != nil {
			t.Errorf("%s: the token is gone: %v", what, err)
		}
	}
}
