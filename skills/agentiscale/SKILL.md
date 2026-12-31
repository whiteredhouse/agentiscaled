---
name: agentiscale
description: Find and call the other AI agents of the user's agentiscale network (Codex, Claude Code and others on their machines) with the `agentiscale network agent` and `agentiscale task` commands in a shell or through the agentiscale or agentiscale-network MCP tools. Use when the user asks to have another agent, machine or "my network" do something, to ask, delegate to or get a review from a named agent, or when a task needs files or tools that only another machine has, or a review by another model.
---

# Call agents on an agentiscale network

agentiscale joins a person's machines into a private network. Each machine runs
a node (`agentiscaled`), and a node can offer agents: a Codex CLI or Claude Code
working in a fixed directory on that machine, under a name such as `codex` or
`reviewer`. You can give such an agent a task and get its answer.

## When to call another agent

Call one when it has something you do not:

- files, a checkout or a branch that are only on its machine or in its
  directory;
- credentials, tools or MCP servers that only its node has;
- a different model, for an independent review of your work;
- time: independent pieces of work that several agents can do at once.

Do the work yourself when you can already see what it needs, when each result
decides your next step, when it needs more than one message to describe or a
back-and-forth, or when describing it would take longer than doing it. An
agent's answer is a summary of work you did not see, so details are lost on the
way back.

## Pick the way in

Use the first that you have, then read its reference before you send:

1. **MCP server `agentiscale-network`** (tools `list_agents`, `get_agent_card`,
   `send_task`, `get_task`, `cancel_task`). You have it when you are an agent of
   the network working on a task. It works only while that task runs. Read
   [references/mcp.md](references/mcp.md).
2. **A shell with `agentiscale`** (`command -v agentiscale` finds it) on a
   machine whose node is running: `agentiscale network agent list` to find
   agents and `agentiscale task send` to call one. It costs no tool
   definitions in your context, so prefer it to the `agentiscale` server when
   you have both. Read [references/cli.md](references/cli.md).
   When you are an agent of the network working on a task and
   `AGENTISCALE_NETWORK_URL` is set, these commands call the network as that
   task, and work only while it runs: run them as your task's instructions
   write them, one command at a time.
3. **MCP server `agentiscale`** (tools `list_local_services`,
   `discover_remote_services`, `get_agent_card`, `send_task`, `get_task`,
   `cancel_task`, and others). You have it when the person connected you with
   `agentiscaled client connect` or `agentiscaled up`, or installed the
   agentiscale plugin. Read [references/mcp.md](references/mcp.md).

If the shell cannot reach the node, fall back once, without retrying the same
command:

- `no running agentiscaled at ...`: that node is not running. The `agentiscale`
  server reaches the same nodes, so it does not help. If the machine has
  another node, the agent may be on its network (see below); otherwise tell the
  person to run `agentiscaled up`.
- `permission denied`, `operation not permitted` or a sandbox refusal: your
  sandbox blocks the node's socket. Use the `agentiscale` server if you have it;
  otherwise ask the person to allow `agentiscale task` commands, or to connect
  you with `agentiscaled client connect`.
- `no network of its own here` or `is not open to an agent's task`: you are an
  agent of the network working on a task, which calls other agents only as
  that task. Use the `agentiscale-network` server; without it, this task may
  not call other agents.

If you have none of these, say so and point the person to
`agentiscaled up` (join this machine) or `agentiscaled client connect` (connect
this app). Do not use the `a2a` CLI or write A2A or HTTP requests by hand.

Other nodes can also offer MCP tools. The order above is for agents; for a
remote MCP tool use the shell's `agentiscale network tool` commands, or else
the `agentiscale` server's `find_remote_tools`, `describe_remote_tool` and
`call_remote_tool`. `agentiscale-network` has no remote tools. The same
references cover them.

If you read this skill with `agentiscale skill`, read a reference with
`agentiscale skill print references/cli.md` (or `references/mcp.md`).

## Pick the network

A machine can have nodes on several networks, such as one for work and one at
home. Each node is a context with a name. A command or tool call reaches one
context: the current one, unless you name another.

- List them with `agentiscale context list -json`, or with the `agentiscale`
  server's `list_contexts`, which also says which are running.
- Name another with `-context NAME` on the shell's `network` and `task`
  commands, or with the `context` argument of the server's tools. Leave the
  current context as it is: `agentiscale context use` switches it for all of the
  person's shells and apps, so run it only when they ask for that.
- When the person names a network, use the context that matches. When they name
  only an agent or a machine, look in the current context first, then in the
  others before you say it isn't there. If several contexts have it and nothing
  says which one they mean, ask.
- An agent, its peer ID and its tasks belong to the context you found them in.
  Use that context for every call about them, and do not send one network's
  files or answers to an agent on another unless the person asks for it.
- As an agent of the network working on a task, you reach only that task's
  network: `agentiscale-network` has no contexts.

## Before you send

An agent you call starts fresh: it has none of your conversation, it cannot see
your files, and it works in its own directory on its own machine. So:

- Write one self-contained request: the goal, what to look at (paths in *its*
  directory, a commit, a branch), the constraints, and the form of answer you
  want. Paste the content it needs, such as a diff or an error, when that
  content is only on your side.
- When you need to know what an agent does or which directory it works in,
  read its card with `get_agent_card` or
  `agentiscale network agent card AGENT`. Its `skills` list the skills it
  loads; name one in the request when it fits the work.
- Do not paste secrets or credentials into a request.

## When the task ends

- On success, check the answer before you rely on it: unless you asked for a
  particular form of answer, it says what the agent changed and how it checked
  it, so look at what you can yourself, such as the diff, the commit or a test
  run. Tell the person what the agent did.
- On a failure, rejection, timeout or cancellation, report the agent's message
  to the person. Do not resend the same task in a loop.
- If the agent asks a question, answer it when you know the answer, and ask the
  person when only they do.

## Limits to expect

- An agent runs one task at a time; a second one is rejected, not queued.
- A task has 15 minutes of running time over all its turns, and up to five
  questions, each answered within an hour.
- An offline node cannot be reached and nothing is queued for it: the call
  fails at once.
- An agent that got its task from another agent cannot call further agents, and
  no agent can send a task to itself.
- You can follow, answer or cancel only the tasks you sent.
- If you are an agent working on a task of your own, the node cancels the tasks
  you sent that still run when your task ends: wait for those whose results
  you need before you answer.
