package node

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// standardDoc is the runtime standard, whose rules the conformance suite
// checks and whose status table says where each runtime stands.
const standardDoc = "../../docs/runtime-standard.md"

// conformanceRules are the rules TestRuntimeConformance checks for every
// runtime, so the status table must mark them met for all of them.
var conformanceRules = []string{"RT-RUN-1", "RT-TURN-2", "RT-TURN-3", "RT-TURN-4"}

var ruleID = regexp.MustCompile(`\bRT-[A-Z]+-\d+\b`)

// standardStatus is the status table: a value per rule ID and runtime.
type standardStatus struct {
	runtimes []string
	rows     map[string][]string
}

// readStandard reads the rule IDs of the standard, in order, and its status
// table.
func readStandard(t *testing.T) (rules []string, status standardStatus) {
	t.Helper()
	b, err := os.ReadFile(standardDoc)
	if err != nil {
		t.Fatal(err)
	}
	status.rows = map[string][]string{}
	inStatus := false
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, "## ") {
			inStatus = line == "## Status"
			continue
		}
		if !strings.HasPrefix(line, "| ") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), " | ")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		switch {
		case inStatus && cells[0] == "ID":
			status.runtimes = cells[1:]
		case inStatus && ruleID.MatchString(cells[0]):
			if _, dup := status.rows[cells[0]]; dup {
				t.Errorf("status table: %s has two rows", cells[0])
			}
			status.rows[cells[0]] = cells[1:]
		case !inStatus && ruleID.MatchString(cells[0]):
			if slices.Contains(rules, cells[0]) {
				t.Errorf("%s is defined twice", cells[0])
			}
			rules = append(rules, cells[0])
		}
	}
	if len(rules) == 0 || len(status.rows) == 0 {
		t.Fatalf("%s has no rules or no status table", standardDoc)
	}
	return rules, status
}

// TestStandardStatusTable keeps the status table whole and honest: one row
// per rule, one column per runtime, a value that says how far each runtime
// meets the rule, and "Yes" for every runtime on the rules the conformance
// suite checks.
func TestStandardStatusTable(t *testing.T) {
	rules, status := readStandard(t)
	if want := slices.Sorted(maps.Keys(runtimes)); !slices.Equal(slices.Sorted(slices.Values(status.runtimes)), want) {
		t.Errorf("status table runtimes %q, want %q", status.runtimes, want)
	}
	if got := slices.Sorted(maps.Keys(status.rows)); !slices.Equal(got, slices.Sorted(slices.Values(rules))) {
		t.Errorf("status table rows %q, want one per rule %q", got, rules)
	}
	for id, row := range status.rows {
		if len(row) != len(status.runtimes) {
			t.Errorf("status table: %s has %d values for %d runtimes", id, len(row), len(status.runtimes))
			continue
		}
		for i, v := range row {
			if v != "Yes" && !slices.ContainsFunc([]string{"Partly", "No", "Not checked", "Up to the agent"}, func(p string) bool { return strings.HasPrefix(v, p) }) {
				t.Errorf("status table: %s for %s is %q, not Yes, Partly, No, Not checked or Up to the agent", id, status.runtimes[i], v)
			}
		}
	}
	for _, id := range conformanceRules {
		for i, v := range status.rows[id] {
			if v != "Yes" {
				t.Errorf("status table: the conformance suite checks %s, which %s passes, but the table says %q", id, status.runtimes[i], v)
			}
		}
	}
}

// TestStandardRulesTestsCite checks that every rule a test names is a rule
// of the standard.
func TestStandardRulesTestsCite(t *testing.T) {
	rules, _ := readStandard(t)
	sources, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	cited := slices.Clone(conformanceRules)
	for _, f := range sources {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		cited = append(cited, ruleID.FindAllString(string(b), -1)...)
	}
	for _, id := range cited {
		if !slices.Contains(rules, id) {
			t.Errorf("a test cites %s, which %s does not define", id, standardDoc)
		}
	}
}

// featureRules reads the rules a feature of "Features that need rules"
// needs: the rule IDs of the list item that starts with its name in bold.
func featureRules(t *testing.T, feature string) []string {
	t.Helper()
	b, err := os.ReadFile(standardDoc)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, "- **"+feature+".**") {
			return ruleID.FindAllString(line, -1)
		}
	}
	t.Fatalf("%s lists no feature %q", standardDoc, feature)
	return nil
}

// TestStandardChannelEvents keeps the trigger sources the node lets each
// runtime's agents take (triggersOf) in step with the standard: a runtime
// whose agents take a channel's events meets every rule the channel lists,
// at least in part, and a runtime that does is one whose agents take them.
func TestStandardChannelEvents(t *testing.T) {
	rules, status := readStandard(t)
	for feature, source := range map[string]string{"GitHub events": triggerGitHub, "Slack events": triggerSlack} {
		needs := featureRules(t, feature)
		if len(needs) == 0 {
			t.Fatalf("%s lists no rules", feature)
		}
		for _, id := range needs {
			if !slices.Contains(rules, id) {
				t.Fatalf("%s needs %s, which %s does not define", feature, id, standardDoc)
			}
		}
		for i, rt := range status.runtimes {
			var gaps []string
			for _, id := range needs {
				if v := status.rows[id][i]; v != "Yes" && !strings.HasPrefix(v, "Partly") {
					gaps = append(gaps, id)
				}
			}
			takes := slices.Contains(triggersOf(agentConfig{Runtime: rt, OwnConfig: true, NoNetwork: true, UID: "agent-1"}), source)
			switch {
			case takes && len(gaps) > 0:
				t.Errorf("the node lets %s agents take %s, but the status table says %s doesn't meet %s", rt, feature, rt, strings.Join(gaps, ", "))
			case !takes && len(gaps) == 0:
				t.Errorf("the status table says %s meets every rule %s need, but the node lets no %s agent take them (triggersOf)", rt, feature, rt)
			}
		}
	}
}
