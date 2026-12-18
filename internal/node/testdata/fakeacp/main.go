package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/checkprompt"
)

// The runtime check's prompts.
const (
	checkDoneTask     = checkprompt.Done
	checkQuestionTask = checkprompt.Question
	checkAnswer       = checkprompt.Answer
	checkLongTask     = checkprompt.Long
)

// The fake ACP agent for internal/node's acp runtime tests.
func main() { fakeACPAgent(os.Args[1:]) }

// fakeACPAgent is an agent that speaks ACP on stdio, for the tests of the
// acp runtime. Its flags say what it declares; each prompt asks for a
// permission, reports a step and a plan, and then:
//   - with -final-file, ends the turn with that file's text
//   - with ASK-ME or runtime check's question task in it, asks a question
//   - with SLOW or runtime check's long task in it, waits for session/cancel
//   - else answers with what it saw: its environment, MCP servers, the
//     permission's outcome and whether the prompt asked for JSON.
func fakeACPAgent(args []string) {
	fs := flag.NewFlagSet("fake-acp", flag.ExitOnError)
	policies := fs.String("policies", "", "declared policies, comma-separated")
	status := fs.Bool("status", false, "end turns with _meta.agentiscale.status")
	load := fs.Bool("load", false, "declare loadSession")
	http := fs.Bool("http", false, "declare mcpCapabilities.http")
	noMeta := fs.Bool("no-meta", false, "declare no _meta.agentiscale")
	contract := fs.Int("contract", 1, "declared contract")
	authRequired := fs.Bool("auth-required", false, "refuse session/new as not signed in")
	ignoreCancel := fs.Bool("ignore-cancel", false, "never end a cancelled turn")
	rejectAlwaysOnly := fs.Bool("reject-always-only", false, "offer only allow_once and reject_always")
	big := fs.Bool("big", false, "send a result over the size limit, then a small chunk")
	fail := fs.Bool("fail", false, "answer session/prompt with an error, and log a secret to stderr")
	stopReading := fs.Bool("stop-reading", false, "read nothing after session/new")
	hang := fs.Bool("hang", false, "never answer session/prompt")
	closeStdin := fs.Bool("close-stdin", false, "close stdin after session/new, keeping stdout open")
	badStatus := fs.Bool("bad-status", false, "end turns with a status that is not done or needs_input")
	badStop := fs.Bool("bad-stop", false, "end turns with a token-shaped stop reason")
	checkMode := fs.String("check-mode", "", "behavior to exercise during runtime check")
	permAfterCancel := fs.Bool("perm-after-cancel", false, "on cancel, ask for a permission and log its outcome to stderr")
	models := fs.String("models", "", "list a select option of these values (comma-separated, + for a space, the first current) in session/new and session/load")
	modelOption := fs.String("model-option", "model", "the id of that option, which is of category model only when it is model")
	modelCategory := fs.String("model-category", "", "the category of that option (default: model for the id model, else thought_level)")
	loadReport := fs.Bool("load-report", false, "report the configuration by config_option_update in session/load, and answer it with no configOptions (with -empty-options, an empty list)")
	emptyOptions := fs.Bool("empty-options", false, "answer session/new and session/load with an empty configOptions list")
	blindModel := fs.Bool("blind-model", false, "list no configuration options, but take any model by session/set_config_option of model")
	ignoreModel := fs.Bool("ignore-model", false, "answer session/set_config_option with success but keep the model")
	earlyReport := fs.Bool("early-report", false, "report the configuration as it is (config_option_update) right before answering session/load and session/set_config_option")
	fallback := fs.String("fallback", "", "fall back to the first model by config_option_update: in-turn, once a prompt comes; after-turn, right after answering one")
	tool := fs.String("tool", "", "on SLOW, start a tool in a process group of its own and write its PID to this file")
	toolStops := fs.String("tool-stops", "", "with -tool: the tool takes a second and a half to stop on SIGTERM, then writes \"stopped\" to this file")
	exitDelay := fs.Duration("exit-delay", 0, "once stdin closes, wait this long before exiting")
	finalFile := fs.String("final-file", "", "end every turn with this file's text as the agent's last message, as it stands")
	record := fs.String("record", "", "append each prompt's process ID and session to this file")
	lastPrompt := fs.String("last-prompt", "", "write each prompt's text to this file")
	envFile := fs.String("env-file", "", "write the agent's environment to this file, one variable a line")
	fs.Parse(args)
	if *envFile != "" {
		if err := os.WriteFile(*envFile, []byte(strings.Join(os.Environ(), "\n")+"\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	// model is the session's model; a new process starts at the first.
	var values []string
	if *models != "" {
		// A + stands for a space, which the node's command line splits at.
		values = strings.Split(strings.ReplaceAll(*models, "+", " "), ",")
	}
	model := ""
	if len(values) > 0 {
		model = values[0]
	}
	// modelMu guards model, which a turn's goroutine changes on fallback.
	var modelMu sync.Mutex
	getModel := func() string {
		modelMu.Lock()
		defer modelMu.Unlock()
		return model
	}
	setModel := func(m string) {
		modelMu.Lock()
		model = m
		modelMu.Unlock()
	}
	configOptions := func() []any {
		category := "thought_level"
		if *modelOption == "model" {
			category = "model"
		}
		if *modelCategory != "" {
			category = *modelCategory
		}
		var options []map[string]string
		for _, v := range values {
			options = append(options, map[string]string{"value": v, "name": strings.ToUpper(v)})
		}
		// The values come in a group, which the node must look into.
		return []any{
			map[string]any{"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": "code", "options": []map[string]string{{"value": "code", "name": "Code"}}},
			map[string]any{"id": *modelOption, "name": "Model", "category": category, "type": "select", "currentValue": getModel(),
				"options": []any{map[string]any{"group": "all", "name": "All", "options": options}}},
		}
	}
	setup := func(sessionID string) map[string]any {
		res := map[string]any{}
		if sessionID != "" {
			res["sessionId"] = sessionID
		}
		if *models != "" {
			res["configOptions"] = configOptions()
		}
		if *emptyOptions {
			res["configOptions"] = []any{}
		}
		return res
	}

	var mu sync.Mutex
	out := json.NewEncoder(os.Stdout)
	send := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		out.Encode(v)
	}
	update := func(session string, u map[string]any) {
		send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session, "update": u}})
	}
	chunk := func(session, text string) {
		update(session, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}})
	}
	// fallBack switches to the first model, as an agent does on rate
	// limits, and reports it with every option.
	fallBack := func(session string) {
		setModel(values[0])
		fmt.Fprintf(os.Stderr, "fell back to model=%s\n", values[0])
		update(session, map[string]any{"sessionUpdate": "config_option_update", "configOptions": configOptions()})
	}
	var servers []string
	responses := map[int]chan json.RawMessage{}
	cancelled := make(chan struct{}, 1)
	nextID := 1000
	prompts := 0

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 16<<20)
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		reply := func(result any) { send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result}) }
		switch msg.Method {
		case "":
			var id int
			json.Unmarshal(msg.ID, &id)
			mu.Lock()
			ch := responses[id]
			mu.Unlock()
			if ch != nil {
				ch <- msg.Result
			}
		case "initialize":
			res := map[string]any{
				"protocolVersion":   1,
				"agentInfo":         map[string]string{"name": "fake-acp", "version": "X.Y.Z"},
				"agentCapabilities": map[string]any{"loadSession": *load, "mcpCapabilities": map[string]bool{"http": *http}},
			}
			if !*noMeta {
				var p []string
				if *policies != "" {
					p = strings.Split(*policies, ",")
				}
				res["_meta"] = map[string]any{"agentiscale": map[string]any{"contract": *contract, "policies": p, "status": *status, "login": []string{"/opt/My Agent/fake-acp", "login", "--account", "Jo's team"}}}
			}
			reply(res)
		case "session/new", "session/load":
			if *checkMode == "slow-start" {
				time.Sleep(300 * time.Millisecond)
			}
			if *authRequired {
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32000, "message": "Authentication required"}})
				continue
			}
			var p struct {
				SessionID  string `json:"sessionId"`
				Cwd        string `json:"cwd"`
				MCPServers []struct {
					Name    string `json:"name"`
					URL     string `json:"url"`
					Headers []struct{ Name, Value string }
					Command string   `json:"command"`
					Args    []string `json:"args"`
					Env     []struct{ Name, Value string }
				} `json:"mcpServers"`
			}
			json.Unmarshal(msg.Params, &p)
			// ACP takes only an absolute working directory.
			if !filepath.IsAbs(p.Cwd) {
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32602, "message": "cwd must be absolute"}})
				continue
			}
			servers = nil
			for _, s := range p.MCPServers {
				if s.Command != "" {
					var env []string
					for _, e := range s.Env {
						env = append(env, e.Name+"="+e.Value)
					}
					servers = append(servers, s.Name+"@stdio:"+s.Command+" "+strings.Join(s.Args, " ")+"@"+strings.Join(env, ";"))
					continue
				}
				auth := ""
				if len(s.Headers) > 0 {
					auth = s.Headers[0].Name + ":" + s.Headers[0].Value
				}
				servers = append(servers, s.Name+"@"+s.URL+"@"+auth)
			}
			if msg.Method == "session/new" {
				reply(setup("sess-1"))
				if *stopReading {
					forever()
				}
				if *closeStdin {
					os.Stdin.Close()
					forever()
				}
				continue
			}
			// session/load replays the session's history first.
			chunk(p.SessionID, "OLD QUESTION")
			update(p.SessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "old", "title": "old", "kind": "read", "locations": []map[string]string{{"path": "/old/replayed.go"}}})
			switch {
			case *models != "" && *loadReport:
				update(p.SessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": configOptions()})
				if *emptyOptions {
					reply(map[string]any{"configOptions": []any{}})
				} else {
					reply(map[string]any{})
				}
			case *models != "" || *emptyOptions:
				if *earlyReport {
					update(p.SessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": configOptions()})
				}
				reply(setup(""))
			default:
				reply(nil)
			}
		case "session/set_config_option":
			var p struct {
				SessionID string `json:"sessionId"`
				ConfigID  string `json:"configId"`
				Value     string `json:"value"`
			}
			json.Unmarshal(msg.Params, &p)
			if *models != "" && p.ConfigID == *modelOption && slices.Contains(values, p.Value) {
				if *earlyReport {
					update(p.SessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": configOptions()})
				}
				if !*ignoreModel {
					setModel(p.Value)
					fmt.Fprintf(os.Stderr, "set model=%s\n", p.Value)
				}
				reply(map[string]any{"configOptions": configOptions()})
				continue
			}
			if *blindModel && p.ConfigID == "model" {
				// The answer lists every option, the model too.
				setModel(p.Value)
				fmt.Fprintf(os.Stderr, "set model=%s\n", p.Value)
				reply(map[string]any{"configOptions": []any{map[string]any{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": p.Value,
					"options": []map[string]string{{"value": p.Value, "name": p.Value}}}}})
				continue
			}
			send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32602, "message": "invalid params"}})
		case "session/cancel":
			select {
			case cancelled <- struct{}{}:
			default:
			}
		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct{ Text string }
			}
			json.Unmarshal(msg.Params, &p)
			id := msg.ID
			prompts++
			promptsSoFar := prompts
			if *fallback == "in-turn" && getModel() != values[0] {
				fallBack(p.SessionID)
			}
			modelNow := getModel()
			go func() {
				prompt := p.Prompt[0].Text
				if *record != "" {
					f, err := os.OpenFile(*record, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
					if err != nil {
						panic(err)
					}
					fmt.Fprintf(f, "%d %s\n", os.Getpid(), p.SessionID)
					f.Close()
				}
				if *lastPrompt != "" {
					if err := os.WriteFile(*lastPrompt, []byte(prompt), 0o600); err != nil {
						panic(err)
					}
				}
				if *hang {
					forever()
				}
				if *fail {
					fmt.Fprintln(os.Stderr, "Authorization: Bearer SECRET-TOKEN")
					send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": "boom SECRET-TOKEN"}})
					return
				}
				end := func(stop, st string) {
					if *badStop {
						stop = "tok_SECRET123"
					}
					if *badStatus {
						st = "weird SECRET"
					}
					res := map[string]any{"stopReason": stop}
					if *status && st != "" {
						res["_meta"] = map[string]any{"agentiscale": map[string]string{"status": st}}
					}
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
					if *fallback == "after-turn" && getModel() != values[0] {
						fallBack(p.SessionID)
					}
				}
				answer := func(st, text string) {
					if *status {
						chunk(p.SessionID, text)
					} else {
						b, _ := json.Marshal(map[string]string{"status": st, "text": text})
						chunk(p.SessionID, string(b))
					}
					end("end_turn", st)
				}
				// A permission request, which the node must reject.
				mu.Lock()
				nextID++
				pid := nextID
				ch := make(chan json.RawMessage, 1)
				responses[pid] = ch
				mu.Unlock()
				send(map[string]any{"jsonrpc": "2.0", "id": pid, "method": "session/request_permission", "params": map[string]any{
					"sessionId": p.SessionID,
					"toolCall":  map[string]any{"toolCallId": "t1", "title": "mcp__agentiscale-network__send_task"},
					"options": func() []map[string]string {
						if *rejectAlwaysOnly {
							return []map[string]string{{"optionId": "yes", "name": "Allow", "kind": "allow_once"}, {"optionId": "never", "name": "Never", "kind": "reject_always"}}
						}
						return []map[string]string{{"optionId": "yes", "name": "Allow", "kind": "allow_once"}, {"optionId": "no", "name": "Reject", "kind": "reject_once"}}
					}(),
				}})
				var outcome struct {
					Outcome struct{ Outcome, OptionID string }
				}
				json.Unmarshal(<-ch, &outcome)
				update(p.SessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t2", "title": "cat /secret/token-abc", "kind": "read", "content": []any{}, "locations": []map[string]string{{"path": "/secret/dir/main.go"}}})
				update(p.SessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t3", "title": "curl https://x?q=secret", "kind": "execute", "rawInput": map[string]string{"command": "curl https://x?q=secret"}})
				update(p.SessionID, map[string]any{"sessionUpdate": "plan", "entries": []map[string]string{{"content": "secret plan", "status": "completed"}, {"content": "b", "status": "in_progress"}}})
				if *big {
					chunk(p.SessionID, strings.Repeat("a", 700<<10))
					chunk(p.SessionID, strings.Repeat("b", 700<<10))
				}
				switch {
				case *finalFile != "":
					b, err := os.ReadFile(*finalFile)
					if err != nil {
						panic(err)
					}
					if len(b) > 0 {
						chunk(p.SessionID, string(b))
					}
					end("end_turn", "")
				case strings.Contains(prompt, "BLANK"):
					// Only whitespace, and no status: no answer.
					chunk(p.SessionID, "  \n")
					end("end_turn", "")
				case strings.Contains(prompt, checkDoneTask):
					answer("done", "Ready.")
				case strings.Contains(prompt, "<answer>\n"+checkAnswer+"\n</answer>"):
					switch *checkMode {
					case "empty-answer":
						answer("done", "")
					case "lost-history":
						answer("done", "The answer is blue.")
					default:
						answer("done", "Blue, and the original word was Lantern.")
					}
				case strings.Contains(prompt, "ASK-ME"), strings.Contains(prompt, checkQuestionTask):
					if *checkMode == "exit-after-question" {
						if err := os.WriteFile("asking.pid", []byte(fmt.Sprint(os.Getpid())), 0o600); err != nil {
							panic(err)
						}
					}
					answer("needs_input", "Which color?")
					if *checkMode == "exit-after-question" {
						os.Exit(0)
					}
				case strings.Contains(prompt, "SLOW"), strings.Contains(prompt, checkLongTask):
					switch *checkMode {
					case "prompt-error":
						send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": "prompt failed"}})
						return
					case "quick-result":
						answer("done", "100000")
						return
					}
					if *tool != "" {
						// As grok runs each command: a signal to the
						// agent's group does not reach it.
						cmd := exec.Command("sleep", "600")
						if *toolStops != "" {
							cmd = exec.Command("sh", "-c", `trap 'sleep 1.5; echo stopped > "$0"; exit 0' TERM; while :; do sleep 0.05; done`, *toolStops)
						}
						cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
						if err := cmd.Start(); err != nil {
							panic(err)
						}
						if err := os.WriteFile(*tool, []byte(fmt.Sprint(cmd.Process.Pid)), 0o600); err != nil {
							panic(err)
						}
					}
					<-cancelled
					if *permAfterCancel {
						mu.Lock()
						nextID++
						pid := nextID
						ch := make(chan json.RawMessage, 1)
						responses[pid] = ch
						mu.Unlock()
						send(map[string]any{"jsonrpc": "2.0", "id": pid, "method": "session/request_permission", "params": map[string]any{
							"sessionId": p.SessionID, "toolCall": map[string]any{"toolCallId": "t9"},
							"options": []map[string]string{{"optionId": "no", "name": "Reject", "kind": "reject_once"}},
						}})
						fmt.Fprintf(os.Stderr, "perm-after-cancel=%s\n", <-ch)
					}
					if *ignoreCancel {
						forever()
					}
					end("cancelled", "")
				default:
					var env []string
					for _, kv := range os.Environ() {
						// Only the contract's variables: CI sets others.
						name, _, _ := strings.Cut(kv, "=")
						if slices.Contains([]string{"AGENTISCALE_ENV", "AGENTISCALE_CONTRACT", "AGENTISCALE_CONFIG_DIR", "AGENTISCALE_DIR_INSTRUCTIONS", "AGENTISCALE_DIR_SKILLS"}, name) {
							env = append(env, kv)
						}
					}
					slices.Sort(env)
					answer("done", fmt.Sprintf("prompts=%d model=%s env=%s mcp=%s perm=%s:%s json=%v role=%v answer=%v", promptsSoFar, modelNow,
						strings.Join(env, ","), strings.Join(servers, ","), outcome.Outcome.Outcome, outcome.Outcome.OptionID,
						strings.Contains(prompt, `"needs_input"`), strings.Contains(prompt, "<role>"), strings.Contains(prompt, "<answer>")))
				}
			}()
		default:
			if len(msg.ID) > 0 {
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
			}
		}
	}
	time.Sleep(*exitDelay)
}

// forever blocks the way a stuck agent does. A bare select{} would not:
// with every goroutine blocked, the runtime ends this small program as
// deadlocked, where the agent it stands in for would keep running.
func forever() {
	time.Sleep(time.Duration(math.MaxInt64))
}
