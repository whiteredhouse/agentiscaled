package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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

func codexAccess(expires time.Time) string {
	return testJWT(map[string]any{"exp": expires.Unix()})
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

// TestCodexRunsCantRenewTheSignIn (rule I2): a run, or a check, gets the
// agent's sign-in without its refresh token, so nothing in the sandbox
// can renew or spend it; the node renews nothing while the access token
// outlasts the turn.
func TestCodexRunsCantRenewTheSignIn(t *testing.T) {
	o := newOpenAITokens(t, renewed("", "", ""))
	profile := t.TempDir()
	kept := codexAuthJSON(codexIDToken("user-1", "acct-1"), codexAccess(time.Now().Add(24*time.Hour)), "the-refresh", "acct-1", map[string]any{"auth_mode": "chatgpt"})
	write(t, filepath.Join(profile, "auth.json"), string(kept))
	for _, until := range []time.Time{{}, time.Now().Add(15 * time.Minute)} {
		files, err := codexRunSignIn(context.Background(), profile, until)
		if err != nil {
			t.Fatal(err)
		}
		m, tokens := readAuth(t, files["auth.json"])
		if tokens["refresh_token"] != "" || tokens["access_token"] == "" || m["auth_mode"] != "chatgpt" || m["last_refresh"] != "2026-01-01T00:00:00Z" {
			t.Errorf("the run's copy: %s", files["auth.json"])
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
	if files, err := codexRunSignIn(context.Background(), profile, time.Now()); err != nil || string(files["auth.json"]) != `{"OPENAI_API_KEY":"sk-x"}` {
		t.Errorf("an API key's sign-in: %s, %v", files["auth.json"], err)
	}
	// Not signed in: nothing.
	os.Remove(filepath.Join(profile, "auth.json"))
	if files, err := codexRunSignIn(context.Background(), profile, time.Now()); err != nil || len(files) != 0 {
		t.Errorf("signed out: %q, %v", files, err)
	}
}

// TestNodeRenewsCodexSignIn (rule I2): the node renews a sign-in whose
// access token would expire during the turn, straight from OpenAI, keeps
// the renewal in the profile, and still gives the run no refresh token.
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
		files, err := codexRunSignIn(context.Background(), profile, until)
		if err != nil {
			t.Fatal(err)
		}
		req := <-o.bodies
		if req["grant_type"] != "refresh_token" || req["client_id"] != codexClientID || req["refresh_token"] != "old-refresh" {
			t.Errorf("request %v", req)
		}
		_, run := readAuth(t, files["auth.json"])
		if run["access_token"] != later || run["refresh_token"] != "" {
			t.Errorf("the run's copy: %v", run)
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
		if _, err := codexRunSignIn(context.Background(), profile, until); err != nil || o.calls.Load() != 1 {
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
			files, err := codexRunSignIn(context.Background(), profile, until)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("error %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("got %v, want it to say %q", err, c.want)
			case err != nil && strings.Contains(err.Error(), "old-refresh"):
				t.Errorf("the error shows the refresh token: %v", err)
			case c.want == "":
				if _, run := readAuth(t, files["auth.json"]); run["access_token"] != c.access || run["refresh_token"] != "" {
					t.Errorf("the run's copy: %v", run)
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
		if _, err := codexRunSignIn(context.Background(), profile, until); err == nil || o.calls.Load() != 0 {
			t.Errorf("renewed at another authority: %d, %v", o.calls.Load(), err)
		}
	})

	// The owner signs the agent in again while the node renews the old
	// sign-in: the new one stands.
	t.Run("signed in again meanwhile", func(t *testing.T) {
		profile, _ := setup(t, soon)
		again := codexAuthJSON(codexIDToken("user-1", "acct-1"), later, "owners-refresh", "acct-1", nil)
		newOpenAITokens(t, func(w http.ResponseWriter, req map[string]string) {
			write(t, filepath.Join(profile, "auth.json"), string(again))
			renewed("", later, "new-refresh")(w, req)
		})
		files, err := codexRunSignIn(context.Background(), profile, until)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(profile, "auth.json")); string(b) != string(again) {
			t.Errorf("the profile: %s", b)
		}
		if _, run := readAuth(t, files["auth.json"]); run["refresh_token"] != "" {
			t.Errorf("the run's copy: %v", run)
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
		if _, err := codexRunSignIn(context.Background(), profile, until); err == nil {
			t.Error("followed a link")
		}
	})
}
