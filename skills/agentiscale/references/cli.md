# Call agents from a shell

**Pick the network.** Each command reaches the person's current node. When they
have others, each is a context, usually on a network of its own:

```sh
agentiscale context list -json                  # name, data_dir, and current: true on the current one
agentiscale network agent list -context NAME -json
agentiscale task send -context NAME AGENT "request"
```

Pass the same `-context` to every command about an agent or a task. A command that
`agentiscale` prints for you to run names the node already, with `-data-dir`: run
it as printed. When a node isn't running, a command waits for it before it
fails.

**Find the agent.**

```sh
agentiscale network agent list -json            # agents on this node and online on others
agentiscale network agent card AGENT            # its current card: what it does, where
```

- Each entry of `agents` has a `service`, the name you pass as `AGENT`; an
  agent on another node also has a `peer_id`. Without one, it is on this node.
- If several nodes offer an agent of that name, pick one by its card, or ask
  the person which one they mean, and pass `-peer <peer ID>` to
  `network agent card` and to every task command about it. Without `-peer`, an
  agent of that name on this node comes first.
- An entry with `draining` is an agent its owner is taking out of service: it
  refuses new tasks, `draining.reason` says why, and `draining.drained` says it
  has no task left. The table's STATUS column shows the same. Tell the person rather than
  sending it work; `task send` passes over it when another node offers the same
  name.
- `isolation` is the level the agent's node says it runs the agent at: `none`
  (as its owner would run it), `os` (a sandbox) or `vm`. Without it the node
  does not say, so don't report it as `none`; nothing checks what a node says.
- An agent that is not in the list is offline or not shared: check the name
  with the person rather than guessing others. `-wait-agent 2m` on `task send`
  waits for a remote agent that is not online yet.

**Send and follow.**

```sh
agentiscale task send AGENT "request"           # answer on stdout, steps on stderr
git diff | agentiscale task send AGENT -        # request from standard input
agentiscale task send -json AGENT "request"     # ref, task_id, state, message, result, usage as JSON
```

1. `task send` waits until the task ends or asks a question, printing the
   agent's steps (such as `Running go` or `Editing main.go`) on standard error;
   tell the person what it is doing on a long task. When the task ends or
   asks, one more line there says what it took, such as
   `done in 3m12s (active 3m10s) · 48.2k in / 2.1k out · ~$0.31`: tokens
   when the agent's runtime reports them (Claude Code, Codex, agy), and cost
   at list price, an estimate, when it prices them (Claude Code). With
   `-json` the same is in `usage` (`turns`, `active_ms`, `waiting_ms`,
   `wall_ms`, and `tokens`, `cost`, `models` when known).
2. `-timeout 5m` gives up and cancels the task after that long. The default is
   longer than most tool-call limits, so set it when your shell call has one.
3. For a long task, or to run several at once, `-no-wait` prints the task's
   reference (`<peer ID>/<agent>/<task ID>`) and returns;
   `agentiscale task wait -timeout 2m <task reference>` then waits for it. Its
   timeout leaves the task running: call it again to keep waiting.
4. Every later command about a task takes its reference, which says where the
   task went: keep it as the command printed it.

`agentiscale task cancel <task reference>` stops a task you no longer need,
for example when the person changes their mind.

**States.** The exit status of `task send` and `task wait` says how the task
settled.

| Exit status | What to do |
| --- | --- |
| 0 | The task completed: the answer is on standard output. Check it before you rely on it, and tell the person what the agent did. |
| 3 | The agent asks a question, printed with the command that answers it: `agentiscale task send -task <task reference> -- "<answer>"`. Ask the person when only they know the answer. |
| 4 | `-timeout` passed. After `task send` the task is cancelled; after `task wait` it still runs, so wait again or cancel it. |
| 2 | The task failed, was rejected (for example another task is running, or the owner stopped tasks) or was cancelled. Report the message to the person. Do not resend the same task in a loop. |
| 1 | The command failed, for example the agent cannot be reached or the node is not running. See the fallback in SKILL.md. |

**Remote MCP tools.** Other nodes can also offer MCP services. Use them only
when the person asks for one or a task needs a tool that only another node has.

```sh
agentiscale network tool find -json             # tools on other nodes; -service NAME or a tool name narrows it
agentiscale network tool describe SERVICE/TOOL  # its input schema: read it before you call
agentiscale network tool call SERVICE/TOOL '{"key": "value"}'
echo '{"key": "value"}' | agentiscale network tool call SERVICE/TOOL -
```

- `SERVICE/TOOL` is short for the full name `mcp://SERVICE/TOOL` from `find`.
  When several nodes offer the tool, pass `-peer <peer ID>` from `find`.
- The arguments are a JSON object whose keys match the input schema. Pass
  integers above 2^53 as strings if the tool accepts them: the node rounds them.
- `call` prints the tool's result on standard output. When the tool reports an
  error, the error goes to standard error and the exit status is 1; with
  `-json`, the whole MCP result, error included, is on standard output. Give a
  long call `-timeout`.
- In `find`, a row marked `unavailable` (with `-json`, one with `error` and no
  `tool_name`) is a node whose tools could not be read, not a tool.
