package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// An os Codex agent's ChatGPT sign-in is the node's alone (rule I2): the
// profile's auth.json, which only the node writes, under the profile's
// lock (lockProfile). The owner's `codex login` for the agent writes the
// folder next to it (codexSignInDir), which the node takes into the
// profile whenever it reads the sign-in, so the owner's latest sign-in
// always wins over a renewal. No run and no check of the CLI gets any of it
// (codex_relay.go). The node renews the profile's sign-in itself, as it
// reads it for a turn, or for a request of one, with its access token about
// to expire (readCodexSignIn), by asking
// OpenAI over its own TLS connection, outside any sandbox. A renewal
// once asked for is seen through, whatever becomes of the turn
// (requestCodexRenewal).

// codexIssuer and codexClientID are OpenAI's sign-in issuer and Codex's
// OAuth client there, which renew a ChatGPT sign-in.
const (
	codexIssuer   = "https://auth.openai.com"
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
)

// codexTokenURL is where the node renews a sign-in; tests replace it and
// codexTokenClient.
var (
	codexTokenURL    = codexIssuer + "/oauth/token"
	codexTokenClient = &http.Client{}
)

// codexRenewalTimeout bounds a renewal, which a cancelled turn doesn't end.
const codexRenewalTimeout = 45 * time.Second

// codexExpiryMargin is how long before its expiry an access token is
// renewed; codexLastUse is how long before it the node still uses one it
// can't renew.
const (
	codexExpiryMargin = 10 * time.Minute
	codexLastUse      = time.Minute
)

// codexAuthFile is what the node reads of a Codex auth.json.
type codexAuthFile struct {
	Mode   string       `json:"auth_mode"`
	APIKey string       `json:"OPENAI_API_KEY"`
	Tokens *codexTokens `json:"tokens"`
	// Other ways to sign in, which Codex takes before a key or tokens in
	// a file without auth_mode, and the node doesn't.
	AccessToken json.RawMessage `json:"personal_access_token"`
	BedrockKey  json.RawMessage `json:"bedrock_api_key"`
	BedrockKeys json.RawMessage `json:"bedrock_access_keys"`
}

// The ways to sign in (auth_mode) the node takes.
const (
	codexAPIKey  = "apikey"
	codexChatGPT = "chatgpt"
)

// mode is how the file signs in, as Codex reads it.
func (f *codexAuthFile) mode() string {
	has := func(b json.RawMessage) bool { return len(b) > 0 && string(b) != "null" }
	switch {
	case f.Mode != "":
		return f.Mode
	case has(f.AccessToken):
		return "personalAccessToken"
	case has(f.BedrockKey), has(f.BedrockKeys):
		return "bedrock"
	case f.APIKey != "":
		return codexAPIKey
	}
	return codexChatGPT
}

type codexTokens struct {
	AccountID    string `json:"account_id"`
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	Provenance   *struct {
		Issuer   string `json:"issuer"`
		ClientID string `json:"client_id"`
	} `json:"oauth_provenance"`
}

// codexAccount is who a token is for, by its claims, and when it expires.
type codexAccount struct {
	Subject   string `json:"sub"`
	ExpiresAt int64  `json:"exp"`
	Auth      struct {
		AccountID     string `json:"chatgpt_account_id"`
		AccountUserID string `json:"chatgpt_account_user_id"`
		PlanType      string `json:"chatgpt_plan_type"`
		FedRAMP       bool   `json:"chatgpt_account_is_fedramp"`
	} `json:"https://api.openai.com/auth"`
}

// readCodexSignIn gives the auth.json of the Codex agent whose profile is
// profile as it now is, or nil when the agent isn't signed in. With until
// set, the node first renews a ChatGPT sign-in whose access token would
// expire before until; an API key never renews.
//
// The owner's sign-in always wins (rule I2): it is taken in before the
// sign-in is read, and again after each renewal, whether the renewal
// succeeded or failed; one taken in after a renewal replaces the renewal
// and its error, and is itself renewed if it needs to be.
func readCodexSignIn(ctx context.Context, profile string, until time.Time) ([]byte, error) {
	const name = "auth.json"
	path := filepath.Join(profile, name)
	unlock := lockProfile(profile)
	defer unlock()
	if _, err := takeOwnerSignIn(profile, name); err != nil {
		return nil, err
	}
	kept, err := readStateFile(path)
	for tries := 0; ; tries++ {
		if err != nil || kept == nil {
			return nil, err
		}
		var auth codexAuthFile
		if err := json.Unmarshal(kept, &auth); err != nil {
			return nil, fmt.Errorf("the agent's Codex sign-in %s: %w", path, err)
		}
		if auth.Tokens == nil || auth.mode() != codexChatGPT || until.IsZero() {
			return kept, nil
		}
		renewed, renewErr := renewCodexSignIn(ctx, path, kept, until)
		took, err := takeOwnerSignIn(profile, name)
		if err != nil {
			return nil, err
		}
		if !took {
			return renewed, renewErr
		}
		// The owner signed the agent in during the renewal: theirs stands,
		// whatever the renewal did. An owner who keeps signing in gets
		// their latest sign-in as it is.
		kept, err = readStateFile(path)
		if tries == 2 {
			until = time.Time{}
		}
	}
}

