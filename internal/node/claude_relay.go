package node

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"time"
)

// Claude Code through the provider relay. An os agent signs in with one line
// the node keeps for it (tokenSignIn): an API key, or the long-lived token
// `claude setup-token` makes from a subscription. In a run Claude Code takes
// its provider's address from ANTHROPIC_BASE_URL, which is the relay's, and
// a placeholder of the same kind from the variable of that kind.

const anthropicOrigin = "https://api.anthropic.com"

// claudeToken is how an os Claude Code agent signs in.
var claudeToken = &tokenSignIn{
	file:    "claude-token",
	command: []string{"setup-token"},
	standIn: claudeStandIn,
}

// Anthropic's API keys and Claude Code's long-lived tokens begin so.
const (
	claudeKeyPrefix   = "sk-ant-api03-"
	claudeTokenPrefix = "sk-ant-oat01-"
)

// isClaudeKey says whether token is an API key; anything else is taken for a
// long-lived token.
func isClaudeKey(token string) bool { return strings.HasPrefix(token, "sk-ant-api") }

// claudeStandIn is what stands in for token where Claude Code runs: a
// credential of its kind made from secret, and the variable it goes in
// (tokenSignIn.standIn).
func claudeStandIn(token, secret string) (name, credential string) {
	if isClaudeKey(token) {
		return "ANTHROPIC_API_KEY", claudeKeyPrefix + secret
	}
	return "CLAUDE_CODE_OAUTH_TOKEN", claudeTokenPrefix + secret
}

var claudeRelay = &relaySpec{signIn: claudeProviderSignIn, account: currentClaudeAccount}

// claudeRoutes are the requests of a turn: the model's answers and the size
// of what it is asked. Not files, batches, the account's settings or
// anything else.
var claudeRoutes = map[string]relayRoute{
	"/v1/messages":              {methods: []string{http.MethodPost}, upstream: anthropicOrigin + "/v1/messages"},
	"/v1/messages/count_tokens": {methods: []string{http.MethodPost}, upstream: anthropicOrigin + "/v1/messages/count_tokens"},
}

// claudeAccount is the account of a sign-in with token.
func claudeAccount(token string) string { return keyAccount("claude", token) }

// currentClaudeAccount is the account of the Claude Code agent whose profile
// is profile (relaySpec.account).
func currentClaudeAccount(profile string) (string, error) {
	token, err := readToken(profile, claudeToken)
	var unread *fs.PathError
	switch {
	case errors.As(err, &unread):
		return "", err
	case err != nil:
		return "", nil
	}
	return claudeAccount(token), nil
}

// claudeProviderSignIn is the Claude Code agent's sign-in for the relay
// (relaySpec.signIn).
func claudeProviderSignIn(_ context.Context, profile string) (*providerSignIn, error) {
	token, err := readToken(profile, claudeToken)
	if err != nil {
		return nil, err
	}
	in := &providerSignIn{
		account: claudeAccount(token),
		header:  http.Header{"Authorization": {"Bearer " + token}},
		routes:  claudeRoutes,
		origins: 1,
		placeholder: func(secret string, _ time.Time) (*relayPlaceholder, error) {
			name, credential := claudeStandIn(token, secret)
			return &relayPlaceholder{credential: credential, env: []string{name + "=" + credential}}, nil
		},
		point: func(at []string) (args, env []string) { return nil, []string{"ANTHROPIC_BASE_URL=" + at[0]} },
	}
	if isClaudeKey(token) {
		in.header = http.Header{"X-Api-Key": {token}}
	}
	return in, nil
}
