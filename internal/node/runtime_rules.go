package node

import (
	goruntime "runtime"
	"slices"

	"github.com/whiteredhouse/agentiscaled/agentrules"
)

// Rules of the runtime standard (docs/runtime-standard.md) that features of
// the node turn on by, by their IDs there.
const (
	ruleOwnConfiguration = "RT-CFG-5"
	ruleReadOnly         = "RT-CFG-6"
	ruleNoLocalFetch     = "RT-CFG-7"
	ruleNoDirectoryCode  = "RT-CFG-8"
	ruleRunToolServer    = "RT-NET-5"
	ruleLevelEnforced    = "RT-LVL-1"
	ruleWholeProcess     = "RT-LVL-2"
	ruleRunFiles         = "RT-LVL-3"
	ruleRunEnvironment   = "RT-LVL-4"
	ruleRunNetwork       = "RT-LVL-5"
	ruleRunProxy         = "RT-LVL-7"
	ruleOwnMachine       = "RT-LVL-9"
)

// levelRules are the rules of the isolation levels, which a runtime meets
// on one system and not another: the standard's status by platform says
// where each runtime stands on them, and platformRules records it.
var levelRules = []string{"RT-LVL-1", "RT-LVL-2", "RT-LVL-3", "RT-LVL-4", "RT-LVL-5", "RT-LVL-6", "RT-LVL-7", "RT-LVL-8", "RT-LVL-9"}

// platformRules are, for each runtime and system (GOOS), the level rules a
// feature needs that the runtime fully meets there, as runtimeRules are for
// the other rules: Yes in the standard's status by platform, which
// TestStandardRuntimeRules checks against this.
// Where the node refuses os and vm, the runtime meets RT-LVL-1 by that
// refusal alone. RT-LVL-9 is agentrules' to say (onOwnMachine).
var platformRules = onOwnMachine(map[string]map[string][]string{
	"codex":    {"linux": heldAtOS, "darwin": heldAtOS},
	"claude":   {"linux": heldAtOS, "darwin": heldAtOS},
	"agy":      {"linux": levelRefused, "darwin": levelRefused},
	"opencode": {"linux": levelRefused, "darwin": levelRefused},
	"grok":     {"linux": levelRefused, "darwin": levelRefused},
	"acp":      {"linux": levelRefused, "darwin": levelRefused},
})

// onOwnMachine adds RT-LVL-9 to rules for the runtimes that run on a machine
// of the agent's own (agentrules.OwnVMRuntimes).
func onOwnMachine(rules map[string]map[string][]string) map[string]map[string][]string {
	for rt, systems := range rules {
		for goos, met := range systems {
			if slices.Contains(agentrules.OwnVMRuntimes(goos), rt) {
				systems[goos] = append(slices.Clone(met), ruleOwnMachine)
			}
		}
	}
	return rules
}

var (
	// heldAtOS are the level rules a runtime the node holds at os meets.
	heldAtOS = []string{ruleLevelEnforced, ruleWholeProcess, ruleRunFiles, ruleRunEnvironment, ruleRunNetwork, ruleRunProxy}
	// levelRefused are those a runtime meets where os and vm are refused.
	levelRefused = []string{ruleLevelEnforced}
)

// channelLevelRules are what a channel task needs of the node's sandbox:
// a level enforced, around the whole process, holding the run read-only,
// with an environment and a network the node made for the run.
var channelLevelRules = []string{ruleLevelEnforced, ruleWholeProcess, ruleRunFiles, ruleRunEnvironment, ruleRunNetwork, ruleRunProxy}

// ownMachineRules are what a channel task needs in place of
// channelLevelRules when the agent runs at vm on a machine of its own
// (agentiscaled exec -own-vm): no sandbox of the node's is there, so the
// machine is the boundary, and the runtime's own settings hold the run
// read-only without one.
var ownMachineRules = []string{ruleLevelEnforced, ruleOwnMachine}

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
	"agy":      {ruleOwnConfiguration},
	"opencode": nil,
	"grok":     nil,
	"acp":      nil,
}

// channelRules are the rules a runtime meets for its isolated agents
// (-owner-config=false -network=false, at os or vm) to take a trigger
// source's events, as the standard's Features that need rules lists them.
// A Slack task runs in the agent's own directory, and the node reads the
// thread and posts the answer; a GitHub task runs in a copy of the pull
// request's repository, whose MCP servers, hooks and plugins must not
// start, and reads GitHub through tools the node gives the run. A webhook
// task runs in the agent's own directory like a Slack one, with the body
// the node read for it; nothing is posted. Every channel task runs
// read-only in the node's sandbox, or at vm on a machine of the agent's own
// (channelRulesAt).
var channelRules = map[string][]string{
	triggerSlack:   append([]string{ruleOwnConfiguration, ruleReadOnly, ruleNoLocalFetch}, channelLevelRules...),
	triggerGitHub:  append([]string{ruleOwnConfiguration, ruleReadOnly, ruleNoLocalFetch, ruleNoDirectoryCode, ruleRunToolServer}, channelLevelRules...),
	triggerWebhook: append([]string{ruleOwnConfiguration, ruleReadOnly, ruleNoLocalFetch}, channelLevelRules...),
}

// channelRulesAt are the rules a runtime meets for its agents at level to
// take source's events: channelRules at os, and at vm the same with what
// the agent's own machine takes the place of (ownMachineRules). None for a
// source without rules, or a level that takes no events.
func channelRulesAt(source, level string) []string {
	rules := channelRules[source]
	switch {
	case len(rules) == 0:
		return nil
	case level == isolationOS:
		return rules
	case level == isolationVM:
		rules = slices.DeleteFunc(slices.Clone(rules), func(r string) bool { return slices.Contains(channelLevelRules, r) })
		return append(rules, ownMachineRules...)
	}
	return nil
}

// levelSystem is the system (GOOS) whose status the node's level rules go
// by: this one. Tests pin it, so that they pass alike on every system.
var levelSystem = goruntime.GOOS

// runtimeMeets reports whether runtime rt meets every one of rules on this
// system.
func runtimeMeets(rt string, rules []string) bool {
	return runtimeMeetsOn(rt, levelSystem, rules)
}

// runtimeMeetsOn reports whether runtime rt meets every one of rules on
// the system goos: a level rule as platformRules say, any other as
// runtimeRules do.
func runtimeMeetsOn(rt, goos string, rules []string) bool {
	met, ok := runtimeRules[rt]
	if !ok {
		return false
	}
	for _, r := range rules {
		if slices.Contains(levelRules, r) {
			if !slices.Contains(platformRules[rt][goos], r) {
				return false
			}
		} else if !slices.Contains(met, r) {
			return false
		}
	}
	return true
}
