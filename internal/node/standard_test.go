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
// needs: the rule IDs of the first sentence after its name, in bold, that
// starts the feature's list item. The rest of the item explains.
func featureRules(t *testing.T, feature string) []string {
	t.Helper()
	b, err := os.ReadFile(standardDoc)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "- **"+feature+".**"); ok {
			first, _, _ := strings.Cut(rest, ". ")
			return ruleID.FindAllString(first, -1)
		}
	}
	t.Fatalf("%s lists no feature %q", standardDoc, feature)
	return nil
}

// TestStandardRuntimeRules keeps runtimeRules, the node's one record of
// which rules each runtime meets, in step with the standard's status table:
// for every rule a feature needs, a runtime lists it exactly when the
// table marks it Yes or Partly for that runtime. Every runtime has an entry.
func TestStandardRuntimeRules(t *testing.T) {
	_, status := readStandard(t)
	if got, want := slices.Sorted(maps.Keys(runtimeRules)), slices.Sorted(maps.Keys(runtimes)); !slices.Equal(got, want) {
		t.Errorf("runtimeRules has %q, want an entry for each runtime %q", got, want)
	}
	var tracked []string
	for _, rules := range channelRules {
		for _, id := range rules {
			if !slices.Contains(tracked, id) {
				tracked = append(tracked, id)
			}
		}
	}
	slices.Sort(tracked)
	for i, rt := range status.runtimes {
		for _, id := range tracked {
			row, ok := status.rows[id]
			if !ok {
				t.Fatalf("a feature needs %s, which the status table has no row for", id)
			}
			v := row[i]
			met := v == "Yes" || strings.HasPrefix(v, "Partly")
			if listed := slices.Contains(runtimeRules[rt], id); listed != met {
				t.Errorf("%s: runtimeRules lists %s %v, but the status table says %q", rt, id, listed, v)
			}
		}
	}
}

// TestStandardChannelEvents checks that the standard lists, for each
// channel, the rules the node holds a runtime to (channelRules).
func TestStandardChannelEvents(t *testing.T) {
	for feature, source := range map[string]string{"GitHub events": triggerGitHub, "Slack events": triggerSlack} {
		if got, want := slices.Sorted(slices.Values(featureRules(t, feature))), slices.Sorted(slices.Values(channelRules[source])); !slices.Equal(got, want) {
			t.Errorf("the standard says %s need %q; the node holds runtimes to %q (channelRules)", feature, got, want)
		}
	}
	if len(channelRules) != len(triggerSources) {
		t.Errorf("channelRules has %d sources, the node reads %d", len(channelRules), len(triggerSources))
	}
}
