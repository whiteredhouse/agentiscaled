package node

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The rules for which configuration of the owner's runtime an agent runs
// with, the table in docs/connect-agents.md ("Which configuration an agent
// runs with"), each of its rows in one case or more. For each, the command that
// would save the agent (agent add, agent set, up: checkSavedAgent) and the
// node that starts it (newAgents) must use the same CODEX_HOME: both accept
// the agent when only that one is signed in, and both refuse it when every
// other one is signed in and that one is not.
func TestAgentConfigRules(t *testing.T) {
	_, command := agentSetNode(t)
	prev := loginShellTimeout
	loginShellTimeout = time.Millisecond
	t.Cleanup(func() { loginShellTimeout = prev })
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	homes := map[string]string{
		"default": filepath.Join(os.Getenv("HOME"), ".codex"),
		"saved":   filepath.Join(root, "saved"),
		"pinned":  filepath.Join(root, "pinned"),
		"shell":   filepath.Join(root, "shell"),
	}
	for _, tc := range []struct {
		row string
		// saved and pinned: the agent was saved with CODEX_HOME "saved";
		// the node's agent.env sets it to "pinned". run: the agent is a
		// foreground node's -agent, from a shell with CODEX_HOME "shell"
		// (every case runs from that shell). private: -owner-config=false.
		saved, pinned, run, private bool
		want                        string // a key of homes, or "profile"
	}{
		{row: "1 saved without CODEX_HOME", want: "default"},
		{row: "2 saved with CODEX_HOME", saved: true, want: "saved"},
		{row: "3 agent.env pins it over the saved one", saved: true, pinned: true, want: "pinned"},
		{row: "4 agent.env pins it over the default", pinned: true, want: "pinned"},
		{row: "5 run -agent takes its shell's", run: true, want: "shell"},
		{row: "6 agent.env pins it over the shell's", run: true, pinned: true, want: "pinned"},
		{row: "7 -owner-config=false uses its private profile", saved: true, pinned: true, private: true, want: "profile"},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Setenv("CODEX_HOME", homes["shell"])
			data := t.TempDir()
			a := agentConfig{Runtime: "codex", Name: "helper", ID: "helper", Dir: t.TempDir(), Command: command}
			if tc.run {
				fs := flag.NewFlagSet("run", flag.ContinueOnError)
				agent := agentFlags(fs)
				if err := fs.Parse([]string{"-agent", "codex", "-agent-name", "helper", "-agent-dir", a.Dir, "-agent-command", command}); err != nil {
					t.Fatal(err)
				}
				a = *parsedAgent(t, agent)
			}
			if tc.saved {
				a.Env = []string{"CODEX_HOME=" + homes["saved"]}
			}
			if tc.private {
				// Its private profile, at none: the tests have no sandbox.
				a.setPolicy(agentPolicy{OwnerConfig: false, DirInstructions: true, DirSkills: true})
				a.Isolation = isolationNone
			}
			if tc.pinned {
				write(t, filepath.Join(data, agentEnvFile), "CODEX_HOME="+homes["pinned"]+"\n")
				if err := os.Chmod(filepath.Join(data, agentEnvFile), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			all := map[string]string{"profile": agentProfileDir(data, a.stateKey())}
			for k, v := range homes {
				all[k] = v
			}
			sign := func(signed func(name string) bool) {
				for name, dir := range all {
					_ = os.Remove(filepath.Join(dir, "auth.json"))
					if signed(name) {
						write(t, filepath.Join(dir, "auth.json"), "{}")
					}
				}
			}
			outcome := func() (checked, started error, home string) {
				t.Helper()
				t.Setenv("CODEX_HOME", homes["shell"])
				if !tc.run { // run -agent saves nothing, so nothing checks it first
					c := a
					checked = checkSavedAgent(context.Background(), &c, data, true)
				}
				c := &config{dataDir: data, agents: []agentConfig{a}}
				agents, err := newAgents(context.Background(), c, testEgress(t))
				if err == nil {
					// One that can't start starts unavailable, with why.
					if u, ok := agents[0].svc.rt.(unavailableRuntime); ok {
						err = u.why
					} else {
						home = agents[0].svc.rt.(*codexRuntime).home
					}
				}
				return checked, err, home
			}

			sign(func(name string) bool { return name == tc.want })
			checked, started, home := outcome()
			if checked != nil || started != nil {
				t.Fatalf("only %s signed in: checked %v, started %v", tc.want, checked, started)
			}
			if home != all[tc.want] {
				t.Errorf("started with %s, want %s", home, all[tc.want])
			}

			sign(func(name string) bool { return name != tc.want })
			checked, started, _ = outcome()
			if !tc.run && (checked == nil || !strings.Contains(checked.Error(), "not signed in")) {
				t.Errorf("all but %s signed in: checked %v", tc.want, checked)
			}
			if started == nil || !strings.Contains(started.Error(), "not signed in") {
				t.Errorf("all but %s signed in: started %v", tc.want, started)
			}
		})
	}
}