// renewCodexSignIn renews the ChatGPT sign-in kept, the profile's file at
// path, with the profile's lock held, when its access token expires before
// until with some margin, and gives the file as it then is. A sign-in it
// can't renew but whose access token still works goes as it is.
func renewCodexSignIn(ctx context.Context, path string, kept []byte, until time.Time) ([]byte, error) {
	var auth codexAuthFile
	if err := json.Unmarshal(kept, &auth); err != nil || auth.Tokens == nil {
		return kept, err
	}
	t := auth.Tokens
	access, _ := unverifiedClaims(t.AccessToken)
	expires := time.Unix(access.ExpiresAt, 0)
	if access.ExpiresAt != 0 && expires.After(until.Add(codexExpiryMargin)) {
		return kept, nil
	}
	renewed, err := requestCodexRenewal(ctx, t)
	if err == nil {
		err = checkCodexRenewal(t, renewed)
	}
	if err != nil {
		if access.ExpiresAt != 0 && expires.After(time.Now().Add(codexLastUse)) {
			log.Printf("the agent's Codex sign-in: %v; it works until %s", err, expires.Format(time.RFC3339))
			return kept, nil
		}
		return nil, fmt.Errorf("the agent's Codex sign-in has expired and the node couldn't renew it: %w; sign the agent in again", err)
	}
	// The profile's lock is held: nothing else wrote it meanwhile, and the
	// owner's new sign-in, if any, waits in its own folder.
	var out map[string]any
	if err := json.Unmarshal(kept, &out); err != nil {
		return nil, err
	}
	tokens, _ := out["tokens"].(map[string]any)
	tokens["access_token"] = renewed.AccessToken
	if renewed.IDToken != "" {
		tokens["id_token"] = renewed.IDToken
	}
	if renewed.RefreshToken != "" {
		tokens["refresh_token"] = renewed.RefreshToken
	}
	out["last_refresh"] = time.Now().UTC().Format(time.RFC3339Nano)
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := replaceFile(path, b); err != nil {
		return nil, fmt.Errorf("keep the agent's renewed Codex sign-in: %w", err)
	}
	return b, nil
}

// codexRenewal is OpenAI's answer to a renewal.
type codexRenewal struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// maxCodexRenewal bounds OpenAI's answer to a renewal.
const maxCodexRenewal = 1 << 20

