package sandbox

import (
	"os"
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
