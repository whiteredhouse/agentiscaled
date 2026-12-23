package node

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Codex through the provider relay. Codex takes its provider's address from
// openai_base_url, and ChatGPT's from chatgpt_base_url, and signs in to both
// with its auth.json. In a run both addresses are the relay's and the
// auth.json is a placeholder of the shape the agent's own sign-in has: an
// API key, or a ChatGPT sign-in whose tokens are JWTs nobody signed.

// The provider's addresses, for an API key and for a ChatGPT sign-in.
const (
	openAIOrigin  = "https://api.openai.com"
	chatGPTOrigin = "https://chatgpt.com"
)

// codexRelaySince is the first Codex that takes openai_base_url. An older
// one ignores it and asks OpenAI itself, which a run's egress refuses.
const codexRelaySince = "0.115.0"

// codexRelays says whether the Codex whose --version printed version can
// use the relay. One whose version can't be read is taken at its word.
func codexRelays(version string) bool {
	var major, minor int
	fields := strings.Fields(version)
	if len(fields) == 0 {
		return true
	}
	if n, _ := fmt.Sscanf(fields[len(fields)-1], "%d.%d.", &major, &minor); n < 2 {
		return true
	}
	return major > 0 || minor >= 115
}

var codexRelay = &relaySpec{
	signIn:  codexProviderSignIn,
	account: currentCodexAccount,
	settle:  settleCodexRenewals,
	files:   []string{"auth.json"},
	// Plugins and connectors, which a run has none of, usage reports, and
	// the settings of the user's ChatGPT.
	unneeded: []string{"/backend-api/plugins/", "/backend-api/ps/", "/backend-api/codex/analytics-events/", "/backend-api/wham/settings/"},
}

// errCodexSignedOut refuses a run of an agent without a sign-in.
var errCodexSignedOut = errors.New("the agent's Codex is not signed in: sign the agent in again")

// codexProviderSignIn is the Codex agent's sign-in for the relay
// (relaySpec.signIn).
func codexProviderSignIn(ctx context.Context, profile string) (*providerSignIn, error) {
	b, err := readCodexSignIn(ctx, profile, time.Now())
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, errCodexSignedOut
	}
	var auth codexAuthFile
	if err := json.Unmarshal(b, &auth); err != nil {
		return nil, fmt.Errorf("the agent's Codex sign-in: %w", err)
	}
	account, err := auth.account()
	if err != nil {
		return nil, err
	}
	in := codexKeySignIn(auth.APIKey)
	if auth.mode() == codexChatGPT {
		if in, err = codexChatGPTSignIn(auth.Tokens); err != nil {
			return nil, err
		}
	}
	in.account = account
	return in, nil
}

// account names whose sign-in f is (providerSignIn.account), or gives why it
// is nobody's. A ChatGPT sign-in is a user's to a workspace, by the ID token
// a renewal must match (checkCodexRenewal): several users share a workspace.
// Nothing tells whose an API key is, so another key counts as another's.
func (f *codexAuthFile) account() (string, error) {
	switch mode := f.mode(); {
	case mode == codexAPIKey && f.APIKey != "":
		sum := sha256.Sum256([]byte(f.APIKey))
		return codexAPIKey + " " + hex.EncodeToString(sum[:]), nil
	case mode == codexChatGPT && f.Tokens != nil && f.Tokens.AccessToken != "":
		id, err := unverifiedClaims(f.Tokens.IDToken)
		if err != nil {
			return "", fmt.Errorf("the agent's Codex ID token: %w", err)
		}
		workspace := f.Tokens.workspace(id)
		if id.Subject == "" || workspace == "" {
			return "", errors.New("the agent's Codex sign-in names no ChatGPT user and workspace: sign the agent in again")
		}
		return fmt.Sprintf("%s %q in %q", codexChatGPT, id.Subject, workspace), nil
	default:
		return "", fmt.Errorf("the agent's Codex is signed in in a way the node can't use in its sandbox (%q): sign the agent in with ChatGPT or an API key", mode)
	}
}

