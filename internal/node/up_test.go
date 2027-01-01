package node

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

func TestStatusWithoutSavedSettings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		readyCode int
		want      string
	}{
		{"connected", http.StatusOK, "connected"},
		{"disconnected", http.StatusServiceUnavailable, "not connected to the mesh"},
		{"stopped", -1, "node not running"},
		{"fresh", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortTempDir(t)
			if tc.readyCode < 0 {
				// Stopped cleanly: the socket is gone, the enrollment stays.
				if err := os.WriteFile(filepath.Join(dir, meshnode.StoreFile), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.readyCode > 0 {
				listener, err := net.Listen("unix", filepath.Join(dir, nodeclient.MeshSocketName))
				if err != nil {
					t.Fatal(err)
				}
				mux := http.NewServeMux()
				mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.readyCode)
				})
				server := &http.Server{Handler: mux}
				go func() { _ = server.Serve(listener) }()
				t.Cleanup(func() { server.Close() })
			}
			out := statusOf(t, dir)
			if tc.want == "" {
				// No socket and no settings: no node here at all.
				if want := "No node set up in " + dir; !strings.HasPrefix(out, want) {
					t.Errorf("status = %q, want %q", out, want)
				}
				return
			}
			if !strings.Contains(out, "Mesh connection: "+tc.want+"\n") {
				t.Errorf("status = %q, want mesh connection %q", out, tc.want)
			}
		})
	}
}

// fakeIdP is a stand-in for the identity provider's device authorization endpoints. Each
// token poll takes the next answer from polls; the last one repeats.
type fakeIdP struct {
	mu    sync.Mutex
	polls []string // OAuth error codes, or "" for a token
	forms []map[string]string
	srv   *httptest.Server
	// interval is the seconds that it says to wait between polls.
	interval int
}

func newFakeIdP(t *testing.T, polls ...string) *fakeIdP {
	f := &fakeIdP{polls: polls, interval: 1}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form := map[string]string{"path": r.URL.Path}
		for k := range r.PostForm {
			form[k] = r.PostForm.Get(k)
		}
		f.mu.Lock()
		f.forms = append(f.forms, form)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/device/auth":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code": "DEV", "user_code": "ABCD-EFGH",
				"verification_uri":          f.srv.URL + "/activate",
				"verification_uri_complete": f.srv.URL + "/activate?user_code=ABCD-EFGH",
				"expires_in":                900, "interval": f.interval,
			})
		case "/oauth2/token":
			f.mu.Lock()
			next := f.polls[0]
			if len(f.polls) > 1 {
				f.polls = f.polls[1:]
			}
			f.mu.Unlock()
			if next == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ACCESS", "token_type": "Bearer"})
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": next, "error_description": "test"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	t.Setenv("AGENTISCALE_NO_BROWSER", "1")
	return f
}

func (f *fakeIdP) config() authConfig {
	return authConfig{issuer: f.srv.URL, clientID: "CLIENT", audience: "https://control.test", pollUnit: time.Millisecond}
}