// agent add and agent set sign the runtime in where the node will run it
// (TestAgentConfigRules): this shell's configuration, under what agent.env
// pins.
func TestAgentSignInFollowsTheConfigRules(t *testing.T) {
	_, command := agentSetNode(t)
	root := t.TempDir()
	shell, pinned := filepath.Join(root, "shell"), filepath.Join(root, "pinned")
	t.Setenv("CODEX_HOME", shell)
	var signedInTo []string
	prev := runAttached
	runAttached = func(ctx context.Context, cmd *exec.Cmd) error {
		env := cmd.Env
		if env == nil {
			env = os.Environ()
		}
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
				signedInTo = append(signedInTo, v)
			}
		}
		return nil
	}
	t.Cleanup(func() { runAttached = prev })
	for _, pin := range []bool{false, true} {
		data := t.TempDir()
		want := shell
		if pin {
			want = pinned
			write(t, filepath.Join(data, agentEnvFile), "CODEX_HOME="+pinned+"\n")
			if err := os.Chmod(filepath.Join(data, agentEnvFile), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		signedInTo = nil
		w := &wizard{out: io.Discard}
		o := &agentOffer{runtime: "codex", name: "helper", id: "helper", command: command, agentDir: t.TempDir(), dataDir: data, policy: agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}}
		if err := w.prepareAgent(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		if len(signedInTo) != 1 || signedInTo[0] != want {
			t.Errorf("agent.env pinned %v: signed in to %v, want %s", pin, signedInTo, want)
		}
		if os.Getenv("CODEX_HOME") != shell {
			t.Errorf("the shell's CODEX_HOME became %s", os.Getenv("CODEX_HOME"))
		}
	}
}

// Only agents that run with the owner's configuration take agent.env, so
// only a node with one reads it: there an agent.env others can read stops
// the node from starting, and the commands refuse a change for any of its
// agents too; on a node of private-profile agents alone it is ignored by
// both, as by the sign-in of agent add.
func TestAgentEnvMattersOnlyForOwnerConfigAgents(t *testing.T) {
	def, command := agentSetNode(t)
	private := agentConfig{Runtime: "codex", Name: "private", ID: "private", Dir: t.TempDir(), Command: command, Isolation: isolationNone}
	private.setPolicy(agentPolicy{DirInstructions: true, DirSkills: true})
	write(t, filepath.Join(agentProfileDir(def, "private"), "auth.json"), "{}")
	owner := agentConfig{Runtime: "codex", Name: "owner", ID: "owner", Dir: t.TempDir(), Command: command, Env: []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}}
	write(t, filepath.Join(def, agentEnvFile), "GITHUB_TOKEN=x\n")
	if err := os.Chmod(filepath.Join(def, agentEnvFile), 0o644); err != nil {
		t.Fatal(err)
	}
	prev := loginShellTimeout
	loginShellTimeout = time.Millisecond
	t.Cleanup(func() { loginShellTimeout = prev })

	s, _ := loadSettings(def)
	s.Agents = []agentConfig{private}
	writeSettings(t, def, s)
	if _, err := newAgents(context.Background(), &config{dataDir: def, agents: s.Agents}, testEgress(t)); err != nil {
		t.Fatalf("a node of private agents with an agent.env others can read: %v", err)
	}
	if err := RunAgent(context.Background(), []string{"set", "-data-dir", def, "private", "-description", "Private."}, io.Discard); err != nil {
		t.Fatalf("set on a node of private agents: %v", err)
	}
	w := &wizard{out: io.Discard}
	o := &agentOffer{runtime: "codex", name: "second", id: "private", command: command, agentDir: t.TempDir(), dataDir: def, policy: agentPolicy{DirInstructions: true, DirSkills: true}, isolation: isolationNone}
	if err := w.prepareAgent(context.Background(), o); err != nil {
		t.Fatalf("the sign-in of a private agent: %v", err)
	}

	s, _ = loadSettings(def)
	s.Agents = append(s.Agents, owner)
	writeSettings(t, def, s)
	if _, err := newAgents(context.Background(), &config{dataDir: def, agents: s.Agents}, testEgress(t)); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("a node with an owner-config agent: %v", err)
	}
	if err := RunAgent(context.Background(), []string{"set", "-data-dir", def, "private", "-description", "Again."}, io.Discard); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("set on a node the agent.env stops: %v", err)
	}
}