// workspace is the ChatGPT workspace of the sign-in t with ID token id.
func (t *codexTokens) workspace(id codexAccount) string {
	if t.AccountID != "" {
		return t.AccountID
	}
	return id.Auth.AccountID
}

// currentCodexAccount is the account of the Codex agent whose profile is
// profile (relaySpec.account).
func currentCodexAccount(profile string) (string, error) {
	b, err := currentCodexSignIn(profile)
	if err != nil {
		return "", err
	}
	var auth codexAuthFile
	if json.Unmarshal(b, &auth) != nil {
		return "", nil
	}
	account, _ := auth.account()
	return account, nil
}

// codexRoutes are the requests of a turn under base, Codex's provider
// address: the model's answers (over a WebSocket or not), its older
// compaction of a long session, the models' settings, and the index search
// some models use for a cached web search. Not images, files, memories,
// realtime calls or anything else of the account's.
func codexRoutes(origin, base string) map[string]relayRoute {
	at := func(methods ...string) relayRoute { return relayRoute{methods: methods, atBackend: true} }
	routes := map[string]relayRoute{}
	for path, route := range map[string]relayRoute{
		"/responses":         at(http.MethodPost, http.MethodGet),
		"/responses/compact": at(http.MethodPost),
		"/models":            at(http.MethodGet),
		"/alpha/search":      at(http.MethodPost),
	} {
		route.upstream = origin + base + path
		routes[base+path] = route
	}
	return routes
}

// codexKeySignIn is a sign-in with an OpenAI API key.
func codexKeySignIn(key string) *providerSignIn {
	return &providerSignIn{
		header:  http.Header{"Authorization": {"Bearer " + key}},
		routes:  codexRoutes(openAIOrigin, "/v1"),
		origins: 1,
		placeholder: func(secret string, _ time.Time) (string, map[string][]byte, error) {
			bearer := "agentiscale-run-" + secret
			b, err := json.Marshal(map[string]any{"auth_mode": codexAPIKey, "OPENAI_API_KEY": bearer})
			return bearer, map[string][]byte{"auth.json": b}, err
		},
		args: func(at []string) []string {
			return []string{"-c", "openai_base_url=" + tomlString(at[0]+"/v1")}
		},
	}
}

// accountRoutingHeader carries the region a ChatGPT workspace is bound to.
const accountRoutingHeader = "X-Openai-Account-Routing-Override"

// codexChatGPTSignIn is a ChatGPT sign-in, with tokens the node renews.
func codexChatGPTSignIn(t *codexTokens) (*providerSignIn, error) {
	id, err := unverifiedClaims(t.IDToken)
	if err != nil {
		return nil, fmt.Errorf("the agent's Codex ID token: %w", err)
	}
	access, err := unverifiedClaims(t.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("the agent's Codex access token: %w", err)
	}
	account := t.workspace(id)
	routes := codexRoutes(chatGPTOrigin, "/backend-api/codex")
	// Codex asks for its workspace's backend and region too. The relay sees
	// to both, so it is told of none.
	const check = "/backend-api/wham/accounts/check"
	told, err := json.Marshal(map[string]any{"accounts": []codexWorkspace{{ID: account, Origin: chatGPTOrigin, Routing: codexAnywhere}}})
	if err != nil {
		return nil, err
	}
	routes[check] = relayRoute{methods: []string{http.MethodGet}, answer: told}
	return &providerSignIn{
		backend: &relayLookup{url: chatGPTOrigin + check, read: func(b []byte) (*relayBackend, error) { return codexBackend(b, account) }},
		header: http.Header{
			"Authorization":      {"Bearer " + t.AccessToken},
			"Chatgpt-Account-Id": {account},
			accountRoutingHeader: nil,
		},
		routes: routes,
		// Codex sends its requests to the backend it finds for the
		// workspace, over https alone, when its two addresses have one
		// origin, and to openai_base_url when they don't.
		origins: 2,
		placeholder: func(secret string, until time.Time) (string, map[string][]byte, error) {
			auth := map[string]any{"chatgpt_account_id": account}
			for k, v := range map[string]string{"chatgpt_plan_type": id.Auth.PlanType, "chatgpt_account_user_id": access.Auth.AccountUserID} {
				if v != "" {
					auth[k] = v
				}
			}
			if id.Auth.FedRAMP {
				auth["chatgpt_account_is_fedramp"] = true
			}
			// Good well past the turn, else Codex would try to renew it.
			token, err := unsignedJWT(map[string]any{"exp": until.Add(24 * time.Hour).Unix(), "https://api.openai.com/auth": auth}, secret)
			if err != nil {
				return "", nil, err
			}
			b, err := json.Marshal(map[string]any{
				"auth_mode": codexChatGPT, "OPENAI_API_KEY": nil,
				"last_refresh": time.Now().UTC().Format(time.RFC3339),
				"tokens":       map[string]any{"id_token": token, "access_token": token, "refresh_token": "", "account_id": account},
			})
			return token, map[string][]byte{"auth.json": b}, err
		},
		args: func(at []string) []string {
			return []string{"-c", "openai_base_url=" + tomlString(at[0]+"/backend-api/codex"),
				"-c", "chatgpt_base_url=" + tomlString(at[1]+"/backend-api")}
		},
	}, nil
}

