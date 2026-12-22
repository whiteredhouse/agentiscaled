package sandbox

import (
	"bufio"
	"errors"
	"fmt"
	mathrand "math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The invariant the owner keeps, whatever runs, closes and restarts do
// meanwhile: no placeholder is removed while a sandbox that mounts it may
// still run. TestRunsKeepTheInvariant checks it over random concurrent
// work in a helper process that owns its own sandbox, closing every run,
// and then over the same work cut short at a random moment and recovered
// by the next owner. Each removal is checked against the mount table of
// every process on the machine (mountedBy).
func TestRunsKeepTheInvariant(t *testing.T) {
	need(t)
	seed := time.Now().UnixNano()
	if s := os.Getenv("AGENTISCALE_TEST_SANDBOX_SEED"); s != "" {
		fmt.Sscan(s, &seed)
	}
	t.Logf("seed %d (AGENTISCALE_TEST_SANDBOX_SEED)", seed)
	rng := mathrand.New(mathrand.NewSource(seed))
	// The check sees a sandbox's mount: else it would pass on nothing.
	parent := realDir(t)
	x := filepath.Join(parent, "x")
	r, err := (&Policy{Read: []string{parent}, Deny: []string{x + "/"}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/sleep", "5")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(cmd, nil); err != nil {
		t.Fatal(err)
	}
	seen := false
	for range 100 {
		if seen = mountedBy(x) != 0; seen {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.Close()
	cmd.Wait()
	if !seen {
		t.Fatal("the mount check doesn't see a running sandbox's mount")
	}
	if mountedBy(x) != 0 {
		t.Fatal("a closed run's sandbox still mounts its placeholder")
	}
	owner := realDir(t)
	for round := range 4 {
		parent := realDir(t)
		crash := 0
		if round > 0 {
			crash = 50 + rng.Intn(1500)
		}
		s := strconv.FormatInt(rng.Int63(), 10)
		out, err := helperCmd("stress", owner, parent, s, strconv.Itoa(crash)).CombinedOutput()
		if crash == 0 && (err != nil || !strings.Contains(string(out), "allowed")) {
			t.Fatalf("round %d (seed %s): %v\n%s", round, s, err, out)
		}
		if strings.Contains(string(out), "violation") {
			t.Fatalf("round %d (seed %s, cut at %dms):\n%s", round, s, crash, out)
		}
		out, err = helperCmd("recover-check", owner, parent).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "allowed") {
			t.Fatalf("round %d (seed %s, cut at %dms), restart: %v\n%s", round, s, crash, err, out)
		}
	}
}

// stressDenies are the paths the stress runs deny under their parent:
// few, so that runs share placeholders.
var stressDenies = []string{"a", "b", "c"}

// checkRemovals has every placeholder removal checked against the mount
// tables, printing a violation for one a live sandbox mounts.
func checkRemovals() {
	sys.removing = func(path string) {
		if pid := mountedBy(path); pid != 0 {
			fmt.Printf("violation: %s removed while process %d mounts it\n", path, pid)
		}
	}
}

// stress is the helper's random work: owner directory, parent, seed and
// the milliseconds after which to end without closing (0: never).
func stress(args []string) error {
	dir, parent := args[0], args[1]
	seed, _ := strconv.ParseInt(args[2], 10, 64)
	crash, _ := strconv.Atoi(args[3])
	checkRemovals()
	var mu sync.Mutex
	unconfirm := mathrand.New(mathrand.NewSource(seed))
	// A sandbox the owner can't see stop is left to run: its sleep ends
	// by itself, while its placeholders must stay.
	sys.waitStopped = func(pidfd int, deadline time.Time) bool {
		mu.Lock()
		skip := unconfirm.Intn(6) == 0
		mu.Unlock()
		if skip {
			return false
		}
		return killAndWait(pidfd, deadline)
	}
	if err := Recover(dir); err != nil {
		return err
	}
	if crash > 0 {
		go func() {
			time.Sleep(time.Duration(crash) * time.Millisecond)
			os.Exit(0)
		}()
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for w := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := mathrand.New(mathrand.NewSource(seed + int64(w) + 1))
			for range 8 {
				if err := stressRun(rng, parent); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		return err
	}
	// Every run closed: a deny path is there only where a run that
	// couldn't see its sandbox stop still counts it.
	owner.Lock()
	defer owner.Unlock()
	held := map[string]bool{}
	for _, ph := range placeholders {
		if ph.runs > 0 {
			held[ph.rec.Path] = true
		}
	}
	for _, d := range stressDenies {
		p := filepath.Join(parent, d)
		if _, err := os.Lstat(p); err == nil && !held[p] {
			return fmt.Errorf("violation: %s left with no run counting it", p)
		}
	}
	return nil
}

// stressRun prepares one run, gives it commands, starts some, and closes
// it from several goroutines, some while its commands run.
func stressRun(rng *mathrand.Rand, parent string) error {
	if rng.Intn(5) == 0 {
		if err := Available(); err != nil {
			return err
		}
	}
	p := &Policy{Read: []string{parent}}
	for _, d := range stressDenies {
		if rng.Intn(2) == 0 {
			p.Deny = append(p.Deny, filepath.Join(parent, d)+"/")
		}
	}
	r, err := p.Prepare()
	if err != nil {
		return err
	}
	env := []string{"PATH=/usr/bin:/bin"}
	var started []*exec.Cmd
	for range rng.Intn(4) {
		argv := []string{"/bin/true"}
		if rng.Intn(2) == 0 {
			argv = []string{"/bin/sleep", fmt.Sprintf("0.%02d", rng.Intn(30))}
		}
		cmd, err := r.Command(env, argv...)
		if err != nil {
			return err
		}
		if rng.Intn(4) == 0 {
			continue // given, never started
		}
		if err := r.Start(cmd, nil); err != nil {
			return err
		}
		started = append(started, cmd)
	}
	time.Sleep(time.Duration(rng.Intn(40)) * time.Millisecond)
	var wg sync.WaitGroup
	late := make(chan error, 1)
	for range 1 + rng.Intn(3) {
		wg.Add(1)
		go func() { defer wg.Done(); r.Close() }()
	}
	// A command given and started while the run closes starts before
	// Close takes the run's sandboxes, or is refused.
	go func() {
		cmd, err := r.Command(env, "/bin/sleep", "0.05")
		if err == nil {
			if err = r.Start(cmd, nil); err == nil {
				cmd.Wait()
			}
		}
		if errors.Is(err, errClosed) {
			err = nil
		}
		late <- err
	}()
	wg.Wait()
	if err := <-late; err != nil {
		return err
	}
	if _, err := r.Command(env, "/bin/true"); !errors.Is(err, errClosed) {
		return fmt.Errorf("violation: a closed run gave a command: %v", err)
	}
	for _, cmd := range started {
		cmd.Wait()
	}
	return nil
}

// recoverCheck is the next owner's start after stress: owner directory
// and parent. It removes every placeholder left, each checked as stress
// checks, and leaves no record.
func recoverCheck(args []string) error {
	dir, parent := args[0], args[1]
	checkRemovals()
	if err := Recover(dir); err != nil {
		return err
	}
	for _, d := range stressDenies {
		if _, err := os.Lstat(filepath.Join(parent, d)); err == nil {
			return fmt.Errorf("violation: %s left after the restart", d)
		}
	}
	j, err := readJournal(journalPath())
	if err != nil || len(j.Placeholders) != 0 || len(j.Sandboxes) != 0 {
		return fmt.Errorf("violation: records left after the restart: %+v %v", j, err)
	}
	return nil
}

// mountedBy is a process of a stress run's program (sleep or true) in a
// mount namespace with a mount at path, or 0. A sandbox the owner never
// answered mounts its paths too, but runs only bwrap and the init stage,
// which ends without the program (sandboxes_linux.go).
func mountedBy(path string) int {
	entries, _ := os.ReadDir("/proc")
	type space struct {
		mounts  bool
		program int
	}
	spaces := map[string]*space{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		ns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/mnt", pid))
		if err != nil {
			continue
		}
		sp := spaces[ns]
		if sp == nil {
			sp = &space{mounts: mountsAt(pid, path)}
			spaces[ns] = sp
		}
		comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		if c := strings.TrimSpace(string(comm)); c == "sleep" || c == "true" {
			sp.program = pid
		}
	}
	for _, sp := range spaces {
		if sp.mounts && sp.program != 0 {
			return sp.program
		}
	}
	return 0
}

// mountsAt says whether pid's mount table has a mount at path.
func mountsAt(pid int, path string) bool {
	f, err := os.Open(fmt.Sprintf("/proc/%d/mountinfo", pid))
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 4 && unescapeMount(fields[4]) == path {
			return true
		}
	}
	return false
}

// unescapeMount undoes mountinfo's octal escapes (\040 for a space).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
