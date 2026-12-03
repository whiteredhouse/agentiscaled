package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// upNewNode runs `up` in a terminal for a node that has not joined, with an
// agent CLI to offer and polls the sign-in answers with.
func upNewNode(t *testing.T, polls ...string) (dir string, out *bytes.Buffer, err error) {
	t.Helper()
	dir = withDefaultDataDir(t)
	bin := t.TempDir()
	write(t, filepath.Join(bin, "codex"), "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(filepath.Join(bin, "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	idp := newFakeIdP(t, polls...)
	upWizardInput(t, "n\n")
	out = &bytes.Buffer{}
	err = RunUp(context.Background(), []string{"-foreground", "-clients", "none", "-skill=false", "-control", "https://control.test", "-auth-issuer", idp.srv.URL, "-auth-client-id", "CLIENT"}, out)
	return dir, out, err
}

// A new node signs in before the wizard asks anything, so a failed sign-in
// costs the owner no answers.
func TestUpSignsInBeforeTheWizard(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		_, out, err := upNewNode(t, "access_denied")
		if err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("up with a cancelled sign-in: %v", err)
		}
		if strings.Contains(out.String(), "Offer an agent") {
			t.Fatalf("wizard asked before the sign-in:\n%s", out)
		}
	})
	t.Run("joined", func(t *testing.T) {
		_, key, _ := ed25519.GenerateKey(rand.Reader)
		network := uuid.NewString()
		var before string
		enrollNew = func(_ context.Context, c config) (string, error) {
			if c.signInToken != "ACCESS" {
				t.Errorf("enrolled without the sign-in: %q", c.signInToken)
			}
			before = c.dataDir
			seedNode(t, c.dataDir, "https://"+network+".mesh.test", key)
			return network, nil
		}
		t.Cleanup(func() { enrollNew = enrollOnly })
		dir, out, err := upNewNode(t, "")
		if err != nil {
			t.Fatal(err)
		}
		if before != dir {
			t.Fatalf("enrolled %q, want %q", before, dir)
		}
		joinedAt := strings.Index(out.String(), "in network "+network)
		askedAt := strings.Index(out.String(), "Offer an agent")
		if joinedAt < 0 || askedAt < 0 || joinedAt > askedAt {
			t.Fatalf("want the join before the wizard:\n%s", out)
		}
		if s, err := loadSettings(dir); err != nil || s.NetworkID != network {
			t.Fatalf("settings: %+v, %v", s, err)
		}
		if n := strings.Count(out.String(), "in network "); n != 1 {
			t.Fatalf("join reported %d times:\n%s", n, out)
		}
	})
}
