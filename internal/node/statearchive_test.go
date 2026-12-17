package node

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	meshnode "github.com/google/agentmesh/export/node"
)

// writeFiles writes each file of files, by path under dir, with its text.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// filesUnder reads every regular file under dir, by slash path.
func filesUnder(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The archive keeps the agents' settings and state, profiles included, and
// nothing of the node's identity, sockets, token or logs; a restore
// replaces what the data directory had of them.
func TestStateArchiveKeepsOnlyTheAgentsState(t *testing.T) {
	src := shortTempDir(t)
	kept := map[string]string{
		settingsFile:                               `{"control":"https://control.test"}`,
		agentEnvFile:                               "LANG=C\n",
		"agents/reviewer/tasks-delivered.jsonl":    "{}\n",
		"agents/reviewer/profile/settings.json":    "{}",
		"agents/reviewer/profile/sessions/a.jsonl": "turn\n",
	}
	writeFiles(t, src, kept)
	writeFiles(t, src, map[string]string{
		meshnode.StoreFile: "key and credential",
		"api-token":        "secret",
		logFile:            "log",
		haltFile:           "{}",
	})
	if err := os.Symlink(filepath.Join(src, meshnode.StoreFile), filepath.Join(src, "agents", "reviewer", "profile", "key")); err != nil {
		t.Fatal(err)
	}
	sock, err := net.Listen("unix", filepath.Join(src, "agents", "reviewer", "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()

	var archive bytes.Buffer
	if err := writeStateArchive(&archive, stateDirs{data: src}); err != nil {
		t.Fatal(err)
	}
	dst := shortTempDir(t)
	writeFiles(t, dst, map[string]string{
		"agents/gone/profile/old": "a former start's",
		settingsFile:              "old",
		meshnode.StoreFile:        "this start's identity",
	})
	d := stateDirs{data: dst}
	if err := clearState(d); err != nil {
		t.Fatal(err)
	}
	if err := readStateArchive(&archive, d); err != nil {
		t.Fatal(err)
	}
	got := filesUnder(t, dst)
	want := map[string]string{meshnode.StoreFile: "this start's identity"}
	for k, v := range kept {
		want[k] = v
	}
	if len(got) != len(want) {
		t.Fatalf("restored %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("restored %s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

// An archive's entries go only where the archive keeps them: nothing
// outside the data directory and the profiles, none of the node's own
// files, no links.
func TestStateArchiveEntriesStayInPlace(t *testing.T) {
	d := stateDirs{data: "/data", profiles: "/home/agent/.agentiscale/profiles"}
	for name, want := range map[string]string{
		"data/agentiscaled.json":     "/data/agentiscaled.json",
		"data/agents/r/x":            "/data/agents/r/x",
		"data/agents/":               "/data/agents",
		"profiles/r/settings.json":   "/home/agent/.agentiscale/profiles/r/settings.json",
		"data/agent.db":              "",
		"data/api-token":             "",
		"data/../agent.db":           "",
		"data/agents/../../etc/x":    "",
		"../data/agents/x":           "",
		"/data/agents/x":             "",
		"profiles":                   "",
		"profiles/../../.ssh/keys":   "",
		"other/agents/x":             "",
		`data/agents\..\..\agent.db`: "",
	} {
		got, ok := d.target(name)
		if ok != (want != "") || got != want {
			t.Errorf("target(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
	if _, ok := (stateDirs{data: "/data"}).target("profiles/r/x"); ok {
		t.Error("profiles restored for agents that run as the node")
	}

	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	add := func(h *tar.Header, body string) {
		h.Size = int64(len(body))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "data/../escaped", Mode: 0o644}, "x")
	add(&tar.Header{Typeflag: tar.TypeSymlink, Name: "data/agents/link", Linkname: "/etc/passwd", Mode: 0o777}, "")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "data/agent.db", Mode: 0o600}, "planted")
	add(&tar.Header{Typeflag: tar.TypeReg, Name: "data/agents/r/ok", Mode: 0o600}, "ok")
	tw.Close()
	gz.Close()
	root := shortTempDir(t)
	data := filepath.Join(root, "data")
	if err := readStateArchive(&b, stateDirs{data: data}); err != nil {
		t.Fatal(err)
	}
	got := filesUnder(t, root)
	if len(got) != 1 || got["data/agents/r/ok"] != "ok" {
		t.Fatalf("restored %v", got)
	}
}

// A start reads its archive by the control service's link, with the
// headers it names, and checks it against the sum it was saved with; one
// it cannot read stops the start, which would otherwise save an empty
// state over it.
func TestRestoreStateByLink(t *testing.T) {
	src := shortTempDir(t)
	writeFiles(t, src, map[string]string{settingsFile: "{}", "agents/r/profile/x": "x"})
	var archive bytes.Buffer
	if err := writeStateArchive(&archive, stateDirs{data: src}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive.Bytes())
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Test-Key")
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive.Bytes())
	}))
	defer srv.Close()

	dst := shortTempDir(t)
	link := &stateLink{URL: srv.URL + "/state", Headers: map[string]string{"X-Test-Key": "k1"}, SHA256: hex.EncodeToString(sum[:])}
	if err := restoreState(context.Background(), link, stateDirs{data: dst}); err != nil {
		t.Fatal(err)
	}
	if gotHeader != "k1" || filesUnder(t, dst)["agents/r/profile/x"] != "x" {
		t.Fatalf("header %q, restored %v", gotHeader, filesUnder(t, dst))
	}
	bad := *link
	bad.SHA256 = strings.Repeat("0", 64)
	if err := restoreState(context.Background(), &bad, stateDirs{data: dst}); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("a changed archive restored: %v", err)
	}
	missing := stateLink{URL: srv.URL + "/missing"}
	if err := restoreState(context.Background(), &missing, stateDirs{data: dst}); err == nil {
		t.Fatal("a start went on without its archive")
	}
	// No archive yet: a first start begins from nothing.
	writeFiles(t, dst, map[string]string{settingsFile: "left over"})
	if err := restoreState(context.Background(), nil, stateDirs{data: dst}); err != nil {
		t.Fatal(err)
	}
	if got := filesUnder(t, dst); len(got) != 0 {
		t.Fatalf("a first start kept %v", got)
	}
}

// A save asks for a link with the archive's size and sum, then uploads it
// there with the headers the link names.
func TestSaveStateByLink(t *testing.T) {
	src := shortTempDir(t)
	writeFiles(t, src, map[string]string{settingsFile: "{}", "agents/r/profile/x": "x", meshnode.StoreFile: "key"})
	var body []byte
	var length int64
	var header string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "put only", http.StatusMethodNotAllowed)
			return
		}
		body, _ = io.ReadAll(r.Body)
		length, header = r.ContentLength, r.Header.Get("X-Test-Key")
	}))
	defer srv.Close()
	var askedSize int64
	var askedSum string
	err := saveState(context.Background(), stateDirs{data: src}, func(_ context.Context, size int64, sum string) (stateLink, error) {
		askedSize, askedSum = size, sum
		return stateLink{URL: srv.URL + "/state", Headers: map[string]string{"X-Test-Key": "k2"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if int64(len(body)) != askedSize || length != askedSize || hex.EncodeToString(sum[:]) != askedSum || header != "k2" {
		t.Fatalf("uploaded %d bytes (length %d, header %q), asked for %d with %s", len(body), length, header, askedSize, askedSum)
	}
	dst := shortTempDir(t)
	if err := readStateArchive(bytes.NewReader(body), stateDirs{data: dst}); err != nil {
		t.Fatal(err)
	}
	if got := filesUnder(t, dst); len(got) != 2 || got["agents/r/profile/x"] != "x" {
		t.Fatalf("saved %v", got)
	}
	// The archive is written in the data directory, and gone afterwards.
	if leftovers, _ := filepath.Glob(filepath.Join(src, ".state-*")); len(leftovers) != 0 {
		t.Fatalf("left %v", leftovers)
	}
}