// unsignedJWT is a JWT of claims with secret where its signature would be.
func unsignedJWT(claims map[string]any, secret string) (string, error) {
	b, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	e := base64.RawURLEncoding
	return e.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + e.EncodeToString(b) + "." + e.EncodeToString([]byte(secret)), nil
}

// codexWorkspace is what ChatGPT says of one of the user's workspaces: the
// backend and the region its requests are bound to, or codexAnywhere.
type codexWorkspace struct {
	ID      string `json:"id"`
	Origin  string `json:"workspace_backend_origin"`
	Routing string `json:"account_routing_override"`
}

const codexAnywhere = "NO_CONSTRAINT"

// codexBackend finds in ChatGPT's answer about the user's workspaces, b,
// where the requests of the workspace account go. As in Codex, an answer
// that doesn't say it for that workspace is an error: a workspace bound to a
// region must not have its requests sent elsewhere for want of an answer.
func codexBackend(b []byte, account string) (*relayBackend, error) {
	var got struct {
		Accounts json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		return nil, fmt.Errorf("the workspaces: %w", err)
	}
	var list []codexWorkspace
	// An older form of the answer, an object, names no backend.
	if err := json.Unmarshal(got.Accounts, &list); err != nil {
		return nil, errors.New("the answer has no list of workspaces")
	}
	list = slices.DeleteFunc(list, func(w codexWorkspace) bool { return w.ID != account })
	if len(list) != 1 {
		return nil, fmt.Errorf("the answer names the agent's workspace %d times", len(list))
	}
	w := list[0]
	backend := &relayBackend{host: strings.TrimPrefix(chatGPTOrigin, "https://"), header: http.Header{}}
	if w.Origin != codexAnywhere {
		u, err := url.Parse(w.Origin)
		if err != nil || !isChatGPT(u) {
			return nil, fmt.Errorf("the workspace's backend %q is not one of ChatGPT's", w.Origin)
		}
		backend.host = u.Host
	}
	switch w.Routing {
	case codexAnywhere:
	case "us", "us_cr":
		backend.header.Set(accountRoutingHeader, w.Routing)
	default:
		return nil, fmt.Errorf("the workspace's region %q is not one the node knows", w.Routing)
	}
	return backend, nil
}

// isChatGPT says whether u is the origin of ChatGPT or a host under it.
func isChatGPT(u *url.URL) bool {
	return u.Scheme == "https" && u.User == nil && u.Port() == "" && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.Fragment == "" &&
		(u.Hostname() == "chatgpt.com" || strings.HasSuffix(u.Hostname(), ".chatgpt.com"))
}
