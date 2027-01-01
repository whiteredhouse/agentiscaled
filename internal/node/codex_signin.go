package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
// to expire (readCodexSignIn), by asking OpenAI over its own TLS connection,
// outside any sandbox. A renewal once asked for is seen through, whatever
// becomes of the turn (startCodexRenewal).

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
// renewed; codexLastUse is how long before it the node still uses one that
// isn't renewed yet; codexRetry is how long after a renewal that failed it
// tries again while it does.
const (
	codexExpiryMargin = 10 * time.Minute
	codexLastUse      = time.Minute
	codexRetry        = time.Minute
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
// set, a ChatGPT sign-in whose access token would expire before until, with
// some margin, is renewed (startCodexRenewal). Only a caller whose access
// token no longer works waits for that; every other goes on with the one
// there is, and a later read gives the new one. An API key never renews.
//
// The owner's sign-in always wins (rule I2): it is taken in before the
// sign-in is read, and again after a renewal this call waited for, whether
// that succeeded or failed; one taken in meanwhile replaces the renewal and
// its error, and is itself renewed if it needs to be.
func readCodexSignIn(ctx context.Context, profile string, until time.Time) ([]byte, error) {
	var waited *codexRenewing
	for tries := 0; ; tries++ {
		kept, renewing, err := codexSignInAndRenewal(ctx, profile, until, waited)
		// An owner who keeps signing in gets their latest sign-in as it is.
		if err != nil || renewing == nil || tries == 3 {
			return kept, err
		}
		select {
		case <-renewing.done:
			waited = renewing
		case <-ctx.Done():
			// The renewal goes on, for the next turn.
			return nil, ctx.Err()
		}
	}
}

// codexSignInAndRenewal is one step of readCodexSignIn, with the profile's
// lock held: the sign-in as it now is, and the renewal the caller has to wait
// for first, if any. waited is the one it has waited for.
func codexSignInAndRenewal(ctx context.Context, profile string, until time.Time, waited *codexRenewing) ([]byte, *codexRenewing, error) {
	const name = "auth.json"
	path := filepath.Join(profile, name)
	unlock := lockProfile(profile)
	defer unlock()
	if _, err := takeOwnerSignIn(profile, name); err != nil {
		return nil, nil, err
	}
	kept, err := readStateFile(path)
	if err != nil || kept == nil {
		return nil, nil, err
	}
	var auth codexAuthFile
	if err := json.Unmarshal(kept, &auth); err != nil {
		return nil, nil, fmt.Errorf("the agent's Codex sign-in %s: %w", path, err)
	}
	if auth.Tokens == nil || auth.mode() != codexChatGPT || until.IsZero() {
		return kept, nil, nil
	}
	access, _ := unverifiedClaims(auth.Tokens.AccessToken)
	expires := time.Unix(access.ExpiresAt, 0)
	if access.ExpiresAt != 0 && expires.After(until.Add(codexExpiryMargin)) {
		return kept, nil, nil
	}
	if waited != nil {
		switch {
		case waited.err == nil && bytes.Equal(kept, waited.renewed):
			return kept, nil, nil
		case waited.err != nil && waited.of == sha256.Sum256(kept):
			return nil, nil, fmt.Errorf("the agent's Codex sign-in has expired and the node couldn't renew it: %w; sign the agent in again", waited.err)
		}
	}
	works := access.ExpiresAt != 0 && expires.After(time.Now().Add(codexLastUse))
	renewing, err := startCodexRenewal(ctx, path, kept, auth.Tokens, works)
	switch {
	case works:
		return kept, nil, nil
	case err != nil:
		return nil, nil, err
	}
	return kept, renewing, nil
}

// currentCodexSignIn is the sign-in that readCodexSignIn would now start
// from: what the owner gave last, taken in or not. It changes nothing and
// waits for no lock, so while the node takes one in it may still give the
// one before.
func currentCodexSignIn(profile string) ([]byte, error) {
	const name = "auth.json"
	// One that isn't whole yet is still being written.
	if b, err := readStateFile(filepath.Join(codexSignInDir(profile), name)); err != nil || b != nil && json.Valid(b) {
		return b, err
	}
	return readStateFile(filepath.Join(profile, name))
}

// codexRenewing is a renewal of one sign-in, under way until done is closed.
// The rest is set before that.
type codexRenewing struct {
	path string
	// of is the hash of the auth.json it renews.
	of   [sha256.Size]byte
	done chan struct{}
	// renewed is the auth.json with the new tokens.
	renewed []byte
	err     error
	ended   time.Time
}

// codexRenewals are the renewals under way, and those that failed, by the
// auth.json they renew. One is added and, once it ended well, removed with
// the profile's lock held, in the same step as the profile is read or
// written: no refresh token is spent twice.
var codexRenewals struct {
	sync.Mutex
	all []*codexRenewing
}

// startCodexRenewal renews kept, the profile's auth.json at path with tokens
// t, with the profile's lock held, or joins the renewal of it under way.
// While its access token works, one that failed is tried again only after
// codexRetry.
//
// The renewal runs by itself, without the lock, so nobody waits for OpenAI
// who doesn't need its answer. OpenAI spends the refresh token as it answers,
// so once asked for, a renewal is seen through, whatever becomes of ctx,
// which only starts none when it is done; the agent's stop waits for it
// (settleCodexRenewals).
func startCodexRenewal(ctx context.Context, path string, kept []byte, t *codexTokens, works bool) (*codexRenewing, error) {
	of := sha256.Sum256(kept)
	codexRenewals.Lock()
	defer codexRenewals.Unlock()
	for _, r := range codexRenewals.all {
		if r.path == path && r.of == of && (!r.isDone() || works && time.Since(r.ended) < codexRetry) {
			return r, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Those that failed before are of no more use.
	codexRenewals.all = slices.DeleteFunc(codexRenewals.all, func(r *codexRenewing) bool { return r.path == path && r.isDone() })
	r := &codexRenewing{path: path, of: of, done: make(chan struct{})}
	codexRenewals.all = append(codexRenewals.all, r)
	go func() {
		renewed, err := renewCodexSignIn(kept, t)
		unlock := lockProfile(filepath.Dir(path))
		defer unlock()
		if err == nil {
			err = keepCodexRenewal(path, kept, renewed)
		}
		if err != nil && works {
			log.Printf("the agent's Codex sign-in: %v; the access token still works, and the node tries again in %s", err, codexRetry)
		}
		codexRenewals.Lock()
		defer codexRenewals.Unlock()
		r.renewed, r.err, r.ended = renewed, err, time.Now()
		if err == nil {
			codexRenewals.all = slices.DeleteFunc(codexRenewals.all, func(o *codexRenewing) bool { return o == r })
		}
		close(r.done)
	}()
	return r, nil
}

func (r *codexRenewing) isDone() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// settleCodexRenewals waits for the renewals of profile's sign-in under way,
// each at most codexRenewalTimeout (relaySpec.settle): one the node ended
// without would lose the agent's sign-in.
func settleCodexRenewals(profile string) {
	path := filepath.Join(profile, "auth.json")
	codexRenewals.Lock()
	all := slices.Clone(codexRenewals.all)
	codexRenewals.Unlock()
	for _, r := range all {
		if r.path == path {
			<-r.done
		}
	}
}

// renewCodexSignIn has OpenAI renew kept, an auth.json with tokens t, and
// gives it with the new tokens.
func renewCodexSignIn(kept []byte, t *codexTokens) ([]byte, error) {
	renewed, err := requestCodexRenewal(t)
	if err != nil {
		return nil, err
	}
	if err := checkCodexRenewal(t, renewed); err != nil {
		return nil, err
	}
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
	return json.MarshalIndent(out, "", "  ")
}

// keepCodexRenewal puts renewed in the place of kept, the profile's file at
// path, with the profile's lock held. A sign-in of the owner's taken in
// since, or none, as when the agent was removed, stays.
func keepCodexRenewal(path string, kept, renewed []byte) error {
	now, err := readStateFile(path)
	if err == nil && bytes.Equal(now, kept) {
		err = replaceFile(path, renewed)
	}
	if err != nil {
		return fmt.Errorf("keep the agent's renewed Codex sign-in: %w", err)
	}
	return nil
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
// OpenAI's.
func requestCodexRenewal(t *codexTokens) (codexRenewal, error) {
	if p := t.Provenance; p != nil && (strings.TrimRight(p.Issuer, "/") != codexIssuer || p.ClientID != codexClientID) {
		return codexRenewal{}, fmt.Errorf("it is from %s, which the node doesn't renew", p.Issuer)
	}
	if t.RefreshToken == "" {
		return codexRenewal{}, errors.New("it has no refresh token")
	}
	ctx, cancel := context.WithTimeout(context.Background(), codexRenewalTimeout)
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
	// Access tokens name their user and workspace too, though not always.
	if old, err := unverifiedClaims(t.AccessToken); err == nil && (differ(old.Subject, access.Subject) || differ(old.Auth.AccountID, access.Auth.AccountID)) {
		return errRenewedForAnother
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
		return errRenewedForAnother
	}
	return nil
}

var errRenewedForAnother = errors.New("OpenAI renewed it for another account")

// differ says whether two claims are both there and not the same.
func differ(a, b string) bool { return a != "" && b != "" && a != b }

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