// The device flow asks for the control service's audience,
// waits while the owner has not approved, backs off when told to, and
// returns the access token.
func TestDeviceLogin(t *testing.T) {
	f := newFakeIdP(t, "authorization_pending", "slow_down", "")
	f.interval = 0 // so it says nothing of how often to ask
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	token, err := deviceLogin(ctx, f.config(), &out)
	if err != nil || token != "ACCESS" {
		t.Fatalf("deviceLogin = %q, %v", token, err)
	}
	if !strings.Contains(out.String(), "/activate?user_code=ABCD-EFGH") || !strings.Contains(out.String(), "ABCD-EFGH") {
		t.Errorf("output does not show the link and code:\n%s", out.String())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	start := f.forms[0]
	if start["path"] != "/oauth2/device/auth" || start["client_id"] != "CLIENT" || start["audience"] != "https://control.test" {
		t.Errorf("device code request = %v", start)
	}
	// No refresh token is asked for: the sign-in is for enrollment only (c3).
	if strings.Contains(start["scope"], "offline_access") {
		t.Errorf("scope %q asks for a refresh token", start["scope"])
	}
	if polls := len(f.forms) - 1; polls != 3 {
		t.Errorf("token polls = %d, want 3", polls)
	}
	for _, poll := range f.forms[1:] {
		if poll["grant_type"] != "urn:ietf:params:oauth:grant-type:device_code" || poll["device_code"] != "DEV" {
			t.Errorf("token poll = %v", poll)
		}
	}
}

func TestDeviceLoginEnds(t *testing.T) {
	for code, want := range map[string]string{
		"expired_token": "expired",
		"access_denied": "cancelled",
		"invalid_grant": "invalid_grant",
	} {
		f := newFakeIdP(t, code)
		_, err := deviceLogin(context.Background(), f.config(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", code, err, want)
		}
	}
}

// The node sends the owner's token and its peer ID, and waits
// while the network's mesh is still starting.
func TestEnrollSignedInWaitsForTheNetwork(t *testing.T) {
	old := enrollRetry
	enrollRetry = 10 * time.Millisecond
	defer func() { enrollRetry = old }()

	var calls int
	var got []map[string]string
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/enroll" || r.Header.Get("Authorization") != "Bearer ACCESS" {
			http.Error(w, `{"error":"sign in required"}`, http.StatusUnauthorized)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		if calls++; calls < 3 {
			http.Error(w, `{"error":"network is not ready yet"}`, http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(joinAnswer{NetworkID: "n1", MeshURL: "https://n1.mesh.test", BootstrapToken: "bt"})
	}))
	defer control.Close()

	answer, err := enrollSignedIn(context.Background(), control.URL+"/", "ACCESS", "", "12D3KooWPeer", "mac")
	if err != nil || answer.BootstrapToken != "bt" {
		t.Fatalf("enrollSignedIn = %+v, %v", answer, err)
	}
	if calls != 3 || got[0]["peer_id"] != "12D3KooWPeer" || got[0]["machine_name"] != "mac" {
		t.Fatalf("calls %d, bodies %v", calls, got)
	}
	if _, named := got[0]["network_id"]; named {
		t.Fatalf("enroll without -network named one: %v", got[0])
	}
	// -network names one of the owner's networks.
	calls = 2
	if _, err := enrollSignedIn(context.Background(), control.URL, "ACCESS", "net-2", "12D3KooWPeer", ""); err != nil {
		t.Fatal(err)
	}
	if last := got[len(got)-1]; last["network_id"] != "net-2" {
		t.Fatalf("enroll body %v", last)
	}

	// A refusal is final.
	if _, err := enrollSignedIn(context.Background(), control.URL, "WRONG", "", "p", ""); err == nil || !strings.Contains(err.Error(), "sign in required") {
		t.Fatalf("refused enroll: %v", err)
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := settings{Control: "https://c", BindAddr: "", Listen: "/ip4/0.0.0.0/tcp/1", LogLevel: "info",
		Agents:      []agentConfig{{Runtime: "codex", Name: "codex", Dir: "/repo", Command: "/bin/codex", Description: "Answers questions", Env: []string{"CODEX_HOME=/codex"}}, {Runtime: "claude", Name: "writer", Dir: "/docs", OwnConfig: true}},
		MachineName: "mac",
		PeerID:      "12D3", NetworkID: "af75fb5f-b7ee-4dac-aaab-d88de92dba80", MeshURL: "https://af75fb5f-b7ee-4dac-aaab-d88de92dba80.mesh.agentiscale.net"}
	if err := saveSettings(dir, want); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, settingsFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("settings file: %v, mode %v", err, fi.Mode())
	}
	got, err := loadSettings(dir)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("loaded %+v, %v", got, err)
	}
	c := got.config(dir)
	if c.bindAddr != "" || len(c.agents) != 2 || c.agents[0].Runtime != "codex" || c.dataDir != dir || c.signInToken != "" || !c.agents[0].policy().OwnerConfig || c.agents[1].policy().OwnerConfig || len(c.agents[0].Env) != 1 {
		t.Fatalf("config %+v", c)
	}
	if id := networkFromMeshURL(got.MeshURL); id != "af75fb5f-b7ee-4dac-aaab-d88de92dba80" {
		t.Fatalf("network ID %q", id)
	}
	if id := networkFromMeshURL("http://127.0.0.1:18080"); id != "" {
		t.Fatalf("network ID of a local mesh %q", id)
	}
}

