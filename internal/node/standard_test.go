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

// standardStatus is the status table: a value per rule ID and runtime;
// and the status by platform: a value per level rule ID, runtime and
// system (GOOS).
type standardStatus struct {
	runtimes []string
	rows     map[string][]string
	// platforms are the columns of the status by platform, and platformRows
	// its values.
	platforms    []runtimeOn
	platformRows map[string][]string
}

// runtimeOn is a runtime on a system (GOOS).
type runtimeOn struct{ runtime, goos string }

// platformColumn reads a column of the status by platform, such as
// "codex Linux".
func platformColumn(t *testing.T, column string) runtimeOn {
	t.Helper()
	rt, system, _ := strings.Cut(column, " ")
	goos := map[string]string{"Linux": "linux", "macOS": "darwin"}[system]
	if goos == "" {
		t.Errorf("status by platform: column %q names no runtime and Linux or macOS", column)
	}
	return runtimeOn{rt, goos}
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
	status.platformRows = map[string][]string{}
	inStatus, inPlatforms := false, false
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, "## ") {
			inStatus = line == "## Status"
			inPlatforms = line == "## Status by platform"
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
		case inPlatforms && cells[0] == "ID":
			for _, c := range cells[1:] {
				status.platforms = append(status.platforms, platformColumn(t, c))
			}
		case inPlatforms && ruleID.MatchString(cells[0]):
			if _, dup := status.platformRows[cells[0]]; dup {
				t.Errorf("status by platform: %s has two rows", cells[0])
			}
			status.platformRows[cells[0]] = cells[1:]
		case inPlatforms:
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

// statusValue says whether v is a value of a status table: how far a
// runtime meets a rule.
func statusValue(v string) bool {
	return v == "Yes" || slices.ContainsFunc([]string{"Partly", "No", "Not checked", "Up to the agent"}, func(p string) bool { return strings.HasPrefix(v, p) })
}

// TestStandardStatusTable keeps the status tables whole and honest: one row
// per rule, the level rules (levelRules) in the status by platform and the
// others in the status table; one column per runtime, and in the status by
// platform per runtime on Linux and on macOS; a value that says how far
// each runtime meets the rule; and "Yes" for every runtime on the rules the
// conformance suite checks.
func TestStandardStatusTable(t *testing.T) {
	rules, status := readStandard(t)
	want := slices.Sorted(maps.Keys(runtimes))
	if !slices.Equal(slices.Sorted(slices.Values(status.runtimes)), want) {
		t.Errorf("status table runtimes %q, want %q", status.runtimes, want)
	}
	var wantPlatforms []runtimeOn
	for _, rt := range want {
		wantPlatforms = append(wantPlatforms, runtimeOn{rt, "linux"}, runtimeOn{rt, "darwin"})
	}
	byName := func(a, b runtimeOn) int { return strings.Compare(a.runtime+" "+a.goos, b.runtime+" "+b.goos) }
	slices.SortFunc(wantPlatforms, byName)
	if got := slices.SortedFunc(slices.Values(status.platforms), byName); !slices.Equal(got, wantPlatforms) {
		t.Errorf("status by platform columns %q, want each runtime on Linux and macOS", status.platforms)
	}
	other := slices.DeleteFunc(slices.Clone(rules), func(id string) bool { return slices.Contains(levelRules, id) })
	if got := slices.Sorted(maps.Keys(status.rows)); !slices.Equal(got, slices.Sorted(slices.Values(other))) {
		t.Errorf("status table rows %q, want one per rule but the level rules %q", got, other)
	}
	if got := slices.Sorted(maps.Keys(status.platformRows)); !slices.Equal(got, slices.Sorted(slices.Values(levelRules))) {
		t.Errorf("status by platform rows %q, want one per level rule %q", got, levelRules)
	}
	for _, l := range levelRules {
		if !slices.Contains(rules, l) {
			t.Errorf("levelRules has %s, which the standard does not define", l)
		}
	}
	for id, row := range status.rows {
		if len(row) != len(status.runtimes) {
			t.Errorf("status table: %s has %d values for %d runtimes", id, len(row), len(status.runtimes))
			continue
		}
		for i, v := range row {
			if !statusValue(v) {
				t.Errorf("status table: %s for %s is %q, not Yes, Partly, No, Not checked or Up to the agent", id, status.runtimes[i], v)
			}
		}
	}
	for id, row := range status.platformRows {
		if len(row) != len(status.platforms) {
			t.Errorf("status by platform: %s has %d values for %d columns", id, len(row), len(status.platforms))
			continue
		}
		for i, v := range row {
			if !statusValue(v) {
				t.Errorf("status by platform: %s for %v is %q, not Yes, Partly, No, Not checked or Up to the agent", id, status.platforms[i], v)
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
	t.Parallel()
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

// TestStandardRuntimeRules keeps runtimeRules and platformRules, the node's
// one record of which rules each runtime meets, in step with the
// standard's status tables: for every rule a feature needs, a runtime lists
// it, on a system for a level rule, exactly when the table marks it Yes for
// that runtime there. Every runtime has an entry.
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
	for _, id := range ownMachineRules {
		if !slices.Contains(tracked, id) {
			tracked = append(tracked, id)
		}
	}
	slices.Sort(tracked)
	for rt := range platformRules {
		if _, ok := runtimes[rt]; !ok {
			t.Errorf("platformRules has %s, which is no runtime", rt)
		}
	}
	for i, col := range status.platforms {
		for _, id := range tracked {
			if !slices.Contains(levelRules, id) {
				continue
			}
			row, ok := status.platformRows[id]
			if !ok {
				t.Fatalf("a feature needs %s, which the status by platform has no row for", id)
			}
			v := row[i]
			met := v == "Yes"
			if listed := slices.Contains(platformRules[col.runtime][col.goos], id); listed != met {
				t.Errorf("%s on %s: platformRules lists %s %v, but the status by platform says %q", col.runtime, col.goos, id, listed, v)
			}
		}
	}
	for i, rt := range status.runtimes {
		for _, id := range tracked {
			if slices.Contains(levelRules, id) {
				continue
			}
			row, ok := status.rows[id]
			if !ok {
				t.Fatalf("a feature needs %s, which the status table has no row for", id)
			}
			v := row[i]
			met := v == "Yes"
			if listed := slices.Contains(runtimeRules[rt], id); listed != met {
				t.Errorf("%s: runtimeRules lists %s %v, but the status table says %q", rt, id, listed, v)
			}
		}
	}
}

// TestStandardChannelEvents checks that the standard lists, for each
// channel, the rules the node holds a runtime to (channelRules).
func TestStandardChannelEvents(t *testing.T) {
	for feature, source := range map[string]string{"GitHub events": triggerGitHub, "Slack events": triggerSlack, "Webhook events": triggerWebhook} {
		if got, want := slices.Sorted(slices.Values(featureRules(t, feature))), slices.Sorted(slices.Values(channelRules[source])); !slices.Equal(got, want) {
			t.Errorf("the standard says %s need %q; the node holds runtimes to %q (channelRules)", feature, got, want)
		}
	}
	if got, want := slices.Sorted(slices.Values(featureRules(t, "Any channel on a machine of the agent's own"))), slices.Sorted(slices.Values(ownMachineRules)); !slices.Equal(got, want) {
		t.Errorf("the standard says a channel at vm needs %q; the node holds runtimes to %q (ownMachineRules)", got, want)
	}
	if len(channelRules) != len(triggerSources) {
		t.Errorf("channelRules has %d sources, the node reads %d", len(channelRules), len(triggerSources))
	}
}
