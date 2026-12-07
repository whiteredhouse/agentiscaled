package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/google/uuid"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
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

// Ctrl-C during the wizard of a node that joined first saves nothing and
// fails; the node stays joined for the next `up`.
func TestUpCancelledAfterJoiningSavesNothing(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	enrollNew = func(_ context.Context, c config) (string, error) {
		seedNode(t, c.dataDir, "https://"+uuid.NewString()+".mesh.test", key)
		cancel() // the owner presses Ctrl-C once the node has joined
		return uuid.NewString(), nil
	}
	t.Cleanup(func() { enrollNew = enrollOnly })
	dir := withDefaultDataDir(t)
	idp := newFakeIdP(t, "")
	upWizardInput(t, "n\n")
	err := RunUp(ctx, []string{"-foreground", "-clients", "none", "-skill=false", "-control", "https://control.test", "-auth-issuer", idp.srv.URL, "-auth-client-id", "CLIENT"}, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("up after Ctrl-C: %v", err)
	}
	if _, err := loadSettings(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("settings saved after Ctrl-C: %v", err)
	}
	if !hasIdentity(dir) {
		t.Fatal("node did not stay joined")
	}
}

// A node running now holds its store; `up` must not wait for its lock to
// learn that it has joined.
func TestHasIdentityDoesNotWaitForARunningNode(t *testing.T) {
	dir := shortTempDir(t)
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	seedNode(t, dir, "https://"+uuid.NewString()+".mesh.test", key)
	store, err := meshnode.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	check := func(when string) {
		t.Helper()
		start := time.Now()
		if !hasIdentity(dir) {
			t.Fatalf("%s: running node counted as not joined", when)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("%s: waited %v for the running node's store", when, d)
		}
	}
	// Starting: the store is locked, with no socket or settings yet.
	check("starting")
	write(t, filepath.Join(dir, nodeclient.MeshSocketName), "")
	check("ready")
}
