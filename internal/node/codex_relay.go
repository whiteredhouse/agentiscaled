package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	signIn: codexProviderSignIn,
	files:  []string{"auth.json"},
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
	switch mode := auth.mode(); {
	case mode == codexAPIKey && auth.APIKey != "":
		return codexKeySignIn(auth.APIKey), nil
	case mode == codexChatGPT && auth.Tokens != nil && auth.Tokens.AccessToken != "":
		return codexChatGPTSignIn(auth.Tokens)
	default:
		return nil, fmt.Errorf("the agent's Codex is signed in in a way the node can't use in its sandbox (%q): sign the agent in with ChatGPT or an API key", mode)
	}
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
		account: codexAPIKey,
		header:  http.Header{"Authorization": {"Bearer " + key}},
		routes:  codexRoutes(openAIOrigin, "/v1"),
		origins: 1,
		placeholder: func(secret string, _ time.Time) (*relayPlaceholder, error) {
			key := "agentiscale-run-" + secret
			b, err := json.Marshal(map[string]any{"auth_mode": codexAPIKey, "OPENAI_API_KEY": key})
			return &relayPlaceholder{credential: key, files: map[string][]byte{"auth.json": b}}, err
		},
		point: func(at []string) (args, env []string) {
			return []string{"-c", "openai_base_url=" + tomlString(at[0]+"/v1")}, nil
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
	account := t.AccountID
	if account == "" {
		account = id.Auth.AccountID
	}
	if account == "" {
		return nil, errors.New("the agent's Codex sign-in names no ChatGPT workspace: sign the agent in again")
	}
	routes := codexRoutes(chatGPTOrigin, "/backend-api/codex")
	const check = "/backend-api/wham/accounts/check"
	routes[check] = relayRoute{methods: []string{http.MethodGet}, upstream: chatGPTOrigin + check,
		answer: func(b []byte) ([]byte, *relayBackend, error) { return codexWorkspace(b, account) }}
	return &providerSignIn{
		account: codexChatGPT + " " + account,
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
		placeholder: func(secret string, until time.Time) (*relayPlaceholder, error) {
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
				return nil, err
			}
			b, err := json.Marshal(map[string]any{
				"auth_mode": codexChatGPT, "OPENAI_API_KEY": nil,
				"last_refresh": time.Now().UTC().Format(time.RFC3339),
				"tokens":       map[string]any{"id_token": token, "access_token": token, "refresh_token": "", "account_id": account},
			})
			return &relayPlaceholder{credential: token, files: map[string][]byte{"auth.json": b}}, err
		},
		point: func(at []string) (args, env []string) {
			return []string{"-c", "openai_base_url=" + tomlString(at[0]+"/backend-api/codex"),
				"-c", "chatgpt_base_url=" + tomlString(at[1]+"/backend-api")}, nil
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

// codexWorkspace reads ChatGPT's answer about the account's workspaces, b:
// the backend and region of the workspace account go to the relay, which
// sends the turn's requests there, as Codex would without it. Codex is told
// of that workspace alone, with no region, since the relay sees to it.
func codexWorkspace(b []byte, account string) ([]byte, *relayBackend, error) {
	type workspace struct {
		ID      string `json:"id"`
		Origin  string `json:"workspace_backend_origin"`
		Routing string `json:"account_routing_override"`
	}
	var got struct {
		Accounts json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		return nil, nil, fmt.Errorf("the workspaces: %w", err)
	}
	const anywhere = "NO_CONSTRAINT"
	told := []workspace{}
	var list []workspace
	// An older form of the answer, an object, names no backend.
	if json.Unmarshal(got.Accounts, &list) != nil {
		list = []workspace{{ID: account}}
	}
	backend := &relayBackend{host: strings.TrimPrefix(chatGPTOrigin, "https://"), header: http.Header{}}
	for _, w := range list {
		if w.ID != account {
			continue
		}
		if w.Origin != "" && w.Origin != anywhere {
			u, err := url.Parse(w.Origin)
			if err != nil || !isChatGPT(u) {
				return nil, nil, fmt.Errorf("the workspace's backend %q is not one of ChatGPT's", w.Origin)
			}
			backend.host = u.Host
		}
		switch w.Routing {
		case "", anywhere:
		case "us", "us_cr":
			backend.header.Set(accountRoutingHeader, w.Routing)
		default:
			return nil, nil, fmt.Errorf("the workspace's region %q is not one the node knows", w.Routing)
		}
		told = append(told, workspace{ID: account, Origin: chatGPTOrigin, Routing: anywhere})
	}
	out, err := json.Marshal(map[string]any{"accounts": told})
	return out, backend, err
}

// isChatGPT says whether u is the origin of ChatGPT or a host under it.
func isChatGPT(u *url.URL) bool {
	return u.Scheme == "https" && u.User == nil && u.Port() == "" && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.Fragment == "" &&
		(u.Hostname() == "chatgpt.com" || strings.HasSuffix(u.Hostname(), ".chatgpt.com"))
}