// The LaunchAgent runs `agentiscaled run` for its data directory,
// keeps it alive, starts it at login, runs at standard priority, which the
// agents' runs inherit, and survives odd characters in paths.
func TestLaunchdPlist(t *testing.T) {
	t.Parallel()
	spec := serviceSpec{exe: "/opt/homebrew/bin/agentiscaled", dataDir: "/Users/a/Library/Application Support/agentiscale & <x>", path: "/opt/homebrew/bin:/usr/bin"}
	var plist struct {
		Dict struct {
			Inner []byte `xml:",innerxml"`
		} `xml:"dict"`
	}
	text := launchdPlist("net.agentiscale.agentiscaled", spec)
	if err := xml.Unmarshal([]byte(text), &plist); err != nil {
		t.Fatalf("plist is not XML: %v\n%s", err, text)
	}
	for _, want := range []string{
		"<string>/opt/homebrew/bin/agentiscaled</string>\n\t\t<string>run</string>",
		"<string>/Users/a/Library/Application Support/agentiscale &amp; &lt;x&gt;</string>",
		"<key>RunAtLoad</key>\n\t<true/>", "<key>KeepAlive</key>\n\t<true/>",
		"<string>/opt/homebrew/bin:/usr/bin</string>",
		"agentiscale &amp; &lt;x&gt;/agentiscaled.log",
		"<key>ProcessType</key>\n\t<string>Standard</string>",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plist lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "UserName") || strings.Contains(text, "root") {
		t.Error("the agent must run as the user")
	}
}

func TestSystemdService(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	var ran []string
	services := &serviceManager{}
	services.command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		if name == "loginctl" {
			return []byte("no\n"), nil
		}
		out, _ := findingUnits(filepath.Join(home, ".config", "systemd", "user"), args[1:], func(string) string { return "inactive" }, nil, nil, nil)
		return out, nil
	}

	svc := &systemdService{manager: services, unit: unitName("/srv/node b"), home: home}
	if !strings.HasPrefix(svc.unit, "agentiscaled-") || svc.unit == unitName(defaultDataDir()) {
		t.Fatalf("unit for another data directory = %q", svc.unit)
	}
	if err := svc.start(serviceSpec{exe: "/usr/bin/agentiscaled", dataDir: "/srv/node b", path: "/usr/bin"}); err != nil {
		t.Fatal(err)
	}
	unit, err := os.ReadFile(svc.unitPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`ExecStart="/usr/bin/agentiscaled" run -data-dir "/srv/node b"`, "Restart=always", "Delegate=yes", "WantedBy=default.target", `Environment="PATH=/usr/bin"`} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	// What systemd read is looked at before the unit is started.
	ran = slices.DeleteFunc(ran, func(c string) bool { return strings.Contains(c, " show ") || strings.Contains(c, " get-property ") })
	if want := []string{"systemctl --user daemon-reload", "systemctl --user enable " + svc.unit, "systemctl --user restart " + svc.unit}; strings.Join(ran, "\n") != strings.Join(want, "\n") {
		t.Errorf("ran %q, want %q", ran, want)
	}
	if hint := svc.hint(); !strings.Contains(hint, "loginctl enable-linger") {
		t.Errorf("hint = %q", hint)
	}
	ran = nil
	if err := svc.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(svc.unitPath()); !os.IsNotExist(err) {
		t.Errorf("unit still there: %v", err)
	}
	if ran[0] != "systemctl --user disable --now "+svc.unit {
		t.Errorf("remove ran %q", ran)
	}
	if state, running, _ := svc.state(context.Background()); state != "not installed" || running {
		t.Errorf("state = %q, %v", state, running)
	}
}

