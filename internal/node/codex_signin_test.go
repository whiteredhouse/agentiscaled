package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// settleAllCodexRenewals waits for every renewal under way.
func settleAllCodexRenewals() {
	codexRenewals.Lock()
	all := slices.Clone(codexRenewals.all)
	codexRenewals.Unlock()
	for _, r := range all {
		<-r.done
	}
}

// testJWT is an unsigned JWT with claims: the node reads a Codex token's
// claims, and trusts it for coming from OpenAI over TLS, not for a
// signature.
func testJWT(claims map[string]any) string {
	b64 := base64.RawURLEncoding.EncodeToString
	payload, _ := json.Marshal(claims)
	return b64([]byte(`{"alg":"none"}`)) + "." + b64(payload) + ".sig"
}

func codexIDToken(sub, account string) string {
	return testJWT(map[string]any{"sub": sub, "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account}})
}

// codexAccess is an access token good until expires, with more claims.
func codexAccess(expires time.Time, more ...string) string {
	claims := map[string]any{"exp": expires.Unix()}
	for i := 0; i < len(more); i += 2 {
		claims[more[i]] = more[i+1]
	}
	return testJWT(claims)
}

func codexAuthJSON(idToken, access, refresh, account string, extra map[string]any) []byte {
	m := map[string]any{
		"OPENAI_API_KEY": nil,
		"tokens":         map[string]any{"id_token": idToken, "access_token": access, "refresh_token": refresh, "account_id": account},
		"last_refresh":   "2026-01-01T00:00:00Z",
	}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

// openAITokens stands in for OpenAI's token endpoint over TLS, where the
// node renews a sign-in, answering with answer.
type openAITokens struct {
	calls  atomic.Int32
	bodies chan map[string]string
}

func newOpenAITokens(t *testing.T, answer func(w http.ResponseWriter, req map[string]string)) *openAITokens {
	t.Helper()
	settleAllCodexRenewals()
	o := &openAITokens{bodies: make(chan map[string]string, 16)}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.calls.Add(1)
		var req map[string]string
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || json.Unmarshal(b, &req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		o.bodies <- req
		answer(w, req)
	}))
	t.Cleanup(srv.Close)
	url, client := codexTokenURL, codexTokenClient
	codexTokenURL, codexTokenClient = srv.URL+"/oauth/token", srv.Client()
	t.Cleanup(func() { codexTokenURL, codexTokenClient = url, client })
	// Before the stand-in goes.
	t.Cleanup(settleAllCodexRenewals)
	return o
}

func renewed(id, access, refresh string) func(http.ResponseWriter, map[string]string) {
	return func(w http.ResponseWriter, _ map[string]string) {
		json.NewEncoder(w).Encode(map[string]string{"id_token": id, "access_token": access, "refresh_token": refresh})
	}
}

func readAuth(t *testing.T, b []byte) (map[string]any, map[string]any) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	tokens, _ := m["tokens"].(map[string]any)
	return m, tokens
}

