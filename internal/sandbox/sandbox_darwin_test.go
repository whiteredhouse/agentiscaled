package sandbox

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func helper([]string) { os.Exit(2) }

// TestSeatbeltDoesNotNest records that a CLI's own Seatbelt cannot start
// inside the node's: any second profile fails, so on macOS each run has
// exactly one layer.
func TestSeatbeltDoesNotNest(t *testing.T) {
	f := setup(t)
	out, code := sh(t, f.p, `/usr/bin/sandbox-exec -p '(version 1)(allow default)' /usr/bin/true; echo "rc=$?"`)
	t.Logf("nested sandbox-exec: %d %s", code, strings.TrimSpace(out))
	if !strings.Contains(out, "rc=71") {
		t.Errorf("want rc=71, got %q", out)
	}
	if _, err := (&Policy{Nested: true}).Prepare(); err == nil {
		t.Error("Nested accepted on macOS")
	}
}

func TestProfileIsDenyDefault(t *testing.T) {
	p := &Policy{Write: []string{"/tmp/x"}, ProtectNames: []string{".git/config"}}
	prof := p.profile([]int{1234})
	for _, want := range []string{"(deny default)", `(remote ip "localhost:1234")`, `\.git$"`, `\.git/config(/.*)?$"`} {
		if !strings.Contains(prof, want) {
			t.Errorf("profile lacks %s:\n%s", want, prof)
		}
	}
}

// TestKeychainUnreachable: a run reaches no item of the user's keychains,
// though the profile lets TLS reach the security services. Claude Code
// keeps its sign-in in the login keychain, and so does other software.
func TestKeychainUnreachable(t *testing.T) {
	need(t)
	const service = "agentiscale-sandbox-test"
	add := exec.Command("/usr/bin/security", "add-generic-password", "-U", "-s", service, "-a", "test", "-w", "keychain secret", "-A")
	if out, err := add.CombinedOutput(); err != nil {
		t.Skipf("no keychain to write to here: %v %s", err, out)
	}
	t.Cleanup(func() { exec.Command("/usr/bin/security", "delete-generic-password", "-s", service).Run() })
	if out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", service, "-w").Output(); err != nil || !strings.Contains(string(out), "keychain secret") {
		t.Skipf("the item can't be read outside the sandbox either: %v", err)
	}
	f := setup(t)
	out, _ := sh(t, f.p, `/usr/bin/security find-generic-password -s `+service+` -w 2>&1; echo "rc=$?"; /usr/bin/security list-keychains 2>&1`)
	t.Logf("in the sandbox:\n%s", out)
	if strings.Contains(out, "keychain secret") {
		t.Error("the run read a keychain item")
	}
}