// An agent's configuration of its runtime reaches the runtime as it is
// made, never through the node's environment, so agents with different
// ones may be made at the same time, as a node that reloads one agent
// while it runs the others would.
func TestAgentRuntimesAreMadeApart(t *testing.T) {
	_, command := agentSetNode(t)
	data := t.TempDir()
	nodeHome := os.Getenv("CODEX_HOME")
	homes := []string{filepath.Join(t.TempDir(), "one"), filepath.Join(t.TempDir(), "two")}
	for _, h := range homes {
		write(t, filepath.Join(h, "auth.json"), "{}")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := range 40 {
		home := homes[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := agentConfig{Runtime: "codex", Name: "helper", Dir: t.TempDir(), Command: command, Env: []string{"CODEX_HOME=" + home}}
			svc, err := newAgent(context.Background(), &a, data, nil, testEgress(t))
			if err != nil {
				errs <- err
				return
			}
			r := svc.rt.(*codexRuntime)
			if r.home != home || codexHomeOfRun(r) != home {
				errs <- fmt.Errorf("an agent of %s: home %s, runs with %s", home, r.home, codexHomeOfRun(r))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if os.Getenv("CODEX_HOME") != nodeHome {
		t.Errorf("the node's CODEX_HOME became %s", os.Getenv("CODEX_HOME"))
	}
}

// A runtime checks its CLI (--version, --help) with the agent's
// configuration, as it runs and signs it in: a -command that wraps the CLI
// may read it.
func TestRuntimeProbesTakeTheAgentsConfig(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "agent-home")
	write(t, filepath.Join(home, "auth.json"), "{}")
	t.Setenv("CODEX_HOME", filepath.Join(root, "node-home"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "node-claude"))
	codex := filepath.Join(root, "codex")
	write(t, codex, "#!/bin/sh\n[ \"$CODEX_HOME\" = "+shellQuote(home)+" ] || { echo wrong CODEX_HOME >&2; exit 1; }\necho codex-test\n")
	claude := filepath.Join(root, "claude")
	write(t, claude, "#!/bin/sh\n[ \"$CLAUDE_CONFIG_DIR\" = "+shellQuote(home)+" ] || { echo wrong CLAUDE_CONFIG_DIR >&2; exit 1; }\ncase \"$1\" in --version) echo 9.9.9;; --help) echo --restricted --permission-prompts;; auth) echo '{\"loggedIn\": true}';; esac\n")
	for _, p := range []string{codex, claude} {
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	owner := agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}
	if _, err := newCodexRuntime(codex, t.TempDir(), atNone(owner), ownerSettings{"CODEX_HOME": home}); err != nil {
		t.Errorf("codex: %v", err)
	}
	if _, err := newClaudeRuntime(claude, t.TempDir(), atNone(owner), ownerSettings{"CLAUDE_CONFIG_DIR": home}); err != nil {
		t.Errorf("claude: %v", err)
	}
}