// TestCodexSignInIsReadAsItIs (rule I2): the node reads the agent's sign-in
// whole, and renews nothing while the access token lasts.
func TestCodexSignInIsReadAsItIs(t *testing.T) {
	o := newOpenAITokens(t, renewed("", "", ""))
	profile := t.TempDir()
	kept := codexAuthJSON(codexIDToken("user-1", "acct-1"), codexAccess(time.Now().Add(24*time.Hour)), "the-refresh", "acct-1", map[string]any{"auth_mode": "chatgpt"})
	write(t, filepath.Join(profile, "auth.json"), string(kept))
	for _, until := range []time.Time{{}, time.Now().Add(15 * time.Minute)} {
		got, err := readCodexSignIn(context.Background(), profile, until)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(kept) {
			t.Errorf("read %s", got)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(kept) {
		t.Error("the profile changed")
	}
	if n := o.calls.Load(); n != 0 {
		t.Errorf("renewed %d times", n)
	}
	// An API key's sign-in goes as it is: it never renews.
	write(t, filepath.Join(profile, "auth.json"), `{"OPENAI_API_KEY":"sk-x"}`)
	if got, err := readCodexSignIn(context.Background(), profile, time.Now()); err != nil || string(got) != `{"OPENAI_API_KEY":"sk-x"}` {
		t.Errorf("an API key's sign-in: %s, %v", got, err)
	}
	// Not signed in: nothing.
	os.Remove(filepath.Join(profile, "auth.json"))
	if got, err := readCodexSignIn(context.Background(), profile, time.Now()); err != nil || got != nil {
		t.Errorf("signed out: %q, %v", got, err)
	}
}

// TestNodeRenewsCodexSignIn (rule I2): the node renews a sign-in whose
// access token would expire during the turn, straight from OpenAI, keeps
// the renewal in the profile, and gives it to the relay.
// A renewal it can't trust, or that fails, changes nothing.
func TestNodeRenewsCodexSignIn(t *testing.T) {
	id := codexIDToken("user-1", "acct-1")
	soon := codexAccess(time.Now().Add(time.Minute))
	later := codexAccess(time.Now().Add(24 * time.Hour))
	setup := func(t *testing.T, access string) (profile string, kept []byte) {
		profile = t.TempDir()
		kept = codexAuthJSON(id, access, "old-refresh", "acct-1", map[string]any{"auth_mode": "chatgpt"})
		write(t, filepath.Join(profile, "auth.json"), string(kept))
		return profile, kept
	}
	until := time.Now().Add(15 * time.Minute)

	t.Run("renewed", func(t *testing.T) {
		o := newOpenAITokens(t, renewed(codexIDToken("user-1", "acct-1"), later, "new-refresh"))
		profile, _ := setup(t, soon)
		got, err := readCodexSignIn(context.Background(), profile, until)
		if err != nil {
			t.Fatal(err)
		}
		req := <-o.bodies
		if req["grant_type"] != "refresh_token" || req["client_id"] != codexClientID || req["refresh_token"] != "old-refresh" {
			t.Errorf("request %v", req)
		}
		_, run := readAuth(t, got)
		if run["access_token"] != later {
			t.Errorf("the sign-in read: %v", run)
		}
		b, _ := os.ReadFile(filepath.Join(profile, "auth.json"))
		m, kept := readAuth(t, b)
		if kept["access_token"] != later || kept["refresh_token"] != "new-refresh" || m["auth_mode"] != "chatgpt" || m["last_refresh"] == "2026-01-01T00:00:00Z" {
			t.Errorf("the profile: %s", b)
		}
		if fi, _ := os.Stat(filepath.Join(profile, "auth.json")); fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", fi.Mode())
		}
		// The next turn needs no renewal.
		if _, err := readCodexSignIn(context.Background(), profile, until); err != nil || o.calls.Load() != 1 {
			t.Errorf("renewed again: %d, %v", o.calls.Load(), err)
		}
	})

	for _, c := range []struct {
		what   string
		access string
		answer func(http.ResponseWriter, map[string]string)
		want   string // the error, "" for the kept sign-in
	}{
		{"for another account", codexAccess(time.Now().Add(-time.Minute)), renewed(codexIDToken("user-2", "acct-2"), later, "r"), "another account"},
		{"for another workspace", codexAccess(time.Now().Add(-time.Minute)), renewed(codexIDToken("user-1", "acct-2"), later, "r"), "another account"},
		{"for another user, by its access token alone", codexAccess(time.Now().Add(-time.Minute), "sub", "user-1"), renewed("", codexAccess(time.Now().Add(time.Hour), "sub", "user-2"), "r"), "another account"},
		{"expired at once", codexAccess(time.Now().Add(-time.Minute)), renewed("", codexAccess(time.Now().Add(-time.Second)), "r"), "has expired"},
		{"not a token", codexAccess(time.Now().Add(-time.Minute)), renewed("", "opaque", "r"), "not a JWT"},
		{"refused", codexAccess(time.Now().Add(-time.Minute)), func(w http.ResponseWriter, _ map[string]string) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"code":"refresh_token_reused","message":"old-refresh was used"}}`))
		}, "refresh_token_reused"},
		// Still good for the turn's start: the run goes with it.
		{"refused while the token works", codexAccess(time.Now().Add(12 * time.Minute)), func(w http.ResponseWriter, _ map[string]string) {
			w.WriteHeader(http.StatusInternalServerError)
		}, ""},
	} {
		t.Run(c.what, func(t *testing.T) {
			newOpenAITokens(t, c.answer)
			profile, kept := setup(t, c.access)
			got, err := readCodexSignIn(context.Background(), profile, until)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("error %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("got %v, want it to say %q", err, c.want)
			case err != nil && strings.Contains(err.Error(), "old-refresh"):
				t.Errorf("the error shows the refresh token: %v", err)
			case c.want == "":
				if _, run := readAuth(t, got); run["access_token"] != c.access {
					t.Errorf("the sign-in read: %v", run)
				}
			}
			if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(kept) {
				t.Errorf("the profile changed: %s", b)
			}
		})
	}

	t.Run("from another authority", func(t *testing.T) {
		o := newOpenAITokens(t, renewed("", later, "r"))
		profile := t.TempDir()
		kept := codexAuthJSON(id, codexAccess(time.Now().Add(-time.Minute)), "old-refresh", "acct-1", nil)
		var m map[string]any
		json.Unmarshal(kept, &m)
		m["tokens"].(map[string]any)["oauth_provenance"] = map[string]string{"issuer": "https://elsewhere.example", "client_id": codexClientID}
		kept, _ = json.Marshal(m)
		write(t, filepath.Join(profile, "auth.json"), string(kept))
		if _, err := readCodexSignIn(context.Background(), profile, until); err == nil || o.calls.Load() != 0 {
			t.Errorf("renewed at another authority: %d, %v", o.calls.Load(), err)
		}
	})

	// The owner signs the agent in again while the node renews the old
	// sign-in: the owner's stands, and the run gets it.
	t.Run("signed in again meanwhile", func(t *testing.T) {
		profile, _ := setup(t, soon)
		owners := codexAccess(time.Now().Add(48 * time.Hour))
		again := codexAuthJSON(codexIDToken("user-1", "acct-1"), owners, "owners-refresh", "acct-1", nil)
		newOpenAITokens(t, func(w http.ResponseWriter, req map[string]string) {
			write(t, filepath.Join(codexSignInDir(profile), "auth.json"), string(again))
			renewed("", later, "new-refresh")(w, req)
		})
		got, err := readCodexSignIn(context.Background(), profile, until)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(again) {
			t.Errorf("the profile: %s", b)
		}
		if _, err := os.Lstat(filepath.Join(codexSignInDir(profile), "auth.json")); err == nil {
			t.Error("the owner's sign-in stayed in its folder")
		}
		if _, run := readAuth(t, got); run["access_token"] != owners {
			t.Errorf("the sign-in read: %v", run)
		}
	})

	// The renewal fails while the owner signs the agent in again: the
	// owner's sign-in stands and the turn runs with it, not the error.
	t.Run("refused but signed in again meanwhile", func(t *testing.T) {
		profile, _ := setup(t, codexAccess(time.Now().Add(-time.Minute)))
		owners := codexAccess(time.Now().Add(48 * time.Hour))
		again := codexAuthJSON(codexIDToken("user-1", "acct-1"), owners, "owners-refresh", "acct-1", nil)
		newOpenAITokens(t, func(w http.ResponseWriter, _ map[string]string) {
			write(t, filepath.Join(codexSignInDir(profile), "auth.json"), string(again))
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"code":"refresh_token_reused"}}`))
		})
		got, err := readCodexSignIn(context.Background(), profile, until)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(again) {
			t.Errorf("the profile: %s", b)
		}
		if _, run := readAuth(t, got); run["access_token"] != owners {
			t.Errorf("the sign-in read: %v", run)
		}
	})

	// The owner's sign-in given during a renewal is renewed in turn when
	// it too expires within the turn.
	t.Run("signed in again with one about to expire", func(t *testing.T) {
		profile, _ := setup(t, soon)
		again := codexAuthJSON(id, soon, "owners-refresh", "acct-1", nil)
		o := newOpenAITokens(t, func(w http.ResponseWriter, req map[string]string) {
			if req["refresh_token"] == "old-refresh" {
				write(t, filepath.Join(codexSignInDir(profile), "auth.json"), string(again))
			}
			renewed("", later, "new-"+req["refresh_token"])(w, req)
		})
		got, err := readCodexSignIn(context.Background(), profile, until)
		if err != nil {
			t.Fatal(err)
		}
		if o.calls.Load() != 2 {
			t.Errorf("%d renewals", o.calls.Load())
		}
		b, _ := os.ReadFile(filepath.Join(profile, "auth.json"))
		if _, kept := readAuth(t, b); kept["refresh_token"] != "new-owners-refresh" || kept["access_token"] != later {
			t.Errorf("the profile: %s", b)
		}
		if _, run := readAuth(t, got); run["access_token"] != later {
			t.Errorf("the sign-in read: %v", run)
		}
	})

	// A sign-in the owner rewrites while the node takes it in is taken only
	// whole, as it was read: the newer one waits for the next read and is
	// never lost.
	t.Run("signed in again while taken in", func(t *testing.T) {
		newOpenAITokens(t, renewed("", later, "r"))
		profile, kept := setup(t, later)
		first := codexAuthJSON(id, later, "first-refresh", "acct-1", nil)
		second := codexAuthJSON(id, later, "second-refresh", "acct-1", nil)
		given := filepath.Join(codexSignInDir(profile), "auth.json")
		write(t, given, string(first))
		once := true
		afterOwnerSignInRead = func() {
			if once {
				once = false
				write(t, given, string(second))
			}
		}
		t.Cleanup(func() { afterOwnerSignInRead = func() {} })
		if _, err := readCodexSignIn(context.Background(), profile, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(kept) {
			t.Errorf("took a sign-in that changed as it was read: %s", b)
		}
		if b, _ := os.ReadFile(given); string(b) != string(second) {
			t.Errorf("the owner's newer sign-in: %s", b)
		}
		if _, err := readCodexSignIn(context.Background(), profile, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(second) {
			t.Errorf("the next read: %s", b)
		}
	})

	// A sign-in the node had claimed when it stopped is taken in next time.
	t.Run("claimed when the node stopped", func(t *testing.T) {
		newOpenAITokens(t, renewed("", later, "r"))
		profile, _ := setup(t, later)
		owners := codexAuthJSON(id, later, "owners-refresh", "acct-1", nil)
		write(t, filepath.Join(codexSignInDir(profile), "auth.json.taking"), string(owners))
		if _, err := readCodexSignIn(context.Background(), profile, until); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(owners) {
			t.Errorf("the profile: %s", b)
		}
		if entries, _ := os.ReadDir(codexSignInDir(profile)); len(entries) != 0 {
			t.Errorf("left in the sign-in folder: %v", entries)
		}
	})

	t.Run("a link", func(t *testing.T) {
		newOpenAITokens(t, renewed("", later, "r"))
		profile := t.TempDir()
		elsewhere := filepath.Join(t.TempDir(), "auth.json")
		write(t, elsewhere, string(codexAuthJSON(id, soon, "r", "acct-1", nil)))
		if err := os.Symlink(elsewhere, filepath.Join(profile, "auth.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := readCodexSignIn(context.Background(), profile, until); err == nil {
			t.Error("followed a link")
		}
	})
}

// TestCodexSignInWritesTakeTurns (rule I2): turns and checks of one agent
// at once, across the agent's runs (as two of its services during a
// reload), renew its sign-in one at a time, never spending a refresh token
// twice, and the owner's sign-in, given meanwhile, is the one that stays.
func TestCodexSignInWritesTakeTurns(t *testing.T) {
	var mu sync.Mutex
	spent := map[string]bool{}
	var inFlight, most atomic.Int32
	next := 0
	newOpenAITokens(t, func(w http.ResponseWriter, req map[string]string) {
		if n := inFlight.Add(1); n > most.Load() {
			most.Store(n)
		}
		defer inFlight.Add(-1)
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		if spent[req["refresh_token"]] {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"refresh_token_reused"}`))
			return
		}
		spent[req["refresh_token"]] = true
		next++
		// Each renewal lasts a moment only, so the next turn renews too.
		renewed(codexIDToken("user-1", "acct-1"), codexAccess(time.Now().Add(time.Minute)), "refresh-"+strconv.Itoa(next))(w, req)
	})
	profile := t.TempDir()
	write(t, filepath.Join(profile, "auth.json"), string(codexAuthJSON(codexIDToken("user-1", "acct-1"), codexAccess(time.Now().Add(time.Minute)), "refresh-0", "acct-1", nil)))
	owners := codexAuthJSON(codexIDToken("user-1", "acct-1"), codexAccess(time.Now().Add(48*time.Hour)), "owners-refresh", "acct-1", nil)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			until := time.Now().Add(15 * time.Minute)
			if i%4 == 3 {
				until = time.Time{} // a check
			}
			if i == 8 {
				write(t, filepath.Join(codexSignInDir(profile), "auth.json"), string(owners))
			}
			if _, err := readCodexSignIn(context.Background(), profile, until); err != nil {
				t.Errorf("turn %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if _, err := readCodexSignIn(context.Background(), profile, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(owners) {
		t.Errorf("the profile kept %s, not the owner's sign-in", b)
	}
	if most.Load() > 1 {
		t.Errorf("%d renewals at once", most.Load())
	}
}

// The owner signs an os Codex agent in to the folder next to its profile,
// never to the profile, which only the node writes; until the node takes
// it, that sign-in counts (rule I2).
func TestOwnerSignsCodexInBesideTheProfile(t *testing.T) {
	data := t.TempDir()
	a := agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true}
	profile := agentProfileDir(data, a.stateKey())
	policy := a.checkedPolicy(data, nil)
	cmd, shown, err := codexLogin(context.Background(), "codex", profile, policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cmd.Env, "CODEX_HOME="+codexSignInDir(profile)) || !strings.Contains(shown, shellQuote(codexSignInDir(profile))) {
		t.Errorf("the owner signs in to %q (%s)", cmd.Env, shown)
	}
	if codexSignedIn("codex", profile, policy, nil) {
		t.Error("signed in before the owner signed in")
	}
	write(t, filepath.Join(codexSignInDir(profile), "auth.json"), `{"OPENAI_API_KEY":"sk-x"}`)
	if !codexSignedIn("codex", profile, policy, nil) {
		t.Error("the owner's new sign-in doesn't count")
	}
	// Where that folder can't be made, the sign-in fails and runs nothing:
	// it never goes to the profile instead.
	if err := os.RemoveAll(codexSignInDir(profile)); err != nil {
		t.Fatal(err)
	}
	write(t, codexSignInDir(profile), "not a folder")
	if cmd, _, err := codexLogin(context.Background(), "codex", profile, policy, nil); err == nil || cmd != nil {
		t.Errorf("signed in with no sign-in folder: %v, %v", cmd, err)
	}
	// At none the agent's Codex keeps its sign-in itself, in the profile.
	a.Isolation = isolationNone
	cmd, _, err = codexLogin(context.Background(), "codex", profile, a.checkedPolicy(data, nil), nil)
	if err != nil || !slices.Contains(cmd.Env, "CODEX_HOME="+profile) {
		t.Errorf("at none the owner signs in to %v (%v)", cmd, err)
	}
}

// A task cancelled while its sign-in is renewed doesn't lose the sign-in
// (rule I2): OpenAI has spent the old refresh token by then, so the node
// waits for the new one and keeps it for the agent's next turn. A turn
// already cancelled asks for no renewal.
func TestCancelledTurnKeepsTheRenewedSignIn(t *testing.T) {
	id := codexIDToken("user-1", "acct-1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	o := newOpenAITokens(t, func(w http.ResponseWriter, req map[string]string) {
		if req["refresh_token"] != "old" {
			http.Error(w, `{"error":{"code":"refresh_token_reused"}}`, http.StatusUnauthorized)
			return
		}
		cancel()
		// Long enough for a request that ends with ctx to end first.
		time.Sleep(100 * time.Millisecond)
		renewed(id, codexAccess(time.Now().Add(24*time.Hour)), "new")(w, req)
	})
	profile := t.TempDir()
	write(t, filepath.Join(profile, "auth.json"), string(codexAuthJSON(id, codexAccess(time.Now().Add(time.Minute)), "old", "acct-1", nil)))
	until := time.Now().Add(15 * time.Minute)
	cancelled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := readCodexSignIn(cancelled, profile, until); err == nil || o.calls.Load() != 0 {
		t.Fatalf("a turn already cancelled: %v after %d renewals", err, o.calls.Load())
	}
	if _, err := readCodexSignIn(ctx, profile, until); !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled turn: %v", err)
	}
	// As the agent stops, which the node waits for.
	(&agentIsolation{profile: profile, manifest: isolationManifest{relay: codexRelay}}).settleSignIn()
	b, err := os.ReadFile(filepath.Join(profile, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, tokens := readAuth(t, b); tokens["refresh_token"] != "new" {
		t.Errorf("the profile kept %v", tokens["refresh_token"])
	}
	if _, err := readCodexSignIn(t.Context(), profile, until); err != nil || o.calls.Load() != 1 {
		t.Errorf("the next turn: %v after %d renewals", err, o.calls.Load())
	}
}

// TestCodexRenewalHoldsNobodyUp: while the access token works, every request
// goes on with it, however long OpenAI takes, and a renewal that failed isn't
// tried again at once. One that has expired waits for the renewal, which all
// who need it share.
func TestCodexRenewalHoldsNobodyUp(t *testing.T) {
	id := codexIDToken("user-1", "acct-1")
	later := codexAccess(time.Now().Add(24 * time.Hour))
	setup := func(t *testing.T, left time.Duration) (string, string) {
		profile, access := t.TempDir(), codexAccess(time.Now().Add(left))
		write(t, filepath.Join(profile, "auth.json"), string(codexAuthJSON(id, access, "old", "acct-1", nil)))
		return profile, access
	}
	// read is many requests at once, each of which must get the token want,
	// or with none an error.
	read := func(t *testing.T, profile, want string) {
		t.Helper()
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				b, err := readCodexSignIn(t.Context(), profile, time.Now())
				if want == "" {
					if err == nil || !strings.Contains(err.Error(), "sign the agent in again") {
						t.Errorf("an expired sign-in: %v", err)
					}
					return
				}
				if err != nil {
					t.Error(err)
				} else if _, tokens := readAuth(t, b); tokens["access_token"] != want {
					t.Errorf("read %v", tokens["access_token"])
				}
			})
		}
		wg.Wait()
	}

	t.Run("OpenAI takes long", func(t *testing.T) {
		answer := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(answer) }) }
		o := newOpenAITokens(t, func(w http.ResponseWriter, req map[string]string) {
			<-answer
			renewed("", later, "new")(w, req)
		})
		t.Cleanup(release)
		profile, access := setup(t, 5*time.Minute)
		read(t, profile, access)
		read(t, profile, access)
		release()
		settleCodexRenewals(profile)
		read(t, profile, later)
		if n := o.calls.Load(); n != 1 {
			t.Errorf("%d renewals", n)
		}
	})
	t.Run("OpenAI fails", func(t *testing.T) {
		var broken atomic.Bool
		broken.Store(true)
		o := newOpenAITokens(t, func(w http.ResponseWriter, req map[string]string) {
			if broken.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			renewed("", later, "new")(w, req)
		})
		profile, access := setup(t, 5*time.Minute)
		for range 3 {
			read(t, profile, access)
			settleCodexRenewals(profile)
		}
		if n := o.calls.Load(); n != 1 {
			t.Errorf("%d renewals before the pause was over", n)
		}
		broken.Store(false)
		codexRenewals.Lock()
		for _, r := range codexRenewals.all {
			r.ended = r.ended.Add(-codexRetry)
		}
		codexRenewals.Unlock()
		if _, err := readCodexSignIn(t.Context(), profile, time.Now()); err != nil {
			t.Error(err)
		}
		settleCodexRenewals(profile)
		read(t, profile, later)
		if n := o.calls.Load(); n != 2 {
			t.Errorf("%d renewals after it", n)
		}
	})
	t.Run("expired", func(t *testing.T) {
		answer := make(chan struct{})
		o := newOpenAITokens(t, func(w http.ResponseWriter, _ map[string]string) {
			<-answer
			w.WriteHeader(http.StatusInternalServerError)
		})
		profile, _ := setup(t, -time.Minute)
		time.AfterFunc(200*time.Millisecond, func() { close(answer) })
		read(t, profile, "")
		if n := o.calls.Load(); n != 1 {
			t.Errorf("%d renewals", n)
		}
		// The next turn doesn't have to wait for the pause.
		if _, err := readCodexSignIn(t.Context(), profile, time.Now()); err == nil || o.calls.Load() != 2 {
			t.Errorf("the next turn: %v after %d renewals", err, o.calls.Load())
		}
	})
	t.Run("the agent is removed meanwhile", func(t *testing.T) {
		answer := make(chan struct{})
		newOpenAITokens(t, func(w http.ResponseWriter, req map[string]string) {
			<-answer
			renewed("", later, "new")(w, req)
		})
		profile, access := setup(t, 5*time.Minute)
		read(t, profile, access)
		os.RemoveAll(profile)
		close(answer)
		settleCodexRenewals(profile)
		if _, err := os.Stat(profile); err == nil {
			t.Error("the renewal brought the agent's sign-in back")
		}
	})
}
