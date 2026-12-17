package runproc

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// A run as another user gets that user's HOME, USER and LOGNAME where the
// node's own were set, and keeps any other value, such as a runtime's own
// HOME.
func TestUserEnv(t *testing.T) {
	u := User{Name: "agent", UID: 1001, GID: 1001, Home: "/home/agent"}
	got := userEnv([]string{"HOME=/root", "USER=root", "LOGNAME=root", "PATH=/bin", "HOME_X=/root"}, u, "/root", "root", "root")
	want := []string{"HOME=/home/agent", "USER=agent", "LOGNAME=agent", "PATH=/bin", "HOME_X=/root"}
	if !slices.Equal(got, want) {
		t.Fatalf("env %q, want %q", got, want)
	}
	own := userEnv([]string{"HOME=/data/profile/home", "USER=root"}, u, "/root", "root", "root")
	if !slices.Equal(own, []string{"HOME=/data/profile/home", "USER=agent"}) {
		t.Fatalf("a runtime's own HOME changed: %q", own)
	}
}

// Without RunAs, a run keeps the node's user and environment.
func TestRunsAsTheNodeByDefault(t *testing.T) {
	cmd := exec.Command("true")
	cmd.Env = []string{"HOME=/root"}
	New(cmd, time.Second)
	if cmd.SysProcAttr.Credential != nil || !slices.Equal(cmd.Env, []string{"HOME=/root"}) {
		t.Fatalf("credential %+v env %q", cmd.SysProcAttr.Credential, cmd.Env)
	}
}

// With RunAs, a run's processes are the user's, with its group and no other,
// and its HOME; the node, run as root, still stops them.
func TestRunAsAnotherUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("runs as another user only from root")
	}
	home := t.TempDir()
	RunAs(User{Name: "nobody", UID: 65534, GID: 65534, Home: home})
	defer RunAsNode()
	if u := RunUser(); u == nil || u.UID != 65534 {
		t.Fatalf("RunUser = %+v", u)
	}
	cmd := exec.Command("sh", "-c", `echo "$(id -u) $(id -g) $(id -G) $HOME"`)
	cmd.Env = append(os.Environ(), "HOME="+os.Getenv("HOME"))
	var out strings.Builder
	cmd.Stdout = &out
	if err := New(cmd, time.Second).Run(); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(out.String()), "65534 65534 65534 "+home; got != want {
		t.Fatalf("the run is %q, want %q", got, want)
	}

	sleep := exec.Command("sleep", "60")
	r := New(sleep, 100*time.Millisecond)
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	r.Stop()
	done := make(chan error, 1)
	go func() { done <- r.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the run as another user did not stop")
	}
}
