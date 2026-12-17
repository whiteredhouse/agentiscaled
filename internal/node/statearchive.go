package node

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// A launched node (agentiscaled launched) keeps nothing of its own between
// starts but its state archive: the agents' configuration and runtime
// settings from the data directory, and their profiles, in one gzipped tar
// that the control service stores for it. The node never holds the
// storage's credentials: the control service gives it a link to read the
// archive when it starts (launchAnswer.State) and one to write it when it
// saves (stateClient.saveLink), each good for that one transfer, and keeps
// whatever key the storage encrypts it with.
//
// The archive holds no identity (the node enrolls anew at each start), no
// workspace (the agents' tasks check out what they work on), and nothing of
// the node's sockets, API token or logs. Its entries are:
//
//	data/agentiscaled.json  the node's settings, its agents among them
//	data/agent.env          the agents' pinned environment, if any
//	data/agents/...         each agent's state: definition, drain, history
//	                        and, for agents that run as the node, profile
//	profiles/...            the profiles of agents that run as a user of
//	                        their own (agentProfileDir)

// stateDataEntries are the names in the data directory that the archive
// keeps, under data/.
var stateDataEntries = []string{settingsFile, agentEnvFile, "agents"}

// The archive's bounds, as written and as read.
const (
	// maxStateArchive bounds the gzipped archive.
	maxStateArchive = 256 << 20
	// maxStateFiles bounds its entries, and maxStateBytes what they hold.
	maxStateFiles = 100_000
	maxStateBytes = 1 << 30
)

// stateHTTPClient bounds a transfer of the archive.
var stateHTTPClient = &http.Client{Timeout: 5 * time.Minute}

// stateLink is a link the control service gives for one transfer of the
// archive: its URL, the headers to send with it, and, for a link to read
// the archive, the SHA-256 the archive was saved with, if the control
// service knows it.
type stateLink struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	SHA256  string            `json:"sha256,omitempty"`
}

// stateDirs are where an archive's entries live on this node: the data
// directory, and the directory agents that run as a user of their own keep
// their profiles in ("" when they run as the node).
type stateDirs struct {
	data     string
	profiles string
}

func currentStateDirs(dataDir string) stateDirs {
	d := stateDirs{data: dataDir}
	if a := agentUser.Load(); a != nil {
		d.profiles = a.profiles
	}
	return d
}

// writeStateArchive writes the archive of d to w.
func writeStateArchive(w io.Writer, d stateDirs) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	files, total := 0, int64(0)
	// add adds root, as prefix, and what it holds; with withRoot false,
	// only what it holds.
	add := func(root, prefix string, withRoot bool, owner int) error {
		return filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) && p == root {
				return nil
			}
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			if rel == "." && !withRoot {
				return nil
			}
			name := path.Join(prefix, filepath.ToSlash(rel))
			if !e.IsDir() && !e.Type().IsRegular() {
				// Sockets, links and the like: a link could name a file
				// of the node's.
				return nil
			}
			if files++; files > maxStateFiles {
				return fmt.Errorf("the state has more than %d files", maxStateFiles)
			}
			if e.IsDir() {
				fi, err := e.Info()
				if err != nil {
					return err
				}
				return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime()})
			}
			n, err := addStateFile(tw, p, name, owner)
			total += n
			if err == nil && total > maxStateBytes {
				err = fmt.Errorf("the state holds more than %d bytes", maxStateBytes)
			}
			return err
		})
	}
	for _, name := range stateDataEntries {
		if err := add(filepath.Join(d.data, name), path.Join("data", name), true, -1); err != nil {
			return err
		}
	}
	if d.profiles != "" {
		owner := -1
		if a := agentUser.Load(); a != nil {
			owner = int(a.UID)
		}
		if err := add(d.profiles, "profiles", false, owner); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// addStateFile adds the regular file at p to tw as name, and returns its
// size. With owner set (not -1), a file that is not owner's is left out:
// the agent user could have linked one of the node's files into its
// profile.
func addStateFile(tw *tar.Writer, p, name string, owner int) (int64, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !fi.Mode().IsRegular() {
		return 0, nil
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && owner >= 0 && int(st.Uid) != owner {
		log.Printf("state: leaving out %s, which is not the agent user's", p)
		return 0, nil
	}
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: int64(fi.Mode().Perm()), Size: fi.Size(), ModTime: fi.ModTime()}); err != nil {
		return 0, err
	}
	n, err := io.CopyN(tw, f, fi.Size())
	return n, err
}

