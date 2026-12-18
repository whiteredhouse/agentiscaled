package node

import "slices"

// Rules of the runtime standard (docs/runtime-standard.md) that features of
// the node turn on by, by their IDs there.
const (
	ruleOwnConfiguration = "RT-CFG-5"
	ruleReadOnly         = "RT-CFG-6"
	ruleNoLocalFetch     = "RT-CFG-7"
	ruleNoDirectoryCode  = "RT-CFG-8"
	ruleRunToolServer    = "RT-NET-5"
)

// runtimeRules are, for each runtime, the rules a feature needs that it
// fully meets: Yes in the standard's status table, which says why any other
// value isn't and which TestStandardRuntimeRules checks against this. Partly
// is not enough: these rules keep what strangers write from reaching what
// the owner has, and a part met is a way in.
// This is the one place that says what a runtime can be trusted with: a
// feature asks runtimeMeets, never a runtime's name.
var runtimeRules = map[string][]string{
	"codex":    {ruleOwnConfiguration, ruleReadOnly, ruleNoLocalFetch, ruleNoDirectoryCode, ruleRunToolServer},
	"claude":   {ruleOwnConfiguration, ruleReadOnly, ruleNoLocalFetch, ruleNoDirectoryCode, ruleRunToolServer},
	"agy":      {ruleOwnConfiguration, ruleNoLocalFetch},
	"opencode": nil,
	"grok":     nil,
	"acp":      nil,
}

// channelRules are the rules a runtime meets for its isolated agents
// (-owner-config=false -network=false) to take a trigger source's events,
// as the standard's Features that need rules lists them. A Slack task runs
// in the agent's own directory, and the node reads the thread and posts the
// answer; a GitHub task runs in a copy of the pull request's repository,
// whose MCP servers, hooks and plugins must not start, and reads GitHub
// through tools the node gives the run.
var channelRules = map[string][]string{
	triggerSlack:  {ruleOwnConfiguration, ruleReadOnly, ruleNoLocalFetch},
	triggerGitHub: {ruleOwnConfiguration, ruleReadOnly, ruleNoLocalFetch, ruleNoDirectoryCode, ruleRunToolServer},
}

// runtimeMeets reports whether runtime rt meets every one of rules.
func runtimeMeets(rt string, rules []string) bool {
	met, ok := runtimeRules[rt]
	if !ok {
		return false
	}
	for _, r := range rules {
		if !slices.Contains(met, r) {
			return false
		}
	}
	return true
}
