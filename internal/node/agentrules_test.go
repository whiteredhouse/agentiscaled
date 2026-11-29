package node

import (
	"context"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
				a = *agent()
			}
			if tc.saved {
				a.Env = []string{"CODEX_HOME=" + homes["saved"]}
			}
			if tc.private {
				a.setPolicy(agentPolicy{OwnerConfig: false, DirInstructions: true, DirSkills: true})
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
				agents, err := newAgents(context.Background(), c)
				if err == nil {
					home = agents[0].svc.rt.(*codexRuntime).home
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
