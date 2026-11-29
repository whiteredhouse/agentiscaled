package node

import (
	"strings"
	"testing"
)

// Every runtime's prompt, for a new task and for an answer, asks for the
// result's default form only after a form the request asks for, such as one
// value or JSON, so that a caller that parses the result gets exactly that.
func TestTheResultFormYieldsToTheRequest(t *testing.T) {
	acp := &acpRuntime{}
	for name, p := range map[string]string{
		"task":               taskPrompt(taskRequest{Sender: testSender, Text: "List the agents"}),
		"answer":             taskPrompt(taskRequest{Sender: testSender, Text: "21", Session: "s"}),
		"acp with status":    acp.prompt(taskRequest{Sender: testSender, Text: "List the agents"}, true),
		"acp without status": acp.prompt(taskRequest{Sender: testSender, Text: "List the agents"}, false),
	} {
		if !strings.Contains(p, resultInstructions) {
			t.Errorf("%s: the prompt lacks the result's form:\n%s", name, p)
			continue
		}
		asked, otherwise := strings.Index(p, "give exactly that and nothing else"), strings.Index(p, "Otherwise start the result with")
		if asked < 0 || otherwise < asked {
			t.Errorf("%s: the default form does not yield to the request's:\n%s", name, p)
		}
	}
}
