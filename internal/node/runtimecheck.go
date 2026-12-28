package node

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/whiteredhouse/agentiscaled/internal/checkprompt"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// The prompts of runtime check's turns.
const (
	checkDoneTask     = checkprompt.Done
	checkQuestionTask = checkprompt.Question
	checkAnswer       = checkprompt.Answer
	checkLongTask     = checkprompt.Long
)

func runRuntimeCheck(ctx context.Context, args []string, out io.Writer) error {
	return checkRuntime(ctx, args, out, 3*time.Second)
}

// checkRuntime is runRuntimeCheck, whose cancelled turn runs for cancelAfter
// before it is cancelled.
func checkRuntime(ctx context.Context, args []string, out io.Writer, cancelAfter time.Duration) error {
	fs := flag.NewFlagSet("runtime check", flag.ContinueOnError)
	command := fs.String("command", "", "Command line of the agent, which speaks ACP on stdio (required)")
	name := fs.String("name", "", "Select the named agent's private configuration when checking with -owner-config=false and its -data-dir")
	dir := fs.String("dir", "", "Directory the agent works in (default: a new empty one)")
	dataDir := fs.String("data-dir", "", "Directory for the agent's own configuration with -owner-config=false (default: with -name, $AGENTISCALE_DATA_DIR if set; otherwise a new empty one)")
	var policy agentPolicy
	fs.BoolVar(&policy.DirInstructions, "dir-instructions", true, "=false checks the agent with the directory's instruction files turned off")
	fs.BoolVar(&policy.DirSkills, "dir-skills", true, "=false checks the agent with the directory's skills turned off")
	fs.BoolVar(&policy.OwnerConfig, "owner-config", true, "=false checks the agent with a configuration of its own")
	model := fs.String("model", "", "Model each turn runs with, which the agent's sessions take by their model option (session/set_config_option)")
	timeout := fs.Duration("timeout", 5*time.Minute, "How long each turn may take")
	fs.SetOutput(out)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || strings.TrimSpace(*command) == "" {
		return errors.New(`usage: agentiscaled runtime check -command "my-agent acp" [-dir DIR] [-name NAME] [-model MODEL] [-owner-config=false] [-dir-instructions=false] [-dir-skills=false]`)
	}
	if err := checkModel("acp", *model); err != nil {
		return err
	}
	temp := func(p *string, pattern string) error {
		if *p != "" {
			return nil
		}
		d, err := os.MkdirTemp("", pattern)
		if err != nil {
			return err
		}
		*p = d
		return nil
	}
	// With -name, the directory is a node's, which AGENTISCALE_DATA_DIR
	// selects as it does for every other command. An unnamed check keeps a
	// new empty one, so an exported variable never puts check profiles in a
	// node's directory.
	// Only an omitted flag: an explicit -data-dir= still asks for a new one.
	dataDirSet := false
	fs.Visit(func(f *flag.Flag) { dataDirSet = dataDirSet || f.Name == "data-dir" })
	if !dataDirSet && *name != "" && !policy.OwnerConfig {
		*dataDir = os.Getenv(nodestate.DataDirEnv)
	}
	// Only an explicit directory contributes to an unnamed check's profile.
	checkDir := *dir
	generatedPrivateData := *dataDir == "" && !policy.OwnerConfig
	if err := temp(dir, "agentiscale-check-dir-"); err != nil {
		return err
	}
	if err := temp(dataDir, "agentiscale-check-data-"); err != nil {
		return err
	}
	// ACP takes only an absolute working directory.
	for _, p := range []*string{dir, dataDir} {
		abs, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		*p = abs
	}

	failed := 0
	report := func(result, step, detail string) {
		if result == "FAIL" {
			failed++
		}
		if detail != "" {
			step += ": " + detail
		}
		fmt.Fprintf(out, "%-4s  %s\n", result, step)
	}

	program, programArgs, err := splitACPCommand(*command)
	if err != nil {
		return err
	}
	if checkDir != "" {
		checkDir = *dir // absolute now
	}
	a := agentConfig{Name: *name, Command: program, Args: programArgs, Dir: *dir, Model: *model}
	// Only a private check opens a profile; one with the owner's
	// configuration needs no settings.
	if *name != "" && !policy.OwnerConfig {
		if a.ID, err = checkProfileID(*dataDir, *name); err != nil {
			return err
		}
	}
	a.setPolicy(policy)
	rt, err := newACPRuntime(ctx, a, *dataDir, checkDir, nil)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		report("FAIL", "initialize", err.Error())
		return errors.New("the agent does not keep the runtime contract")
	}
	r := rt.(*acpRuntime)
	defer r.releaseAll()
	c := r.info.conventions()
	report("PASS", "initialize", fmt.Sprintf("%s speaks ACP version %d", r.info.name(r.command), r.info.ProtocolVersion))
	if r.info.Meta.Agentiscale == nil {
		report("WARN", "conventions", "no _meta.agentiscale: the agent declares no policies, and its turns end in the JSON answer the prompt asks for")
	} else {
		report("PASS", "conventions", fmt.Sprintf("contract %d, policies [%s], status %v", c.Contract, strings.Join(c.Policies, " "), c.Status))
	}
	if r.info.AgentCapabilities.MCPCapabilities.HTTP {
		report("INFO", "network", "advertises HTTP MCP servers, so turns get the network's other agents; this check does not connect one")
	} else {
		report("INFO", "network", "no mcpCapabilities.http: turns get the network's other agents as a stdio server (agentiscaled network-bridge); this check does not connect one")
	}

	// Each turn has a deadline, so an agent that never answers fails its
	// step rather than hanging the check.
	turn := func(ctx context.Context, task, text, session string) (turnResult, int, error) {
		var steps atomic.Int32
		tctx, cancel := context.WithTimeout(ctx, *timeout)
		defer cancel()
		res, err := r.Run(tctx, *dir, taskRequest{Sender: "runtime-check", Text: text, Session: session, Task: task, Progress: func(string) { steps.Add(1) }})
		var signIn *acpSignInRequired
		if errors.As(err, &signIn) {
			message := signIn.ownerMessage()
			if generatedPrivateData {
				message += "\nAfter sign-in, retry this check with -data-dir " + shellQuote(*dataDir)
			}
			err = errors.New(message)
		}
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("no answer within %s (-timeout)", *timeout)
		}
		return res, int(steps.Load()), err
	}
	// The model line says what the first session listed and, with -model,
	// how choosing the model went, which is what the turns run with.
	var options []acpConfigOption
	configured := false
	var chosen error
	r.configured = func(o []acpConfigOption) { options, configured = o, true }
	r.modelChosen = func(err error) { chosen = err }
	res, steps, err := turn(ctx, "runtime-check-result", checkDoneTask, "")
	r.configured, r.modelChosen = nil, nil
	if configured {
		result, detail := checkModelOption(options, *model, chosen)
		report(result, "model", detail)
		if result == "FAIL" {
			// Every turn would fail the same way before its prompt.
			return fmt.Errorf("the agent cannot run with -model %s, which the other checks need; run the check without -model to check the rest", *model)
		}
	}
	switch {
	case err != nil:
		report("FAIL", "turn", err.Error())
	case res.Question:
		report("FAIL", "turn", "the agent asked a question instead of answering: "+progressLine(res.Text))
	case !checkHasWords(res.Text, "ready"):
		report("FAIL", "turn", "the result did not contain the requested word ready: "+progressLine(res.Text))
	default:
		report("PASS", "turn", fmt.Sprintf("result %q, %d steps", progressLine(res.Text), steps))
	}

	// The question and answer supply different words so the result shows
	// that the agent carried the first prompt into the answering turn.
	checkResume := func(askStep, answerStep string, reload bool) {
		task := "runtime-check-" + answerStep
		var process *acpSession
		var loaded bool
		r.prompted = func(s *acpSession, fromLoad bool) { process, loaded = s, fromLoad }
		question, _, err := turn(ctx, task, checkQuestionTask, "")
		if err != nil {
			report("FAIL", askStep, err.Error())
			return
		}
		if !question.Question {
			report("FAIL", askStep, "the turn ended in a result, not needs_input: "+progressLine(question.Text))
			return
		}
		askingProcess := process
		if reload {
			r.release(task)
		} else {
			report("PASS", askStep, "the turn ended in needs_input")
		}
		process = nil
		answer, _, err := turn(ctx, task, checkAnswer, question.Session)
		switch {
		case err != nil:
			report("FAIL", answerStep, err.Error())
		case reload && (!loaded || process == askingProcess):
			report("FAIL", answerStep, "the answer did not use session/load in a new process")
		case !reload && (loaded || process != askingProcess):
			report("FAIL", answerStep, "the process that asked did not take the answer")
		case answer.Question:
			report("FAIL", answerStep, "the agent asked again: "+progressLine(answer.Text))
		case !checkHasWords(answer.Text, "lantern", "blue"):
			report("FAIL", answerStep, "the result did not include the word from the original task and the color from the answer: "+progressLine(answer.Text))
		default:
			how := "answered in the process that asked"
			if reload {
				how = "session/load resumed the session"
			}
			report("PASS", answerStep, fmt.Sprintf("%s; result %q", how, progressLine(answer.Text)))
		}
	}
	checkResume("question", "answer", false)
	if r.info.AgentCapabilities.LoadSession {
		checkResume("load", "load", true)
	} else {
		report("SKIP", "load", "no loadSession: an answer that comes after the agent's process ended fails the task")
	}

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var timer *time.Timer
	var cancelAt, stoppedAt time.Time
	var stop string
	r.prompted = func(*acpSession, bool) {
		cancelAt = time.Now().Add(cancelAfter)
		timer = time.AfterFunc(cancelAfter, cancel)
	}
	r.stopped = func(reason string) {
		stop, stoppedAt = reason, time.Now()
		if timer != nil {
			timer.Stop()
		}
	}
	res, _, err = turn(cctx, "runtime-check-cancel", checkLongTask, "")
	if timer != nil {
		timer.Stop()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch {
	case err == nil && !res.Question && res.Text != "":
		report("WARN", "cancel", "the turn completed before it was cancelled; cancellation was not checked")
	case err == nil:
		report("FAIL", "cancel", "the long turn ended without a result before it was cancelled")
	case !errors.Is(err, context.Canceled) || cctx.Err() == nil:
		report("FAIL", "cancel", err.Error())
	case stop == "cancelled":
		report("PASS", "cancel", fmt.Sprintf("ended with stopReason cancelled in %s", stoppedAt.Sub(cancelAt).Round(10*time.Millisecond)))
	case stop != "":
		report("FAIL", "cancel", fmt.Sprintf("ended with stopReason %q, not cancelled", stop))
	default:
		report("FAIL", "cancel", "the agent did not acknowledge session/cancel with stopReason cancelled")
	}
	if failed > 0 {
		return fmt.Errorf("%d checks failed", failed)
	}
	return nil
}