// requestCodexRenewal asks OpenAI to renew the sign-in t, as Codex does:
// the node's own request, over TLS to OpenAI's sign-in, so the answer is
// OpenAI's. OpenAI spends the refresh token as it answers, so a request that
// is under way goes on when ctx is cancelled, as when the turn's task is:
// an answer nobody read would lose the agent's sign-in. A ctx already
// cancelled asks nothing.
func requestCodexRenewal(ctx context.Context, t *codexTokens) (codexRenewal, error) {
	if p := t.Provenance; p != nil && (strings.TrimRight(p.Issuer, "/") != codexIssuer || p.ClientID != codexClientID) {
		return codexRenewal{}, fmt.Errorf("it is from %s, which the node doesn't renew", p.Issuer)
	}
	if t.RefreshToken == "" {
		return codexRenewal{}, errors.New("it has no refresh token")
	}
	if err := ctx.Err(); err != nil {
		return codexRenewal{}, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexRenewalTimeout)
	defer cancel()
	body, err := json.Marshal(map[string]string{"grant_type": "refresh_token", "client_id": codexClientID, "refresh_token": t.RefreshToken})
	if err != nil {
		return codexRenewal{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, codexTokenURL, bytes.NewReader(body))
	if err != nil {
		return codexRenewal{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := codexTokenClient.Do(req)
	if err != nil {
		return codexRenewal{}, fmt.Errorf("renew it: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxCodexRenewal+1))
	if err != nil {
		return codexRenewal{}, fmt.Errorf("renew it: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// Only OpenAI's error code: the rest may echo the token.
		var e struct {
			Error any `json:"error"`
		}
		code := ""
		if json.Unmarshal(b, &e) == nil {
			switch v := e.Error.(type) {
			case string:
				code = v
			case map[string]any:
				code, _ = v["code"].(string)
			}
		}
		if !validOAuthCode(code) {
			code = ""
		}
		return codexRenewal{}, fmt.Errorf("renew it: OpenAI answered %s %s", resp.Status, code)
	}
	if len(b) > maxCodexRenewal {
		return codexRenewal{}, errors.New("renew it: OpenAI's answer is too long")
	}
	var r codexRenewal
	if err := json.Unmarshal(b, &r); err != nil {
		return codexRenewal{}, fmt.Errorf("renew it: %w", err)
	}
	return r, nil
}

// validOAuthCode reports whether code can be an OAuth error code worth
// showing: a short word of letters, digits and _.-
func validOAuthCode(code string) bool {
	return len(code) <= 64 && !strings.ContainsFunc(code, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.')
	})
}

// checkCodexRenewal checks that OpenAI renewed the sign-in t into one that
// works, for the same account: the node keeps only the agent's own.
func checkCodexRenewal(t *codexTokens, r codexRenewal) error {
	access, err := unverifiedClaims(r.AccessToken)
	if err != nil {
		return fmt.Errorf("the renewed access token: %w", err)
	}
	if access.ExpiresAt != 0 && !time.Unix(access.ExpiresAt, 0).After(time.Now()) {
		return errors.New("the renewed access token has expired")
	}
	if r.IDToken == "" {
		return nil
	}
	was, err := unverifiedClaims(t.IDToken)
	if err != nil {
		return fmt.Errorf("the agent's ID token: %w", err)
	}
	got, err := unverifiedClaims(r.IDToken)
	if err != nil {
		return fmt.Errorf("the renewed ID token: %w", err)
	}
	if got.Subject == "" || got.Subject != was.Subject || got.Auth.AccountID != was.Auth.AccountID {
		return errors.New("OpenAI renewed it for another account")
	}
	return nil
}

// afterOwnerSignInRead lets tests write a newer sign-in between
// takeOwnerSignIn's read and its claim.
var afterOwnerSignInRead = func() {}

// takeOwnerSignIn takes the sign-in the owner left in the agent's sign-in
// folder (codexSignInDir), if any, into the profile, over the profile's,
// in one step, with the profile's lock held, and says whether it took one.
// A link or anything but a regular file there is refused and stays; a file
// that isn't whole JSON yet stays for the next read.
func takeOwnerSignIn(profile, name string) (bool, error) {
	given := filepath.Join(codexSignInDir(profile), name)
	claimed := given + ".taking"
	// A sign-in claimed when the node stopped goes back first, unless the
	// owner has given a newer one.
	if _, err := os.Lstat(claimed); err == nil {
		if err := putBackSignIn(claimed, given); err != nil {
			return false, err
		}
	}
	b, err := readStateFile(given)
	if err != nil {
		return false, fmt.Errorf("the agent's new Codex sign-in %s: %w; sign it in again", given, err)
	}
	// None given, or one Codex is still writing: the next read takes it.
	if b == nil || !json.Valid(b) {
		return false, nil
	}
	afterOwnerSignInRead()
	// Claim the file by renaming it, so the owner's next sign-in can't be
	// lost, and take it only as it was read: a file that changed since is
	// a newer sign-in, which goes back for the next read unless the owner
	// has given yet another.
	//
	// Each step lasts before the next (rule I7): the claim before the
	// profile changes, else the owner's file could come back after a crash
	// and be taken again over a later renewal; the profile before the claim
	// goes; the claim's removal before any renewal.
	if err := durableRename(given, claimed); err != nil {
		return false, fmt.Errorf("take the agent's new Codex sign-in: %w", err)
	}
	now, err := readStateFile(claimed)
	if err != nil || !bytes.Equal(now, b) {
		return false, putBackSignIn(claimed, given)
	}
	if err := durableMkdirAll(profile); err != nil {
		return false, err
	}
	if err := replaceFile(filepath.Join(profile, name), b); err != nil {
		return false, fmt.Errorf("take the agent's new Codex sign-in: %w", err)
	}
	if err := durableRemove(claimed); err != nil {
		return true, fmt.Errorf("take the agent's new Codex sign-in: %w", err)
	}
	return true, nil
}

// putBackSignIn returns a claimed sign-in to the owner's file for the next read,
// unless the owner has given a newer one, which stays.
func putBackSignIn(claimed, given string) error {
	if err := durableLink(claimed, given); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("put back the agent's new Codex sign-in: %w", err)
	}
	return durableRemove(claimed)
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
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return c, errors.New("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(payload, &c)
}
