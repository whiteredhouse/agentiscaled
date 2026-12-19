package node

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/golang-jwt/jwt/v5"
)

// openAISignIn signs ID tokens as OpenAI's sign-in would, with keys it
// serves where codexVerifier fetches them.
type openAISignIn struct {
	key, other *rsa.PrivateKey
}

func newOpenAIStandIn(t *testing.T) *openAISignIn {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &openAISignIn{key: key, other: other}
	b64 := base64.RawURLEncoding.EncodeToString
	jwks, _ := json.Marshal(map[string]any{"keys": []any{map[string]string{
		"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
		"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
	}}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(jwks) }))
	t.Cleanup(srv.Close)
	prev := codexVerifier
	codexVerifier = func() *oidc.IDTokenVerifier {
		return oidc.NewVerifier(codexIssuer, oidc.NewRemoteKeySet(context.Background(), srv.URL), &oidc.Config{ClientID: codexClientID, SupportedSigningAlgs: []string{oidc.RS256}})
	}
	t.Cleanup(func() { codexVerifier = prev })
	return s
}

// idToken is an ID token for sub and account, issued at iat, signed with
// key (the stand-in's own when nil).
func (s *openAISignIn) idToken(t *testing.T, key *rsa.PrivateKey, sub, account string, iat time.Time) string {
	t.Helper()
	if key == nil {
		key = s.key
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": codexIssuer, "aud": []string{codexClientID}, "sub": sub,
		"iat": iat.Unix(), "exp": iat.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account},
	})
	tok.Header["kid"] = "k1"
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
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

// TestCodexSignInCopiedBack: a sign-in a run refreshed goes back to the
// agent's profile only with a new ID token OpenAI signed, for the same
// account, newer than the profile's; only its tokens go, never anything
// else the run wrote.
func TestCodexSignInCopiedBack(t *testing.T) {
	s := newOpenAIStandIn(t)
	now := time.Now()
	kept := codexAuthJSON(s.idToken(t, nil, "user-1", "acct-1", now.Add(-time.Minute)), "old-access", "old-refresh", "acct-1", map[string]any{"auth_mode": "chatgpt"})
	setup := func(t *testing.T, ran []byte) (profile, state string) {
		profile, state = t.TempDir(), t.TempDir()
		write(t, filepath.Join(profile, "auth.json"), string(kept))
		if ran != nil {
			write(t, filepath.Join(state, "auth.json"), string(ran))
		}
		return profile, state
	}
	profileAuth := func(t *testing.T, profile string) []byte {
		b, err := os.ReadFile(filepath.Join(profile, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("refreshed", func(t *testing.T) {
		fresh := s.idToken(t, nil, "user-1", "acct-1", now)
		profile, state := setup(t, codexAuthJSON(fresh, "new-access", "new-refresh", "acct-1", map[string]any{"OPENAI_API_KEY": "sk-run", "auth_mode": "apikey", "planted": true}))
		if err := keepCodexSignIn(context.Background(), profile, state); err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		json.Unmarshal(profileAuth(t, profile), &got)
		tokens := got["tokens"].(map[string]any)
		if tokens["id_token"] != fresh || tokens["access_token"] != "new-access" || tokens["refresh_token"] != "new-refresh" {
			t.Errorf("tokens %v", tokens)
		}
		if got["OPENAI_API_KEY"] != nil || got["auth_mode"] != "chatgpt" || got["planted"] != nil {
			t.Errorf("the run's other fields got in: %v", got)
		}
		if fi, _ := os.Stat(filepath.Join(profile, "auth.json")); fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", fi.Mode())
		}
	})

	for _, c := range []struct {
		what string
		ran  func() []byte
		want string // "" for nothing to copy, no error
	}{
		{"unchanged", func() []byte { return kept }, ""},
		{"an API key's sign-in", func() []byte { return []byte(`{"OPENAI_API_KEY":"sk-x"}`) }, ""},
		{"another account", func() []byte {
			return codexAuthJSON(s.idToken(t, nil, "user-2", "acct-2", now), "a", "r", "acct-2", nil)
		}, "another account"},
		{"another workspace", func() []byte {
			return codexAuthJSON(s.idToken(t, nil, "user-1", "acct-2", now), "a", "r", "acct-2", nil)
		}, "another account"},
		{"an account id unlike its token's", func() []byte {
			return codexAuthJSON(s.idToken(t, nil, "user-1", "acct-1", now), "a", "r", "acct-9", nil)
		}, "names another account"},
		{"not signed by OpenAI", func() []byte {
			return codexAuthJSON(s.idToken(t, s.other, "user-1", "acct-1", now), "a", "r", "acct-1", nil)
		}, "signed by OpenAI"},
		{"expired", func() []byte {
			return codexAuthJSON(s.idToken(t, nil, "user-1", "acct-1", now.Add(-2*time.Hour)), "a", "r", "acct-1", nil)
		}, "signed by OpenAI"},
		{"older than the profile's", func() []byte {
			return codexAuthJSON(s.idToken(t, nil, "user-1", "acct-1", now.Add(-30*time.Minute)), "a", "r", "acct-1", nil)
		}, "not newer"},
		{"new tokens without a new ID token", func() []byte {
			var k codexAuthFile
			json.Unmarshal(kept, &k)
			return codexAuthJSON(k.Tokens.IDToken, "a", "r", "acct-1", nil)
		}, "without a new ID token"},
	} {
		t.Run(c.what, func(t *testing.T) {
			profile, state := setup(t, c.ran())
			err := keepCodexSignIn(context.Background(), profile, state)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("error %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("got %v, want it to say %q", err, c.want)
			}
			if string(profileAuth(t, profile)) != string(kept) {
				t.Error("the profile's sign-in changed")
			}
		})
	}

	t.Run("a link", func(t *testing.T) {
		profile, state := setup(t, nil)
		elsewhere := filepath.Join(t.TempDir(), "auth.json")
		write(t, elsewhere, string(codexAuthJSON(s.idToken(t, nil, "user-1", "acct-1", now), "a", "r", "acct-1", nil)))
		if err := os.Symlink(elsewhere, filepath.Join(state, "auth.json")); err != nil {
			t.Fatal(err)
		}
		if err := keepCodexSignIn(context.Background(), profile, state); err == nil {
			t.Error("followed a link")
		}
		if string(profileAuth(t, profile)) != string(kept) {
			t.Error("the profile's sign-in changed")
		}
	})
}
