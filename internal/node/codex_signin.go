package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// An os Codex agent's ChatGPT sign-in refreshes during a run, in the
// task's copy of auth.json, and spends the refresh token the profile still
// holds. The node copies a refreshed sign-in back to the profile only when
// OpenAI's signed ID token says it is the same account's, newer than the
// profile's (RT-LVL-8). Anything else a run writes there stays in its
// task's copy.

// codexIssuer and codexClientID are OpenAI's sign-in issuer and Codex's
// OAuth client there, which a refreshed ID token must name.
const (
	codexIssuer   = "https://auth.openai.com"
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
)

// codexVerifier checks an ID token's signature, issuer, audience and
// expiry. OpenAI's keys are fetched when first needed and kept.
var codexVerifier = sync.OnceValue(func() *oidc.IDTokenVerifier {
	keys := oidc.NewRemoteKeySet(context.Background(), codexIssuer+"/.well-known/jwks.json")
	return oidc.NewVerifier(codexIssuer, keys, &oidc.Config{ClientID: codexClientID, SupportedSigningAlgs: []string{oidc.RS256}})
})

// codexAuthFile is what the node reads of a Codex auth.json.
type codexAuthFile struct {
	Tokens *struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
	LastRefresh string `json:"last_refresh"`
}

// codexAccount is who an ID token is for, by its claims.
type codexAccount struct {
	Subject  string `json:"sub"`
	IssuedAt int64  `json:"iat"`
	Auth     struct {
		AccountID string `json:"chatgpt_account_id"`
	} `json:"https://api.openai.com/auth"`
}

// keepCodexSignIn copies the sign-in a run refreshed in state's auth.json
// back to profile's, if it is one; nil when there was nothing to copy.
func keepCodexSignIn(ctx context.Context, profile, state string) error {
	const name = "auth.json"
	ran, err := readStateFile(filepath.Join(state, name))
	if err != nil || ran == nil {
		return err
	}
	kept, err := readStateFile(filepath.Join(profile, name))
	if err != nil || kept == nil {
		return err
	}
	if bytes.Equal(ran, kept) {
		return nil
	}
	var r, k codexAuthFile
	if json.Unmarshal(ran, &r) != nil || json.Unmarshal(kept, &k) != nil || r.Tokens == nil || k.Tokens == nil {
		// An API key's sign-in, or not one the node reads: nothing
		// refreshed.
		return nil
	}
	if r.Tokens.RefreshToken == k.Tokens.RefreshToken && r.Tokens.IDToken == k.Tokens.IDToken && r.Tokens.AccessToken == k.Tokens.AccessToken {
		return nil
	}
	if r.Tokens.IDToken == k.Tokens.IDToken {
		return errors.New("the run's sign-in changed without a new ID token, so it can't be checked: not kept")
	}
	if r.Tokens.RefreshToken == "" || r.Tokens.AccessToken == "" {
		return errors.New("the run's sign-in lacks a token: not kept")
	}
	idt, err := codexVerifier().Verify(ctx, r.Tokens.IDToken)
	if err != nil {
		return fmt.Errorf("the run's sign-in has no ID token signed by OpenAI: not kept: %w", err)
	}
	var got codexAccount
	if err := idt.Claims(&got); err != nil {
		return fmt.Errorf("the run's ID token: not kept: %w", err)
	}
	// The profile's token is the node's own, from the owner's sign-in;
	// it may have expired, so only its claims are read.
	was, err := unverifiedClaims(k.Tokens.IDToken)
	if err != nil {
		return fmt.Errorf("the agent's kept ID token: %w", err)
	}
	switch {
	case got.Subject == "" || got.Subject != was.Subject || got.Auth.AccountID != was.Auth.AccountID:
		return errors.New("the run's sign-in is another account's: not kept")
	case r.Tokens.AccountID != got.Auth.AccountID:
		return errors.New("the run's sign-in names another account than its ID token: not kept")
	case got.IssuedAt <= was.IssuedAt:
		return errors.New("the run's sign-in is not newer than the agent's: not kept")
	}
	// The node writes the profile's file anew from its own, with only the
	// checked tokens changed: nothing else the run wrote gets in.
	var out map[string]any
	if err := json.Unmarshal(kept, &out); err != nil {
		return err
	}
	tokens, _ := out["tokens"].(map[string]any)
	if tokens == nil {
		return errors.New("the agent's kept sign-in has no tokens")
	}
	tokens["id_token"] = r.Tokens.IDToken
	tokens["access_token"] = r.Tokens.AccessToken
	tokens["refresh_token"] = r.Tokens.RefreshToken
	tokens["account_id"] = r.Tokens.AccountID
	out["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(profile, name), b)
}

// readStateFile is the regular file at path, not followed through a link
// and at most maxStateFile bytes, or nil when there is none.
func readStateFile(path string) ([]byte, error) {
	f, err := openNoFollow(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxStateFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxStateFile {
		return nil, fmt.Errorf("%s is over %d bytes", path, maxStateFile)
	}
	return b, nil
}

// unverifiedClaims reads a JWT's claims without checking it.
func unverifiedClaims(jwt string) (codexAccount, error) {
	var c codexAccount
	parts := bytes.Split([]byte(jwt), []byte("."))
	if len(parts) != 3 {
		return c, errors.New("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(string(parts[1]))
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(payload, &c)
}

// replaceFile puts b at path in one step, readable only by the node's
// user.
func replaceFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