// clearState removes what an archive of d restores, so that a restore, or a
// start with none, begins from nothing the node had before.
func clearState(d stateDirs) error {
	for _, name := range stateDataEntries {
		if err := os.RemoveAll(filepath.Join(d.data, name)); err != nil {
			return err
		}
	}
	if d.profiles == "" {
		return nil
	}
	entries, err := os.ReadDir(d.profiles)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(d.profiles, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// readStateArchive restores the archive r into d, which clearState emptied:
// only directories and regular files, under the names the archive keeps
// (stateDataEntries and profiles/), within its bounds. Profiles go to the
// agent user afterwards (restoreState).
func readStateArchive(r io.Reader, d stateDirs) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("unreadable state archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files, total := 0, int64(0)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("unreadable state archive: %w", err)
		}
		if files++; files > maxStateFiles {
			return fmt.Errorf("the state archive has more than %d files", maxStateFiles)
		}
		target, ok := d.target(h.Name)
		if !ok {
			log.Printf("state: leaving out %q, which the archive does not keep", h.Name)
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			if err := os.Chmod(target, fs.FileMode(h.Mode).Perm()|0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if total += h.Size; total > maxStateBytes {
				return fmt.Errorf("the state archive holds more than %d bytes", maxStateBytes)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, fs.FileMode(h.Mode).Perm()|0o600)
			if err != nil {
				return err
			}
			_, err = io.CopyN(f, tr, h.Size)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		default:
			log.Printf("state: leaving out %q, which is neither a file nor a directory", h.Name)
		}
	}
}

// target is where the archive's entry name goes, if the archive keeps it.
func (d stateDirs) target(name string) (string, bool) {
	name = strings.TrimSuffix(name, "/")
	if !filepath.IsLocal(name) || strings.Contains(name, `\`) {
		return "", false
	}
	first, rest, _ := strings.Cut(path.Clean(name), "/")
	switch first {
	case "data":
		top, _, _ := strings.Cut(rest, "/")
		for _, keep := range stateDataEntries {
			if top == keep {
				return filepath.Join(d.data, filepath.FromSlash(rest)), true
			}
		}
	case "profiles":
		if d.profiles != "" && rest != "" {
			return filepath.Join(d.profiles, filepath.FromSlash(rest)), true
		}
	}
	return "", false
}

// restoreState clears d and restores into it the archive that link reads,
// if any, checking it against the SHA-256 the link names. A start that
// cannot restore its archive must not run, or the empty state it would
// save at its end would replace the archive.
func restoreState(ctx context.Context, link *stateLink, d stateDirs) error {
	if err := clearState(d); err != nil {
		return fmt.Errorf("clear the state: %w", err)
	}
	if link == nil {
		return nil
	}
	f, err := os.CreateTemp(d.data, ".state-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	sum, err := downloadState(ctx, *link, f)
	if err != nil {
		return fmt.Errorf("download the state: %w", err)
	}
	if link.SHA256 != "" && !strings.EqualFold(link.SHA256, sum) {
		return fmt.Errorf("the state archive's SHA-256 is %s, not the %s it was saved with", sum, link.SHA256)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := readStateArchive(f, d); err != nil {
		return err
	}
	if d.profiles != "" {
		return handToAgent(d.profiles)
	}
	return nil
}

// downloadState writes the archive link reads to w, and returns its
// SHA-256 in hex.
func downloadState(ctx context.Context, link stateLink, w io.Writer) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return "", err
	}
	for k, v := range link.Headers {
		req.Header.Set(k, v)
	}
	resp, err := stateHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("status %s", resp.Status)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, maxStateArchive+1))
	if err != nil {
		return "", err
	}
	if n > maxStateArchive {
		return "", fmt.Errorf("the state archive is larger than %d bytes", maxStateArchive)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// saveState writes the archive of d and uploads it with a link the control
// service gives for it (saveLink).
func saveState(ctx context.Context, d stateDirs, saveLink func(ctx context.Context, size int64, sha256 string) (stateLink, error)) error {
	f, err := os.CreateTemp(d.data, ".state-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	if err := writeStateArchive(io.MultiWriter(f, h), d); err != nil {
		return fmt.Errorf("archive the state: %w", err)
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if size > maxStateArchive {
		return fmt.Errorf("the state archive is %d bytes, more than %d", size, maxStateArchive)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	link, err := saveLink(ctx, size, sum)
	if err != nil {
		return fmt.Errorf("ask for a link to save the state: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, link.URL, f)
	if err != nil {
		return err
	}
	req.ContentLength = size
	// The body is a file, which the client would otherwise not resend:
	// a redirect or retry reads it again from the start.
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(io.NewSectionReader(f, 0, size)), nil
	}
	for k, v := range link.Headers {
		req.Header.Set(k, v)
	}
	resp, err := stateHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("upload the state: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("upload the state: status %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	log.Printf("state: saved %d bytes", size)
	return nil
}
