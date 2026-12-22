package node

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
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
// turn, it leaves all of the agents before it or all of those after, and
// never a node running with others than the settings have: one that can't put
// the settings back stops.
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
			// start makes the node before the change, and gives the change
			// and the agents that the node, if it runs, runs with.
			start := func(t *testing.T) (def string, change func() error, serves func() (agents []agentConfig, running bool)) {
				h, reg, def := hostNode(t)
				serves = func() (agents []agentConfig, running bool) {
					for _, r := range h.running {
						agents = append(agents, r.saved)
					}
					return agents, true
				}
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
					startedWith := s.Agents
					run := commandRunner
					commandRunner = func(ctx context.Context, command string, args ...string) ([]byte, error) {
						starts := sup.starts
						now, _ := loadSettings(def)
						if sup.failStarts = 0; tc.unserv && !reflect.DeepEqual(now.Agents, s.Agents) {
							sup.failStarts = 1
						}
						b, err := run(ctx, command, args...)
						if sup.starts > starts {
							startedWith = now.Agents
						}
						return b, err
					}
					serves = func() ([]agentConfig, bool) { return startedWith, sup.running }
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
				}, serves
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

			// runsSaved checks that a node that runs has the agents of the
			// settings, and that one that did run still does if the change
			// failed, unless what made the change stopped.
			runsSaved := func(t *testing.T, def string, after, stopped bool, serves func() ([]agentConfig, bool)) {
				t.Helper()
				if tc.inPlace && stopped || !tc.inPlace && !tc.service {
					return // it stopped, or serves what it did until it is restarted by hand
				}
				s, _ := loadSettings(def)
				if agents, running := serves(); running && !reflect.DeepEqual(agents, s.Agents) {
					t.Errorf("the node runs with %+v\nand its settings have %+v", agents, s.Agents)
				} else if !running && !after && !stopped {
					t.Error("the node was not started again")
				}
			}

			def, change, serves := start(t)
			steps := recordSteps(t)
			err := change()
			calls := slices.Clone(*steps)
			if after := whole(t, def); (err != nil) != tc.unserv || after != !tc.unserv {
				t.Fatalf("the change: %v; saved %v", err, after)
			}
			runsSaved(t, def, !tc.unserv, false, serves)
			if tc.unserv {
				asBefore(t, def)
			}
			for n := 1; n <= len(calls); n++ {
				t.Run(fmt.Sprintf("call %d (%s)", n, calls[n-1].op), func(t *testing.T) {
					def, change, serves := start(t)
					stop := stopOnSyncFailure(t)
					was := fileSteps
					failStep(t, n)
					err := runUntilStopped(change)
					fileSteps = was
					after := whole(t, def)
					if err == nil && !*stop && !after {
						t.Error("the change was reported as made and is not")
					}
					runsSaved(t, def, after, *stop, serves)
				})
			}
		})
	}
}
