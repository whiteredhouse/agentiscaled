package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRuntimesList(t *testing.T) {
	home := t.TempDir()
	bin := t.TempDir()
	codex := filepath.Join(bin, "codex")
	if err := os.WriteFile(codex, []byte("#!/bin/sh\n: > \"$HOME/codex-ran\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GROK_HOME", "")
	t.Setenv("AGENTISCALED_TEST_MAIN", "1")
	// Claude Code and Codex take channel events where the node holds
	// them at os: on Linux and macOS.
	channels := "-"
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		channels = "github, slack, webhook"
	}
	for _, tc := range []struct {
		name, codexHome, claudeHome, wantCodex, wantClaude string
	}{
		{"defaults", "", "", "~/.codex", "~/.claude"},
		{"overrides", filepath.Join(home, "codex config"), filepath.Join(home, "claude config"), "~/codex config", "~/claude config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", tc.codexHome)
			t.Setenv("CLAUDE_CONFIG_DIR", tc.claudeHome)
			out, err := exec.Command(os.Args[0], "runtime", "list").CombinedOutput()
			if err != nil {
				t.Fatalf("runtime list: %v\n%s", err, out)
			}
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if len(lines) != 7 || strings.Join(strings.Fields(lines[0]), " ") != "RUNTIME COMMAND EXECUTABLE CONFIG DIR CHANNELS" {
				t.Fatalf("unexpected table:\n%s", out)
			}
			if got := strings.Join(strings.Fields(lines[1]), " "); got != "acp - set with -command - -" {
				t.Errorf("ACP row: %s", lines[1])
			}
			if got := strings.Join(strings.Fields(lines[2]), " "); got != "agy agy not found on PATH ~/.gemini/antigravity-cli -" {
				t.Errorf("agy row: %s", lines[2])
			}
			if got := strings.Join(strings.Fields(lines[3]), " "); got != "claude claude not found on PATH "+tc.wantClaude+" "+channels {
				t.Errorf("Claude row: %s", lines[3])
			}
			if got := strings.Join(strings.Fields(lines[4]), " "); got != "codex codex "+codex+" "+tc.wantCodex+" "+channels {
				t.Errorf("Codex row: %s", lines[4])
			}
			if got := strings.Join(strings.Fields(lines[5]), " "); got != "grok grok not found on PATH ~/.grok -" {
				t.Errorf("Grok row: %s", lines[5])
			}
			if got := strings.Join(strings.Fields(lines[6]), " "); got != "opencode opencode not found on PATH ~/.config/opencode -" {
				t.Errorf("OpenCode row: %s", lines[6])
			}
		})
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("listing should leave the home directory empty, got %v (%v)", entries, err)
	}
}
