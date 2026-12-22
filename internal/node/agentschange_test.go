package node

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Rule I7: a change of the agents that replaces a definition, removes an
// agent and adds one whose ID an earlier agent left drained is one change,
// whoever applies it: the running node in place, or the command for a node
// restarted by hand or by its service; and whether the node then serves it
// or not. Stopped or failing at each of its calls to the operating system in
// turn, it leaves all of the agents before it or all of those after.
func TestAgentsChangeIsWhole(t *testing.T) {
	poems := strings.Replace(codexAgentFile, "You write docs.", "You write poems.", 1)
	for _, tc := range []struct {
		name            string
		inPlace, unserv bool // unserv: the node can't serve the change
		service         bool
	}{
		{name: "in place", inPlace: true},
		{name: "in place, not served", inPlace: true, unserv: true},
		{name: "restarted by hand"},
		{name: "service", service: true},
		{name: "service, not started", service: true, unserv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// start makes the node before the change, and gives the change.
			start := func(t *testing.T) (def string, change func() error) {
				h, reg, def := hostNode(t)
				old, err := saveDefinition(def, "two", writeDefinition(t, t.TempDir(), "role.toml", codexAgentFile))
				if err != nil {
					t.Fatal(err)
				}
				changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Definition = old; return a })
				if _, err := reloadSaved(t, h, false); err != nil {
					t.Fatal(err)
				}
				pendingAgents.Delete(def)
				if err := saveDrain(def, "three", drainMark{Since: time.Now()}); err != nil {
					t.Fatal(err)
				}
				s, _ := loadSettings(def)
				if tc.service {
					s.Foreground = false
					writeSettings(t, def, s)
					sup := installTestSupervisor(t, def, true)
					if tc.unserv {
						sup.failStarts = 1
					}
				} else if tc.unserv {
					reg.refuse = []string{"three"}
				}
				source := writeDefinition(t, t.TempDir(), "role.toml", poems)
				two, three := s.Agents[1], s.Agents[0]
				two.Definition = definitionCopyFor(t, def, "two", source)
				three.Name, three.ID, three.UID = "three", "three", newAgentUID()
				agents := []agentConfig{two, three}
				definitions := map[string]string{"two": source}
				return def, func() error {
					if tc.inPlace {
						_, err := h.reload(reloadRequest{Agents: agents, Definitions: definitions, Base: agentsRevision(s.Agents), Force: true})
						return err
					}
					_, err := saveAndRestart(t.Context(), agentEdit{dataDir: def, saved: s, agents: agents, definitions: definitions, force: true}, io.Discard)
					return err
				}
			}
			// whole checks that the files are those before the change or
			// those after it, as the settings say, and gives which.
			whole := func(t *testing.T, def string) (after bool) {
				t.Helper()
				s, err := loadSettings(def)
				if err != nil {
					t.Fatal(err)
				}
				var names []string
				content := ""
				for _, a := range s.Agents {
					names = append(names, a.Name)
					if a.Name == "two" {
						b, err := os.ReadFile(definitionCopy(def, "two", a.Definition))
						if err != nil {
							t.Errorf("the definition the settings name: %v", err)
						}
						content = string(b)
					}
				}
				drained := loadDrain(drainPath(def, "three")) != nil
				switch {
				case slices.Equal(names, []string{"one", "two"}) && content == codexAgentFile:
					return false
				case slices.Equal(names, []string{"two", "three"}) && content == poems && !drained:
					return true
				}
				t.Errorf("agents %q, three drained %v, two with definition\n%s", names, drained, content)
				return false
			}
			// asBefore checks what a change that failed must put back beside.
			asBefore := func(t *testing.T, def string) {
				t.Helper()
				if loadDrain(drainPath(def, "three")) == nil {
					t.Error("the drain was not put back")
				}
				if copies, _ := filepath.Glob(filepath.Join(agentStateDir(def, "two"), "definition*")); len(copies) != 1 {
					t.Errorf("copies: %q", copies)
				}
			}

			def, change := start(t)
			steps := recordSteps(t)
			err := change()
			calls := slices.Clone(*steps)
			if after := whole(t, def); (err != nil) != tc.unserv || after != !tc.unserv {
				t.Fatalf("the change: %v; saved %v", err, after)
			}
			if tc.unserv {
				asBefore(t, def)
			}
			for n := 1; n <= len(calls); n++ {
				t.Run(fmt.Sprintf("call %d (%s)", n, calls[n-1].op), func(t *testing.T) {
					def, change := start(t)
					stop := stopOnSyncFailure(t)
					was := fileSteps
					failStep(t, n)
					err := runUntilStopped(change)
					fileSteps = was
					after := whole(t, def)
					if err == nil && !*stop && !after {
						t.Error("the change was reported as made and is not")
					}
				})
			}
		})
	}
}