// A service installed from Homebrew starts Homebrew's stable
// link, so `brew upgrade` moves it to the new version.
func TestStablePathFollowsHomebrewLinks(t *testing.T) {
	t.Parallel()
	for _, versioned := range [][]string{
		{"Cellar", "agentiscaled", "0.1.0", "bin"}, // formula
		{"Caskroom", "agentiscaled", "0.1.0"},      // cask
	} {
		prefix := t.TempDir()
		dir := filepath.Join(append([]string{prefix}, versioned...)...)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(dir, "agentiscaled")
		if err := writeExecutable(exe, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(prefix, "bin", "agentiscaled")
		if err := os.Symlink(exe, link); err != nil {
			t.Fatal(err)
		}
		resolvedLink, _ := filepath.EvalSymlinks(filepath.Dir(link))
		if got := cli.StablePath(exe); filepath.Dir(got) != filepath.Dir(link) && filepath.Dir(got) != resolvedLink {
			t.Errorf("cli.StablePath(%s) = %q, want %q", versioned[0], got, link)
		}
		if got := cli.StablePath(link); !strings.HasSuffix(got, "/bin/agentiscaled") || strings.Contains(got, versioned[0]) {
			t.Errorf("cli.StablePath(%s link) = %q, want the link", versioned[0], got)
		}
	}
	other := filepath.Join(t.TempDir(), "agentiscaled")
	if err := writeExecutable(other, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := cli.StablePath(other); !strings.HasSuffix(got, "agentiscaled") || strings.Contains(got, "Cellar") {
		t.Errorf("cli.StablePath(plain) = %q", got)
	}
}

func TestShellQuote(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"/usr/bin/agentiscaled":                            "/usr/bin/agentiscaled",
		"/Users/a/Library/Application Support/agentiscale": "'/Users/a/Library/Application Support/agentiscale'",
		"it's": `'it'\''s'`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

// status tells a node that is starting from one that is down by whether its
// service runs, in each service manager's own words.
// Every command finds the same service for a node, whatever
// XDG_CONFIG_HOME its process has: a context names the node by its saved
// directory, so the service's name and file must depend on that alone.
func TestServiceIgnoresXDGConfigHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	def := nodestate.HomeConfigDir()
	other := filepath.Join(home, "agentiscale-second")
	var units, labels, paths []string
	for _, xdg := range []string{"", filepath.Join(home, ".config"), filepath.Join(home, "elsewhere")} {
		t.Setenv("XDG_CONFIG_HOME", xdg)
		if got := unitName(def); got != "agentiscaled.service" {
			t.Errorf("XDG_CONFIG_HOME=%q: the default node's unit is %s", xdg, got)
		}
		if got := serviceLabel(def); got != "net.agentiscale.agentiscaled" {
			t.Errorf("XDG_CONFIG_HOME=%q: the default node's label is %s", xdg, got)
		}
		units = append(units, unitName(other))
		labels = append(labels, serviceLabel(other))
		paths = append(paths, (&systemdService{manager: machineServices, unit: unitName(other), home: home}).unitPath())
	}
	for _, l := range [][]string{units, labels, paths} {
		if l[0] != l[1] || l[1] != l[2] {
			t.Errorf("another node's service changes with XDG_CONFIG_HOME: %q", l)
		}
	}
	if paths[0] != filepath.Join(home, ".config", "systemd", "user", units[0]) {
		t.Errorf("unit file at %s", paths[0])
	}
}

func TestServiceStateSaysWhetherItRuns(t *testing.T) {
	services := &serviceManager{}
	home := t.TempDir()
	launchd := &launchdService{manager: services, label: "net.agentiscale.agentiscaled", home: home, uid: 501}
	systemd := &systemdService{manager: services, unit: "agentiscaled.service", home: home}
	t.Setenv("XDG_CONFIG_HOME", "")
	for _, path := range []string{launchd.plistPath(), systemd.unitPath()} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		svc     service
		out     string
		desc    string
		running bool
	}{
		{launchd, "gui/501/net.agentiscale.agentiscaled = {\n\tstate = running\n\tpid = 824\n}", "installed, running", true},
		{launchd, "gui/501/net.agentiscale.agentiscaled = {\n\tstate = not running\n}", "installed, not running", false},
		{systemd, "active\n", "installed, active", true},
		{systemd, "activating\n", "installed, activating", false},
		{systemd, "failed\n", "installed, failed", false},
	} {
		services.command = func(context.Context, string, ...string) ([]byte, error) { return []byte(c.out), nil }
		if desc, running, err := c.svc.state(context.Background()); desc != c.desc || running != c.running || err != nil {
			t.Errorf("%s with %q: %q, %v, %v; want %q, %v", c.svc.name(), c.out, desc, running, err, c.desc, c.running)
		}
		services.command = func(context.Context, string, ...string) ([]byte, error) {
			return []byte("Connection refused"), errors.New("exit status 1")
		}
		if desc, running, err := c.svc.state(context.Background()); err == nil {
			t.Errorf("%s without an answer: %q, %v", c.svc.name(), desc, running)
		}
	}
}

// A network whose account is scheduled for deletion refuses enrollment, and
// up points to the console, where the account is restored.
func TestEnrollPointsToConsoleWhenDeletionIsScheduled(t *testing.T) {
	t.Parallel()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"network's account is scheduled for deletion; restore the account to add nodes"}`))
	}))
	defer control.Close()
	_, err := enrollSignedIn(context.Background(), control.URL, "T", "", "peer", "")
	if err == nil || !strings.Contains(err.Error(), consoleURL) || !strings.Contains(err.Error(), "scheduled for deletion") {
		t.Fatalf("enroll: %v", err)
	}
}