// checkModelOption reports the model option a new session listed and,
// when the check runs with a model, whether choosing it worked: chosen is
// chooseModel's outcome, nil once the session runs with model.
func checkModelOption(options []acpConfigOption, model string, chosen error) (result, detail string) {
	o := acpModelOption(options)
	switch {
	case len(options) == 0:
		detail = "session/new lists no configuration options"
	case o == nil:
		detail = "no model option"
	default:
		values := o.values()
		offered := "offers " + strings.Join(values, ", ")
		if len(values) > 20 {
			offered = fmt.Sprintf("offers %s and %d more", strings.Join(values[:20], ", "), len(values)-20)
		} else if len(values) == 0 {
			offered = "lists no values"
		}
		detail = fmt.Sprintf("option %s starts at %s, %s", o.ID, o.current(), offered)
	}
	switch {
	case model == "" && len(options) == 0:
		return "INFO", detail + "; -model would ask for the option model anyway"
	case model == "" && o == nil:
		return "INFO", detail + ": the agent cannot run with -model"
	case model == "":
		return "INFO", detail
	case chosen != nil:
		return "FAIL", fmt.Sprintf("cannot run with %s: %v; %s", model, chosen, detail)
	}
	return "PASS", fmt.Sprintf("the turns run with %s; %s", model, detail)
}

// checkHasWords accepts the requested words in any order or surrounding prose.
func checkHasWords(text string, want ...string) bool {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, word := range want {
		if !slices.Contains(words, word) {
			return false
		}
	}
	return true
}

// checkProfileID is the state key of the agent a check names, by the node's
// saved settings in dataDir: a renamed agent keeps the key of its first
// name, so the name alone can lead to another agent's private profile. A
// name no saved agent has is its own key, as agent add would make it,
// unless another agent's profile is kept under it.
func checkProfileID(dataDir, name string) (string, error) {
	s, err := loadSettings(dataDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("load settings: %w", err)
	}
	for _, a := range s.Agents {
		if a.effectiveName() == name {
			return a.stateKey(), nil
		}
	}
	for _, a := range s.Agents {
		if a.stateKey() == name {
			return "", fmt.Errorf("no agent is named %q in %s, and the private profile kept under that name is %q's; check that agent by its name", name, dataDir, a.effectiveName())
		}
	}
	return name, nil
}
