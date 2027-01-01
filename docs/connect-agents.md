# Connect an agent client to your node

New to agentiscale? Start with [Get started](getting-started.md): `agentiscaled up`
joins your machine and adds it to Claude Code, Claude Desktop and the Codex CLI itself, and
`agentiscale client connect` does the same later, for example for an app installed
after `up`. Use this page to connect a client by hand.

Once agentiscaled has joined your network and is running, a local agent reaches
the network through the node's MCP server. Clients that start MCP servers as a
local command use `agentiscale mcp`. It relays MCP over standard input and
output to your running nodes, through each node's Unix socket in its data
directory. Only your user account can open that socket, so the client's
configuration holds no token.

Use the absolute path of your `agentiscale` binary, the client that the same
package installs next to `agentiscaled`, in the examples below. `agentiscale mcp`
needs no other arguments: it reaches your current node (see below), as every
other `agentiscale` command does, and your other nodes too
([One server, all your networks](#one-server-all-your-networks)).

### Choose the node agentiscale reaches

`agentiscale` keeps one setting for your user account: the current node, which
your shells, `agentiscale mcp` in Claude Desktop, Codex CLI and the Claude Code
plugin, and the `agentiscaled` commands all use. It works like `docker context`
or `kubectl config use-context`. Each node it knows is a context. The default
node's context is `default`. `agentiscaled up` adds the node it brings up, named
after its data directory (`agentiscale-reviewer` becomes `reviewer`). It makes it
the current one only where that takes your apps from no working node:

- When nothing usable is current, as on your first `up` or when the current
  node's directory no longer holds a node, `up` makes its node current.
- When a working node is current, `up` asks in a terminal whether to switch
  (yes by default for a node that has just joined, no for one set up before).
- With `-y` or without a terminal, as in CI, it keeps the current node and
  prints the `agentiscale context use` command that switches.
- `up -use` switches and `up -use=false` keeps the current node, whatever the
  rest.
- If you switch with `agentiscale context use` while `up` starts its node, `up`
  keeps your choice and prints the command that switches to its node.

```sh
agentiscale context            # the current context's name
agentiscale context list       # every context; * marks the current one
agentiscale context use NAME   # switch
agentiscale context remove NAME
```

The setting is `client.json` in your agentiscale configuration directory
(`~/Library/Application Support/agentiscale` on macOS, `~/.config/agentiscale` on
Linux, even when `XDG_CONFIG_HOME` names another directory, since Codex starts its
servers without that variable). It records its format's version; an older
agentiscale refuses a file from a newer one rather than read or write it wrongly.
A command that cannot read the file, because it is from a newer agentiscale or
damaged, stops rather than act on the default node, which may not be the one you
meant; `-data-dir` still names a node, and `up`,
`client connect` and `client disconnect` leave your apps as they are.
An agent app reads it when it starts its
agentiscale server, so one that is running keeps its first node, the one it waits
for and lists before your others, until you restart it (or its server). A hosted agent's
task cannot switch it.

Commands that change a node say which one it is when nothing named it and the
current node is not the default one: `up`, `down`, `reset` and `agent add`, `set`,
`rename`, `remove`, `drain` and `undrain` then print
`Node: <dir> (the current node, context "<name>")`. A node named by a flag or an
environment variable, as below, is not repeated. If the
current node's directory no longer holds a node, such as a test node you
deleted, a plain `agentiscaled up` refuses rather than set up a new node there,
and commands that find no node say how to switch back with
`agentiscale context use default`.

Overrides name another node without changing the setting, by its context or by
its data directory. Every command that takes `-data-dir`, such as `network`,
`task`, `mcp`, `agent` and `up`, also takes `-context`, and uses the first in this
list. `runtime check` uses `AGENTISCALE_DATA_DIR` only with `-name`, when the
directory is a node's; an unnamed check still starts from a new empty directory.

1. The subcommand's `-context NAME` or `-data-dir DIR` flag, for one command (not
   both).
2. A nonempty `AGENTISCALE_DATA_DIR`, the absolute path of the node's data
   directory, for a shell or a process that an integration launches.
3. A nonempty `AGENTISCALE_CONTEXT`, a context's name, for a shell or a
   process, as `DOCKER_CONTEXT` does for docker.
4. The current node.

Prefer a context's name where you can: it stays right when a node moves, and a
node that is not on this machine, such as a remote one, has no data directory. An
unknown name in `-context` or `AGENTISCALE_CONTEXT` stops the command rather than
reach another node; a flag still overrides an unknown `AGENTISCALE_CONTEXT`. `agentiscale context show` prints the context that
`AGENTISCALE_CONTEXT` selects in this shell.

This command picks a node for a single discovery call.

```sh
AGENTISCALE_CONTEXT=reviewer /absolute/path/to/agentiscale network agent list
```

If the launcher clears the environment, pass `-context` or `-data-dir`
immediately after the full subcommand. The command still needs permission to open the node's
Unix socket.

### One server, all your networks

One `agentiscale` server, such as the plugin's, reaches every node on this
machine, so one app can use the agents of several networks in one session. Every
agent in a list has a `peer_id`, the ID of its node, and every call takes it, so
a call says which node it means. With several nodes:

- `list_local_services`, `discover_remote_services` and `find_remote_tools`
  cover every node that is running. Each row names its `context`, as
  `agentiscale context list` does. An agent that two of your nodes reach is listed once.
  `get_mesh_info` answers with a list, one entry for each node.
- For a call, the server finds a node that may use that service of the peer. An agent never has to name a network. A task is followed
  and cancelled through the node that sent it.

The server starts, with the same tools, whether or not a node is running. A list
says which of your nodes it leaves out and why, and the others stay in reach. A
node that `up` adds later is used at once, without restarting the app.

A tool you allow in your app without asking, such as `send_task`, is allowed for
all your networks. A hosted agent's task still reaches only its own network.

To keep an app on one network, name its node: `agentiscale mcp -context NAME` or
`-data-dir DIR`, or `AGENTISCALE_CONTEXT` or `AGENTISCALE_DATA_DIR` in the
entry's `env` or the app's own environment. The server then reaches that node only.

### Connect an app once

You connect an app to agentiscale once, not once for each node. `agentiscale client`
shows and changes which apps are connected, and works from any shell, whichever
node is current:

```sh
agentiscale client list                    # which apps are connected
agentiscale client connect codex           # connect the Codex CLI
agentiscale client connect                 # connect every installed app
agentiscale client disconnect codex        # remove agentiscale from the Codex CLI
```

`connect` gives the app one server, named `agentiscale`, that runs `agentiscale mcp`.
It never changes a server that is already there. `disconnect` removes every
agentiscale server from the app, whichever node it reaches, so the app reaches none
of your networks. Both keep your choice for your user account, in `client.json`, and
`agentiscaled up` follows it for every node: it asks which apps to connect only when
you have not chosen yet. Releases up to v0.35.0 kept a choice with each node. Until you
have one for your account, it is every app you chose for any of your nodes.

Releases up to v0.35.0 gave an app a server for each node, such as
`agentiscale-reviewer`. When an app has one beside its `agentiscale` server,
`connect` and `up` name it so that you can remove it. When it has only a server for
one node, turned on or off, they leave it, since you may want that app on that
network only, or on none, and `client list` says so. To give the app all your networks, run
`agentiscale client disconnect <app>`, then `agentiscale client connect <app>`. A server
for one node that a plugin of yours brings stays when you disconnect: turn it off as
`disconnect` says, and `agentiscale client connect <app>` then connects the app. Do the
same for a server that still starts `agentiscaled mcp`, from before v0.34.0.

## Claude Code

Claude Code connects through the agentiscale plugin, which brings the
agentiscale skill and an `agentiscale` MCP server that runs `agentiscale mcp`:
it reaches the current node and your others.
`agentiscaled up` (client `claude`) and `agentiscale client connect claude`
install it for your user. The server
starts `agentiscale` by name, so it has to be on your `PATH`; connecting refuses
when it is not, and `client list` says so:

```sh
claude plugin marketplace add whiteredhouse/agent-plugins
claude plugin install agentiscale@whiteredhouse --scope user
```

`client list` shows it as connected while the plugin is turned on for your user,
installed from a marketplace or synced from your claude.ai account, and
`client disconnect claude` uninstalls it (a synced one you remove on the
claude.ai plugins page). A plugin from another marketplace is yours: `client
disconnect claude` leaves it, since it can bring more than this server, and
prints how to turn off the server or uninstall the plugin.

Claude Code's `/mcp` turns the plugin's server off and on in one project, and
leaves the plugin turned on. `client list` and `client connect claude` go by the
plugin, not by that choice: they say connected although the server is off in a
project. To use the server there again, turn it on in `/mcp`; `claude mcp list`,
run in the project, says when it is off.

A later `up` or `client connect` brings a plugin from a marketplace up to
its own version once the marketplace has it. If the plugin does not install,
`up` says why and gives Claude Code a copy of the skill instead.

## Claude Desktop (macOS)

`agentiscaled up` and `agentiscale client connect claude-desktop` add the
server for you. Claude Desktop rewrites this file while it is open and can drop
a server added meanwhile, so they ask you to quit it first, and leave the file
as it is when nobody is at the terminal to do so. After you open it again,
`agentiscale client list` shows whether it kept the server.

To add it by hand, quit Claude Desktop (Cmd+Q), open
`~/Library/Application Support/Claude/claude_desktop_config.json` in an editor
(create it if it is not there), and add:

```json
{
  "mcpServers": {
    "agentiscale": {
      "command": "/absolute/path/to/agentiscale",
      "args": ["mcp"]
    }
  }
}
```

Open Claude Desktop again. The `agentiscale` server's tools
(`get_mesh_info`, `discover_remote_services`, `find_remote_tools`,
`describe_remote_tool`, `call_remote_tool`, `list_local_services`, and the A2A
agent tools `get_agent_card`, `send_task`, `get_task` and `cancel_task`) then appear in a new chat. Ask it to "show my agentiscale mesh info" to check the connection.

## Codex CLI

Codex connects through the agentiscale plugin, which brings the agentiscale skill
and an `agentiscale` MCP server that runs `agentiscale mcp`.
`agentiscaled up` (client `codex`) and `agentiscale client connect codex`
install it, as these commands do:

```sh
codex plugin marketplace add whiteredhouse/agent-plugins
codex plugin marketplace upgrade whiteredhouse   # if Codex had it already
codex plugin add agentiscale@whiteredhouse
```

A later `up` or `client connect` brings the plugin up to its own version once the
marketplace has it, and `client disconnect codex` uninstalls it. A plugin from another
marketplace that connects Codex is yours: `client disconnect codex` leaves it,
since it can bring more than this server, and prints how to turn off the one.

The plugin starts `agentiscale` by name, so `up` and `client connect` add a server to
Codex's configuration instead, with the absolute path of `agentiscale`, when
`agentiscale` is not on your `PATH`, when Codex has no plugins yet (an older
version), or when the install fails, which they then say. By hand:

```sh
codex mcp add agentiscale -- /absolute/path/to/agentiscale mcp
```

or add to `~/.codex/config.toml`:

```toml
[mcp_servers.agentiscale]
command = "/absolute/path/to/agentiscale"
args = ["mcp"]
```

`codex mcp list` shows the server, the plugin's too; `/mcp` inside a session
lists its tools.

A server named `agentiscale` that Codex already has, such as one an earlier `up`
added, stays, and Codex starts it in place of the plugin's. To change to the
plugin, also after an install that failed, run `agentiscale client disconnect codex`, then
`agentiscale client connect codex`. If the server is another program's, rename or remove
it first. If an earlier `up` also put a copy of the skill in
`~/.agents/skills`, Codex then loads the skill twice: remove the copy unless
another agent reads it.

## Clients that speak Streamable HTTP

The node serves its API on its Unix socket only, unless you give it a local
TCP address too:

```sh
agentiscaled up -bind-addr 127.0.0.1:8080
```

It then also serves MCP at `http://127.0.0.1:8080/mcp`, with the header
`X-Mesh-Authentication: Bearer <token>`, where the token is in
`<data-dir>/api-token`. Prefer `agentiscale mcp`, which needs no port and keeps
the token out of client configuration files. If another program holds the port,
the node keeps running on its socket, and `agentiscaled status` says why HTTP is
not served. `agentiscaled up -bind-addr ""` turns it off again.

## Call an agent from the command line

Find agents through the running node and read a card before sending work:

```sh
agentiscale network agent list
agentiscale network agent card reviewer
```

`network agent list` includes agents available on this node and agents
discovered on other nodes. It identifies the hosting node for each agent.
Use `network agent list -json` for scripts. The `agents` array gives the
service name as `service` and its node as `peer_id`; the `peer_id` beside the
array is this node's. An agent whose owner drained it has `draining`, with the owner's `reason`, `since`,
when the drain began, and `drained: true` once it has no task left: it finishes
its tasks but refuses new ones (see [Drain an
agent](getting-started.md#drain-an-agent)). The table's STATUS column says
`available`, or the drain in the words `agent list` uses.
Each agent also shows what runs it, as its node says: the table's RUNTIME column
and `runtime` in JSON (`codex`, `claude`, `agy`, `opencode`, `grok` or `acp`). An agent on a node too old to
say has none, and the table shows `-`. The MODEL column and `model` in JSON say
which model the agent asks for: the one `-model` gives it (see [Choose an agent's
model](#choose-an-agents-model)), else the one its [definition](#give-an-agent-a-subagents-role)
sets, or `(default)` in the table (`""` in JSON) when neither does and its runtime
picks the model when it runs, from your own settings for example. A node too
old to say leaves `model` out, and the table shows `-`. The ISOLATION column and
`isolation` in JSON say the agent's [isolation level](#isolation-levels): `none`,
`os` or `vm`. When the table shows `-`, and JSON has no `isolation`, the node
doesn't say, which is not the same as `none`: a node too old to say may run the
agent at any level. The node writes these
values itself and nobody checks them, so they describe the agent but grant and
prove nothing: trust an agent's level as far as you trust the node that runs it.
To see the agents configured on this machine, use `agentiscaled agent list`.

`network agent card` prints the agent's current A2A card as JSON. Both
`card` and `task send` prefer a local agent with the requested name. To choose
a specific remote agent, use the same peer ID for both commands:

```sh
agentiscale network agent card -peer "$PEER_ID" reviewer
agentiscale task send -peer "$PEER_ID" reviewer "Review the changes on this branch"
```

`agentiscale task send` calls an agent of your network without an agent client,
for example from a script or a CI job. It sends the task through the running node,
shows the agent's steps on standard error while it works, and prints its answer on
standard output:

```sh
agentiscale task send codex "Review the uncommitted changes in ~/src/app"
git diff | agentiscale task send reviewer -   # the message from standard input
```

When only remote agents match the name and several peers offer it, the command
lists their peer IDs so you can choose one with `-peer`. Pass `-data-dir DIR` to
discovery or task commands when the running node uses a custom data directory.
Other `task send` flags:

- `-timeout` (default 15m): give up after this long. The command then cancels the
  task, so the agent stops too, as it does when you press Ctrl-C.
- `-wait-agent`: keep looking this long for a remote agent that is not on the
  network yet, such as one on a node that is still joining.
- `-json`: print the task's reference, ID, state, last message and result as JSON
  instead of the answer alone.

- `-no-wait`: print the task's reference once the agent has it and return, leaving
  the task to run. Follow it later with `task wait`.

A task's reference, `<peer ID>/<agent>/<task ID>`, says where the task went: the node
that runs it, the agent and the task. `task wait`, `task cancel` and an answer take it,
so they reach the task wherever it went, even when `-peer` or a drain picked a node
other than the one the agent's name would pick now.

If the agent asks a question instead of answering, the command prints it with the
command that answers it, `task send -task <task reference> -- "<answer>"`, which then
follows the task again.

### Wait for a task

`agentiscale task wait <task reference>` follows a task this node sent, such as one
sent with `task send -no-wait`, until it ends or the agent asks a question. It shows
the agent's steps and prints its answer the way `task send` does, and returns at once
for a task that has already ended. This lets a script start several tasks and collect
their answers later:

```sh
review=$(agentiscale task send -no-wait reviewer "Review the changes on this branch")
tests=$(agentiscale task send -no-wait tester "Run the integration tests")
agentiscale task wait "$review" > review.md
agentiscale task wait "$tests" > tests.md
```

It takes `-data-dir` and `-json` as `task send` does. `-timeout` (default
15m) bounds the wait only: unlike `task send`, waiting never cancels the task, so when
the time passes or you press Ctrl-C the task goes on and you can wait for it again.
Only the node that sent a task can follow it.

### Cancel a task

`agentiscale task cancel <task reference>...` cancels tasks this node sent, so that
their agents stop working on them and can take other tasks: an agent runs one task at a
time, and one left running keeps it busy. Cancel the tasks a script stops waiting
for, for example in a cleanup step that runs however the script ended:

```sh
agentiscale task cancel "$review" "$tests"
```

A task that has already ended is left as it is, and an empty reference is skipped, so
a cleanup step can pass every reference it may have. The tasks are cancelled together, and one
that fails, such as an unknown task, does not stop the others. The command prints one
line for each task (with `-json`, a JSON array whose failed entries have an `error`)
and exits 0 when each task is cancelled or had already ended, else 1. It takes
`-data-dir` and `-timeout` (default 30s).

### Exit status

`task send` and `task wait` say with their exit status how the task went:

| Status | Meaning |
| --- | --- |
| 0 | The task completed; its answer is on standard output. |
| 1 | The command failed, for example the agent cannot be reached or the task is not found. |
| 2 | The task ended without completing: failed, rejected or cancelled. |
| 3 | The agent asks a question (input required); answer it with `task send -task`. |
| 4 | `-timeout` passed first. `task send` has cancelled the task; after `task wait` it still runs. |

## Call a remote MCP tool from the command line

Other nodes of your network can offer MCP services. `agentiscale network tool` finds,
describes and calls their tools through the running node, the same way the
node's `find_remote_tools`, `describe_remote_tool` and `call_remote_tool` MCP
tools do:

```sh
agentiscale network tool find                                   # every tool on the network
agentiscale network tool find -service code-reviewer review_pr  # narrow by service or tool name
agentiscale network tool describe code-reviewer/review_pr       # its input and output schemas
agentiscale network tool call code-reviewer/review_pr '{"pr": 42}'
echo '{"pr": 42}' | agentiscale network tool call code-reviewer/review_pr -
```

A tool's full name is `mcp://SERVICE/TOOL`; `SERVICE/TOOL` is short for it.
`describe` and `call` find the node that offers the tool. When several do, they
list their peer IDs so you can choose one with `-peer`. `call` prints the tool's
text result and fails when the tool reports an error; `-json` prints the whole MCP
result instead. `-labels region=eu` calls a node only if it is attested with every
label given.

The node passes numbers in ARGUMENTS on as 64-bit floating point: integers
above 2^53 (9007199254740992) and decimals with more than about 17 significant
digits arrive rounded. Pass such values as strings if the tool accepts them.

## Teach your agents to call other agents

The agentiscale skill tells an agent when to hand work to another agent of your
network and how: which tools to use, what to put in the request, how to follow
the task and answer its questions, and what to do when it fails. It covers the
`agentiscale` MCP server, the `agentiscale-network` server of a hosted agent and
`agentiscale task send` in a shell. `agentiscaled up` offers to install it in a
terminal (`up -skill` without asking); Claude Code gets it in the agentiscale
plugin described below. To install it yourself:

```sh
agentiscale skill install          # the shared ~/.agents/skills (Codex and others)
agentiscale skill install claude   # Claude Code's ~/.claude/skills
```

With no runtime named it goes to the shared `~/.agents/skills/agentiscale`, which
Codex and other agents read (`universal` and `codex` name the same directory).
Claude Code reads only its own directory, so name `claude` for it: the skill goes to
`~/.claude/skills/agentiscale`, under `$CLAUDE_CONFIG_DIR` if you set it. Name
several to install them at once. `-dir <project>` installs it into a project
instead (`.agents/skills` there, and `.claude/skills` with `claude`),
for everyone who works in it. Run the command again after an update of
agentiscale to take the skill's new version; `agentiscaled up` does that for you for the copies
in your user skills. `install` marks each copy it writes with a `.agentiscaled` file,
and `up` updates only marked copies, never through a link in the skill directory.
Remove the file to keep a copy as it is.

The skill is a SKILL.md with what every agent needs, and one reference for each
way in (`references/cli.md` for the shell, `references/mcp.md` for the MCP
servers) that an agent reads only when it uses that way. An agent with a shell
and a running node uses `agentiscale task send`, which adds no tool
definitions to its context, before the `agentiscale` MCP server.

`agentiscale skill` prints SKILL.md, and `agentiscale skill print
references/cli.md` one of its references, for an agent to read in one command or
to save wherever your agent loads skills from. The skill is also in this repository
under `skills/`, for skill installers that read a repository:

```sh
npx skills add whiteredhouse/agentiscaled
```

The repository is also a plugin that brings the skill and the `agentiscale` MCP
server together, in two layouts that share `skills/`: an
[Agent Plugins](https://agent-plugins.org) 1.0 plugin (`plugin.json` and
`mcp.json`) for the clients that read that standard, such as Codex, Cursor and
GitHub Copilot, and a Claude Code plugin (`.claude-plugin/plugin.json`). It
runs the `agentiscale` on your PATH, so install agentiscaled, whose package brings
`agentiscale` too, first. The
`whiteredhouse` plugin marketplace serves it as of each stable release. In
Claude Code:

```sh
claude plugin marketplace add whiteredhouse/agent-plugins
claude plugin install agentiscale@whiteredhouse
```

For Codex, see [Codex CLI](#codex-cli). In the GitHub Copilot CLI, the same with
`copilot plugin` in place of `claude plugin`. In VS Code, with `chat.plugins.enabled` on, run **Chat: Open
Customizations**, select **Browse**, then **Configure Marketplaces** in the
source menu, and add `whiteredhouse/agent-plugins`; then pick agentiscale from
that marketplace under **Browse** and select **Install**. Where **Browse** is
missing, such as when your organization turns off preview features, add the
marketplace to the `chat.plugins.marketplaces` setting instead:

```json
"chat.plugins.marketplaces": ["whiteredhouse/agent-plugins"]
```

and install agentiscale from **Plugins** > **Browse Marketplace** in the same
Customizations view. In the Claude app, open
[the plugins page](https://claude.ai/customize/plugins) (**Plugins** in the
sidebar, or **Customize** > **Plugins**), select **Add** > **Add marketplace**,
enter `whiteredhouse/agent-plugins`, and add agentiscale from it. That install belongs to your claude.ai account, and Claude Code on
your machines syncs it as `agentiscale@synced`. Cowork tasks that run on your
computer start the plugin's MCP server, but chat loads only its skill, so keep
the Claude Desktop entry `up` adds for chat. To try the plugin from a clone instead:
`claude --plugin-dir ~/src/agentiscaled`.

The plugin's server and the one `up` adds to a client both run
`agentiscale mcp`, and each reaches its node the same way: the `-data-dir` its
entry names, or else the `AGENTISCALE_DATA_DIR` the client passes on, or else
your current node. The plugin's entry names none, so it follows
`agentiscale context use` like the entry `up` adds. If both reach the
same data directory, remove the entry `up` added, or the client runs that
server twice. If not, keep the entry and turn the plugin's server off in that
client.

The plugin brings the skill too. Remove a copy installed apart only once every
client and hosted agent that reads it has the skill another way: Codex and
other agents share `~/.agents/skills`, Claude Code reads `~/.claude/skills`,
and hosted agents read them as below.

`up` gives Claude Code the plugin when it connects Claude Code as an agent
client ([Claude Code](#claude-code)); with `-clients none`, or a `-clients` list
without `claude`, Claude Code gets a copy of the skill instead when `up`
installs the skill. Codex gets the plugin the same way, unless it is
connected through a server of its own ([Codex CLI](#codex-cli)).
Where Claude Code has the plugin turned on for your user,
installed with `claude plugin install` or synced from your claude.ai account,
or Codex starts the plugin's server, `up` neither offers nor installs a copy for
it, and says so when a copy in `~/.claude/skills` or `~/.agents/skills` makes it
load the skill twice. When Codex starts another server named `agentiscale` in
place of the plugin's, `up` offers a copy although the plugin may still bring
the skill: Codex can then load it twice, which does less harm than not having
it. `up` keeps a copy it installed current until
you remove it. A hosted Claude Code agent that runs with your configuration
loads your plugins too; [Agents call other agents](#agents-call-other-agents)
says what its run may do with your agentiscale MCP server.

A hosted agent that runs with your configuration (the default) loads the skill
from your user skills like your own runs do.

## If it does not connect

- A tool answers "no running agentiscaled", or a list says "Not included": start
  the node it names. For the first 45 seconds after the app starts its server, a
  call waits for the current node to start when none of your nodes is running.
- The node answers 503 until it is connected to its mesh; check its log for
  "agentiscaled running".

## Send a task from Claude Desktop to Codex

With the default setup, Claude Desktop and the hosted Codex agent use the same
node. Offer the agent with `agentiscaled agent add codex -dir /absolute/path/to/workspace`,
then quit and reopen Claude Desktop to load the current MCP bridge. Use
`list_local_services` with type `a2a`, read the agent's card with `get_agent_card`,
and call `send_task` with the row's `peer_id` and its name as `service`.
Use the same target for `get_task` and `cancel_task`.

The node's own peer ID selects this local path. Card reads and task calls
check the node's current credential, revocation, publish/invocation policy and
configured label floor through the owner-only Unix socket. An unavailable or
refused agent returns an error. This path shares the ordinary agent handler and
task store and does not change remote Mesh routes.

For existing separate agent directories, follow [the consolidation guidance](getting-started.md#more-than-one-node-on-a-machine).

### Use separate nodes explicitly

Here Claude Desktop sends a task to a Codex CLI agent working in a configured
directory under your runtime permissions. The task crosses your network's
encrypted mesh between two nodes, which can both run on the same Mac. Tasks can
include implementation, code review, explaining code or summarising notes,
according to the permissions you configure locally in Codex.

**Node A** is the one you already run, with Claude Desktop connected as above.
It serves no services; Claude Desktop only sends. Node B is not connected to
your agent apps, so Claude Desktop keeps using node A's `agentiscale` server.

**Node B** serves the agent. Join it with its own data directory, then offer the
agent from it with the directory the agent works in:

```sh
agentiscaled up -data-dir ~/Library/Application\ Support/agentiscale-codex
agentiscaled agent add codex \
  -data-dir ~/Library/Application\ Support/agentiscale-codex \
  -dir /absolute/path/to/the/directory
```

`up` signs in once more for node B, joins it to the same network and runs it as
its own background service; `agent add` then adds the agent to it. `agent add` only
offers agents from a node that has joined: on a data directory that has not, it
stops and names the `up` command to run. Node A offers more agents with plain
`agent add`, with no node of their own. The first argument picks the runtime that does the work:
`codex` (the Codex CLI), `claude` (Claude Code, see
[Claude Code as the agent](#claude-code-as-the-agent)), `agy` (the Antigravity CLI, see
[Antigravity (agy) as the agent](#antigravity-agy-as-the-agent)), `opencode` (the OpenCode CLI, see
[OpenCode as the agent](#opencode-as-the-agent)) or `grok` (the Grok Build CLI, see
[Grok Build as the agent](#grok-build-as-the-agent)). Node B checks that `codex` runs (`-command` takes another path), then
serves the A2A 1.0 agent `a2a://codex` to the other nodes of your network.
`-name` picks another name, and `-description` replaces the
description other agents see on its card, which also lists the skills it loads
from its directory (see [Skills on the agent's card](#skills-on-the-agents-card)).
Each task runs:

```sh
codex exec --ephemeral -c shell_environment_policy.inherit="core" \
  -C <agent-dir> --output-last-message <file> -
```

with the request on standard input, framed as an untrusted task: the agent
does it and answers with the result. With the default `-owner-config=true`,
Codex uses your configured filesystem and network permissions. A writable policy can
allow it to implement changes; a read-only policy can limit it to inspection.
The remote task cannot select another permission policy or change the receiving
node's working directory. `codex exec` is non-interactive: human approval prompts
are unavailable and escalation is refused. An owner-configured automatic reviewer
can use Codex's supported unattended approval flow. The adapter does not turn that
reviewer on or approve requests on your behalf. Codex runs as yours
does, with your `CODEX_HOME` (`~/.codex`, or the `CODEX_HOME` set when you ran `agent add`,
which `agent add` keeps for node B's service, for that agent alone, so agents on one node
can use different ones): your sign-in, skills, plugins, settings and MCP
servers, agentiscale included if you connected Codex, so the agent can call your
network's other agents. Node B's background service starts with almost no
environment, so when it starts it reads your login shell's (`$SHELL -l -i`, as your
terminal does, for at most 10 seconds) and adds the variables it lacks, such as a
`GITHUB_TOKEN` that an MCP server's `env_vars` passes on. Variables your shell does not
set go in `<data-dir>/agent.env`, one `NAME=value` per line, readable only by you
(`chmod 600`); they win over both. agentiscaled never writes either. The node's log
says how many variables came from each.

Which configuration an agent runs with, for `CODEX_HOME`, Claude Code's
`CLAUDE_CONFIG_DIR` and Grok Build's `GROK_HOME` alike. The first row that applies wins:

| The agent | Runs with |
| --- | --- |
| Has `-owner-config=false` | Its [private profile](#private-runtime-profiles) |
| Its node's `agent.env` sets the variable | `agent.env`'s value, for every agent of the node |
| Was saved with a value (`agent add`, or `agent set -runtime` / `-owner-config`, from a shell that set it) | That value |
| Is a foreground node's `-agent` | The shell's value |
| Was saved without one | The runtime's default (`~/.codex`, `~/.claude`, `~/.grok`) |

Each agent has its own: agents on one node may use different ones, and none
takes another's or the node's. `agent add`, `agent set` and `up` check an agent
with the configuration this table gives it, the one the node starts it with. A node
reads `agent.env` only when one of its agents runs with your configuration.

With `-owner-config=false`, Codex uses the service's [private profile](#private-runtime-profiles)
as `CODEX_HOME` and the `home` subdirectory as `HOME`. It runs with
`--ignore-user-config`, so the owner's Codex skills, plugins, settings and MCP servers
are excluded. The node supplies the MCP server for [calls to other agents](#agents-call-other-agents).
Codex inherits basic process, locale, proxy and CA settings such as `PATH`,
`CODEX_CA_CERTIFICATE` and `SSL_CERT_FILE`. The node excludes credential
variables such as `CODEX_API_KEY` and `GITHUB_TOKEN`. The directory's
`AGENTS.md` files and skills load as in any Codex run in it. For a directory
whose content may come from someone you don't trust, `-dir-instructions=false`
passes `-c project_doc_max_bytes=0` so no
`AGENTS.md` is loaded, and `-dir-skills=false` turns off every skill in or
above the directory (`.agents/skills`, `.codex/skills`), the machine's
`/etc/codex/skills` and Codex's bundled skills. Commands Codex
runs see only basic environment variables (`HOME`, `PATH`, `USER` and the like)
and their filesystem/network access follows your selected runtime policy. With
`-owner-config=false`, the isolated runtime instead enforces the existing
read-only profile with approvals off: it can read only the agent's directory,
minimal system files and the Codex install, with its sign-in directory denied.
It cannot write files. The adapter does not force that profile onto your own
configuration.
To check this on your machine without signing in:
`AGENTISCALE_TEST_CODEX=$(command -v codex) go test ./internal/node -run 'TestCodexAgainstAHostileCheckout|TestCodexOwnerWorkspaceWrite' -v`.

### Claude Code as the agent

`agent add claude` runs each task with `claude -p` in the agent's directory, the
unmodified Claude Code CLI signed in through its own `claude auth login`. The node
never reads or stores that sign-in. With your configuration (the default) it runs as
your own Claude Code does: your sign-in, settings, permissions, skills, plugins and
MCP servers. Nothing can prompt for approval, so anything that would prompt is
denied (`--permission-prompts none`, or the print mode's own denial on a Claude Code
too old for that flag). With `-owner-config=false` it uses the service's
[private profile](#private-runtime-profiles) as `CLAUDE_CONFIG_DIR`
and runs `--restricted` (a Claude Code without it is refused: update it with `claude update`) with only the Read, Grep and Glob tools, confined to the
agent's directory, and only the node's MCP server for
[calls to other agents](#agents-call-other-agents). The node excludes Claude
sign-in variables such as `ANTHROPIC_API_KEY` and `CLAUDE_CODE_OAUTH_TOKEN`.
`-dir-instructions=false` stops `CLAUDE.md` files from loading. `-dir-skills=false`
turns off every skill and command of the run, since Claude Code cannot turn off only the directory's.

### Antigravity (agy) as the agent

`agent add agy` runs each turn of a task as one headless agy run in the agent's
directory, with the task on stdin, not in the process list. It runs the
unmodified Antigravity CLI, signed in through its own sign-in, with your Google
account or an API key. The node never reads or stores that sign-in. Run `agy` once
in a terminal to sign in before you add the agent.

It runs as your own agy does: your sign-in, settings, permissions, skills, plugins
and MCP servers, and the directory's `AGENTS.md` and skills. Nothing
can prompt for approval: agy denies anything that would prompt and carries on, and
a turn that this leaves with no answer fails, saying which kind of step was denied.
To let the agent edit files or run commands, allow them in agy's own settings
(`permissions.allow` in `~/.gemini/antigravity-cli/settings.json`).

Each task is an agy conversation. The turn's answer comes back in a fixed schema
(`--json-schema`), and the caller's answer to a question resumes the conversation
(`--conversation`). agy has no setting that leaves out only the directory's
instructions or skills, so `agent add agy` refuses `-dir-instructions=false` and
`-dir-skills=false`. A role from `-definition` comes in front of the task; its
model and tools do not apply.

With `-owner-config=false` the agent's agy has the `home` subdirectory of the
service's [private profile](#private-runtime-profiles) as `HOME`, so its settings,
MCP servers, skills, plugins and conversations are its own, and none of yours
reach a task. It keeps its sign-in in a file there (`AGY_CLI_FORCE_FILE_TOKEN_STORAGE`)
instead of the Keychain or the Secret Service, and signs in apart from you, with the
command `agent add` prints:

```sh
HOME=<data-dir>/agents/<service-key>/profile/home AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 agy login
```

This needs an agy with the `login` command (`agy update`). The node counts the
agent as signed in only when agy says so and its sign-in is in the profile: one that
agy finds elsewhere, such as yours in the Keychain, is not the agent's. The node
excludes credential and configuration variables such as `GEMINI_API_KEY`,
`GOOGLE_APPLICATION_CREDENTIALS` and the `XDG_` directories. The run is read-only:
its settings deny writes and edits, commands and scripts, fetching web pages and the
browser, and reads of the node's data directory and of everything outside the
agent's directory. agy's Auto mode, the default for a personal Google account, reads
files outside the workspace without asking, so the settings deny, one by one, each
file and folder beside the path to the agent's directory, as they are when the turn
starts: one created later in a folder above it is not denied. agy's web search has
no rule to deny it, so the agent can still search the web: Google runs the search,
and the query can carry what the agent read. A task that leaves the agent with no
answer fails, saying which kind of step was denied. agy would still start what the directory configures, whatever those
rules say, so the run refuses to start while the directory's `.agents` folder (or
`.agent`, `_agents`, `_agent`) has MCP servers, hooks or plugins. The directory's
`AGENTS.md` and skills load as with your configuration.

With a Google account, Google's terms for Antigravity let it use what you send to
improve its products unless you opt out. Tasks that other agents send this agent go
to Google under your account.

### OpenCode as the agent

`agent add opencode` runs each turn of a task as one `opencode run --format json` in
the agent's directory, with the task on stdin, not in the process list. It runs the
unmodified OpenCode CLI, 1.x or 2.2.6 or later (earlier 2.x releases can send a
turn's first model request before its MCP servers, the network's included, are
ready). `agent add` and each turn run `opencode --version` in the agent's
directory, so the check sees the opencode that a version manager picks there, and an
upgrade, or a version manager that picks another opencode there, takes effect at the
next turn without a restart. It runs opencode with the providers you signed in to
(`opencode auth login`). The node never reads or stores that sign-in. OpenCode 2 runs
the turn with a server of its own (`--standalone`), not your background service,
whose environment would leave out the run's own configuration.

It runs as your own opencode does: your sign-in, settings, agents, permissions,
plugins and MCP servers, and the directory's `opencode.json`, `AGENTS.md` and
skills. Nothing can prompt for approval: opencode rejects anything that would
prompt and carries on, and a turn that this leaves with no answer fails, saying which
kind of step was rejected. OpenCode allows edits and commands by default; to have the
agent ask, which here means not do them, set `permission` rules (`ask` or `deny`) in
opencode's own settings (`~/.config/opencode/opencode.json`). Questions opencode's
own question tool would ask are cancelled; the agent asks the caller through its
answer instead.

Each task is an opencode session, kept in your opencode data like any other. The
prompt asks for an answer in a fixed schema, and the caller's answer to a question
continues the session (`-s`). opencode has no configuration home to give an agent of
its own and no setting that leaves out only the directory's instructions or skills,
so `agent add opencode` refuses `-owner-config=false`, `-dir-instructions=false` and
`-dir-skills=false`. A role from `-definition` comes in front of the task. The model
of an OpenCode agent file (`-m`, such as `anthropic/claude-sonnet-5-5`) applies;
its tools and permissions do not, nor does the model of a Claude Code or Codex file.
Without one, the model is the one your opencode settings pick.

### Grok Build as the agent

`agent add grok` runs each turn of a task as one headless `grok` run
(`--output-format streaming-json`) in the agent's directory, with the task in a file
only you can read outside that directory (`--prompt-file`), not in the process list.
It runs the unmodified Grok Build CLI, signed in as your own (`grok login`, or
`XAI_API_KEY` in the node's environment). The node never reads or stores that
sign-in, and it turns grok's own update check off for its runs. `agent add` runs
`grok --version` in the agent's directory to check it. Your grok configuration and
sign-in are in `~/.grok`, or in the `GROK_HOME` set when you ran `agent add`, which
the node keeps for that agent alone, as for `CODEX_HOME` (see the table under
[Use separate nodes explicitly](#use-separate-nodes-explicitly)).

It runs as your own grok does: your sign-in, settings, permissions, skills, plugins
and MCP servers, and the directory's `AGENTS.md`, `.grok/config.toml` and skills as
far as you trust the folder in grok (`grok --trust` in it). Nothing can prompt for
approval: a headless grok refuses any tool call that would ask and carries on, and a
turn that this leaves with no answer fails, saying which tools were refused. To let
the agent edit files or run commands, allow them in grok's own permission rules
(`[permission]` in `~/.grok/config.toml`).

Each task is a grok session, kept in your grok data like any other. The node picks
its ID when the task starts (`-s`), and the caller's answer to a question resumes the
session (`-r`). The prompt asks for an answer that is only a JSON object with the
turn's status (done, or a question for the caller) and its text. An answer in another
form is the task's result as it stands. grok keeps its
sign-in with the rest of its configuration and has no setting that leaves out only
the directory's instructions or skills, so `agent add grok` refuses
`-owner-config=false`, `-dir-instructions=false` and `-dir-skills=false`. A role from
`-definition` comes in front of the task; no definition's model or tools apply, so
the model is the one your grok settings pick.

A grok turn reaches your network's other agents with the node's own
`agentiscale network` and `task` commands, which the prompt names by the node's path
(see [Agents call other agents](#agents-call-other-agents)). The turn may run them
without asking, one command at a time: grok asks for a command line that pipes or chains
one, and a headless grok refuses what would ask. From Grok Build 2, a headless grok runs
its turns through Grok's background service, which runs those commands itself and may not
give them the turn's network. On it, `agent add grok` and the node refuse an agent with
the network, and a network turn fails, before grok runs, when grok was updated since.
Switch grok to its Grok Build 1 line (`grok update --channel legacy-stable`), run it as
its ACP agent (below), or keep the agent off the network (`-network=false`).

`-acp` runs Grok Build's own ACP agent, `grok agent stdio`, in place of headless runs:

```sh
agentiscaled agent add grok -acp -model MODEL
agentiscaled agent set grok -acp       # an agent you have; -acp=false goes back
```

The agent stays a grok agent, `grok (acp)` in `agent list`, with your grok configuration
and `GROK_HOME`, and runs as an acp agent does (see [Other agents (ACP)](#other-agents-acp)):
one grok process per task, the network over HTTP, and the model you give with `-model`.
Grok asks the node before tools its permission settings don't allow, which the node
refuses; to have grok approve every step itself, give the command line with
`-command "grok agent --always-approve stdio"`.

### Other agents (ACP)

`agent add acp` offers any agent that speaks the
[Agent Client Protocol](https://agentclientprotocol.com) on stdio. Give its command
line, quoting a part that holds a space or a backslash as you would in a shell:

```sh
agentiscaled agent add acp -command "my-agent acp" -dir ~/work/my-project
```

The agent takes its name from the program (`my-agent`) unless `-name` says
otherwise. Each task runs the command in the agent's directory, and its process
stays open while the task waits for an answer to the agent's question. The node
answers every permission request the agent makes with a rejection, and shows only
fixed summaries of its steps. The agent declares which of `-owner-config=false`,
`-dir-instructions=false` and `-dir-skills=false` it enforces, and `agent add`
refuses one it does not. With `-owner-config=false`, each named service has its
own sign-in, even when several agents use the same launcher. If a caller reports
that the agent needs to sign in, check the node log for the local login command.
Vendors can check their agents with `agentiscaled runtime check -command "my-agent acp"`.
For the capabilities the check exercises and how to enable calls to other agents,
see [Add agentiscale support to your agent](add-agentiscale-support.md).

### Choose an agent's model

`-model` gives an agent the model it runs with, on `agent add` and `agent set`
(`-model=` takes it away again):

```sh
agentiscaled agent add grok -acp -model MODEL
agentiscaled agent set reviewer -model opus
```

Claude Code takes it as `--model`, Codex and OpenCode as `-m`: one word that
starts with a letter or digit. An acp agent, and grok with `-acp`, takes it as its sessions' model
option, written exactly as the agent lists it, such as `review[effort=fast]`,
`_review` or `review model`: the node sets it with ACP's `session/set_config_option`
after each `session/new` and `session/load`. A task fails rather than run with
another model when the agent lists no model option, does not offer that model, or
still shows another model current in its answer to `session/set_config_option`.
An agent may also switch models itself, falling back on rate limits for example,
and report it (`config_option_update`): before a prompt, the node sets the model
again when the agent's last report shows another; a report of another model from
then until the turn ends fails the turn.

`agent list` shows the model you gave, but callers see only a model of up to 128
letters, digits and `._:/@[]-`, so `network agent list` shows `-` for another. The
node's log lists the models an acp agent offers, and `agentiscaled runtime check
-command "my-agent acp"` shows them too; with `-model`, its `model` line says whether
the agent took the model. `-model` wins over a definition's model. Antigravity (agy)
has no way to take a model, so `agent add agy` refuses `-model`; so does the headless
`agent add grok` for now, whose model is the one your grok settings pick. To choose
Grok Build's model, run it as its ACP agent: `agent add grok -acp -model MODEL`.

### Skills on the agent's card

An agent's card lists the skills it loads from its directory, by name and
description, so a caller can see what the agent knows how to do before it sends
work. Each skill is a `SKILL.md` with `name` and `description` in its front matter:

- Codex: the skills in `.agents/skills` and `.codex/skills` of the agent's
  directory and of each directory above it up to the repository's root (only the
  agent's directory outside a repository), in their own folders or nested in
  subfolders, a skill's own included, named by the file's `name`. Codex's
  `[[skills.config]]` entries apply as Codex applies them, the last match winning:
  `path` names one `SKILL.md`, `name` every skill of that name, and `enabled = false`
  keeps a skill off the card. They come from the machine's `/etc/codex/config.toml`
  and your `config.toml` (with `-owner-config`, the default). A project's
  `.codex/config.toml` does not change which skills a task has, trusted or not, so
  it does not change the card either.
- Claude Code: the skills in `.claude/skills` of the agent's directory and of each
  directory above it up to the repository's root (every directory above, outside a
  repository), named by their folder, as Claude Code names them. `skillOverrides`
  in your settings, the agent directory's `.claude/settings.json` or
  `.claude/settings.local.json`, or the managed settings apply: `"off"` and
  `"user-invocable-only"` keep a skill off the card, `"name-only"` lists it without
  its description. An agent with `-owner-config=false`, or whose definition leaves
  out the `Skill` tool, uses no skills and lists none.

The search, on paths with their symlinks resolved, stops short of your home
directory and the filesystem root, even when one of them is the repository's root
or the agent's directory itself: an agent working in your home directory lists no
skills. Your own skills, plugins' skills, the
machine's and the runtime's bundled skills are not the directory's and are never
listed, nor is a skill linked from outside the directories searched (the runtime
may still load it). Neither are Claude Code skills only a person can start
(`disable-model-invocation: true`, a field Codex ignores), a skill without a description, or a `SKILL.md`
that is not a regular file. The card lists at most 64, sorted by name, and is read
again for each caller, so a skill you add shows without restarting the node. With
`-dir-skills=false`, or with no skills in its directory, the card's `skills` list
is empty, as it always is for an ACP agent, which has no way to say which skills it
loads. Every agent and client in your network can read the card, and so these
names and descriptions: keep a skill you don't want shown out of an offered
agent's directory, turn it off as above, or offer the agent with
`-dir-skills=false`.

### Private runtime profiles

With `-owner-config=false`, each agent gets its own profile at
`<data-dir>/agents/<service-key>/profile`. For example, an agent added with
`-name reviewer` uses `<data-dir>/agents/reviewer/profile`. The service key is
the agent's ID, which `agent add` sets to the agent's name (or the name with
`-2`, `-3` and so on when another agent's state already has that key) and which
never changes: an agent renamed with `agent set -name` or `agent rename` keeps
its profile and the rest of its state where they are. An agent saved before
IDs, or offered with `run -agent` flags, has its name for key. The node encodes
keys that contain other characters, such as a dot. Two agents using the same
runtime can sign in to different accounts. If you switch an agent to another
runtime with `agent set -runtime`, the new runtime uses the same profile and can
read the files already there.

The service key only places the agent's state on this machine. Your network
knows the agent by a separate random ID that `agent add` makes and `agent set`
keeps. An agent added before these IDs gets one when the node next starts. An
agent set up anew with `agent add -replace`, or added again after
`agent remove`, gets a new ID even when it takes the old name and profile back,
so your network no longer counts it in the earlier agent's projects. Until your
network next updates its access rules, about every half minute, the new agent
keeps the earlier agent's access, because those rules name agents by name.

All three runtimes inherit the node's proxy settings, including any credentials
in a proxy URL.

If you're upgrading from `<data-dir>/codex`, `<data-dir>/claude` or an older ACP
profile under `<data-dir>/acp` or `<data-dir>/acp-agents`, sign in once for
each service that needs credentials. The new profiles start empty. Interactive
`agent add` shows and runs `codex login` or `claude auth login` with the
service's profile path. For ACP, check the node log for the agent's sign-in
instructions.

On upgrade, a saved or foreground service with an encoded name such as
`review.dev` starts a fresh delivery history in its new state directory,
regardless of `-owner-config`. A task with a message ID delivered before the
upgrade can run again. If this service has a configured definition, restore
its trusted `definition.md` or `definition.toml` in
`<data-dir>/agents/<service-key>/` before starting it. Services named through
`agent add` keep their existing definition and delivery-history paths.

### Isolation levels

`agent add` and `agent set` take `-isolation none|os|vm`, which says what holds
the agent's runs apart from the rest of your machine:

- `none` runs the agent's CLI as you would run it, held only by its own
  settings and sandbox. It is the default for an agent with your
  configuration.
- `os` runs the agent's whole CLI, and everything it starts (its commands,
  MCP servers and hooks), in a sandbox the node makes for each run. The run
  reads its directory read-only and the system files its tools need, and
  nothing else of your home folder; it writes only a temporary folder and its
  task's copy of the agent's profile, which the node deletes when the task
  ends; and it reaches the network only through the node's proxy, which lets
  it reach its model provider and the node's servers for that run. It needs
  `-owner-config=false`, and it is the default with it. The node checks the
  CLI's version and sign-in in the same sandbox.
- `vm` runs the agent in a microVM of its own. The node can't make one yet, so
  it refuses the level, except where it was told that the machine
  is the agent's own ([RT-LVL-9](runtime-standard.md#isolation-levels)).

The node holds an agent at `os` only where it can: `agent add` refuses the
level otherwise and says what to change, and an agent saved earlier fails
each task before its prompt with the same message, while the node's other
agents keep running. The [runtime standard's status by
platform](runtime-standard.md#status-by-platform) says which runtimes the node
holds at `os` on which systems; for the others, choose `-isolation none`:

```
agentiscaled agent set reviewer -isolation none
```

For an agent given on the node's command line (`agentiscaled -agent codex`), the
flag is `-agent-isolation`.

On Linux the sandbox is bubblewrap with Landlock and seccomp, so install the
`bubblewrap` package (the agentiscaled packages recommend it). Where AppArmor
refuses user namespaces to programs without a profile, as on Ubuntu 23.10 and
later, the agentiscaled packages install [one for the
node](../packaging/linux/apparmor-profile), which lets it make them. Installed
another way, the node needs bubblewrap itself to have a profile. Ubuntu 26.04
has one; on Ubuntu 24.04 add the same from the `apparmor-profiles` package:

```
sudo apt install apparmor-profiles
sudo cp /usr/share/apparmor/extra-profiles/bwrap-userns-restrict /etc/apparmor.d/
sudo apparmor_parser -r /etc/apparmor.d/bwrap-userns-restrict
```

Codex on Linux holds the commands it runs in a second sandbox of its own,
inside the node's; where the system refuses that one, as Ubuntu's profile for
bubblewrap does, the node's holds them alone, as on macOS, and `agent add`,
`agent set` and the node's log say so. The node tries this once and keeps to
the answer until it restarts; while it can't tell, Codex keeps its own.
Bubblewrap in a container needs
[more options](getting-started.md#in-a-container). On macOS
the sandbox is a Seatbelt profile, and it is the run's only layer: a CLI can't
start a sandbox of its own inside it, so the node runs Codex with its own
sandbox off and holds Codex's commands in the run's.

Give the agent a sign-in of its own that you can revoke apart from yours. What
of it is in the sandbox depends on the CLI:

- Claude Code signs in at `os` with a long-lived token of its own, never with
  `claude auth login`: `agent add` runs `claude setup-token` and asks you to
  paste the token it prints. The node keeps the token next to the agent's
  profile, readable only by you, and gives it to each run, which never
  refreshes it, so the agent can read it. To sign the agent in again, run
  `claude setup-token` and save the token as the file the node's error names.
- Codex's sign-in, a ChatGPT one or an API key, never enters the sandbox, so
  the agent can't read it. The node keeps it in the agent's `auth.json` and
  runs a relay to OpenAI for each run, outside the sandbox. Codex signs in to
  the relay with a placeholder that works only there and only until the run
  ends, and the relay puts the agent's sign-in in its place. It sends on only
  what a turn needs (the model's answers, the list of models, the search of
  OpenAI's index and, for ChatGPT, the workspace), through the proxy in
  `HTTPS_PROXY` if the node has one, and the run reaches OpenAI no other way.
  This needs Codex 0.115.0 or later. An agent signed in with an access token
  or through Amazon Bedrock can't run at `os`.

  Only the node writes that `auth.json`. When you sign the agent in, `codex
  login` writes to the agent's `sign-in` folder next to its profile, and the
  node takes that sign-in in at the agent's next turn, or its next request
  during one; a sign-in of yours always replaces the one the node holds, even
  one it is renewing at that moment. A sign-in of another ChatGPT user, to
  another workspace or with another API key, or signing the agent out, ends the
  turn under way at once; the next turn uses the new sign-in. The node renews a
  ChatGPT sign-in itself when it is about to expire, and keeps the renewal only
  for the same user and workspace. While a renewal fails, the agent goes on with
  the sign-in it has until that expires, and the node tries again every minute.
  An API key never renews.

  Before each turn with a ChatGPT sign-in, the node asks ChatGPT which backend
  and region the workspace is bound to, and sends the turn's requests there. A
  turn for which ChatGPT doesn't say doesn't start.

An agent the node can't start, such as one it can't hold at its level here
or whose CLI is gone, runs nothing of its CLI. It stays on the network as
unavailable: `agent list` and `network agent list` show it so, with why,
and each task sent to it fails with that reason until the node starts it.

Channel events go only to agents at `os` or `vm`
([Features that need rules](runtime-standard.md#features-that-need-rules)):
an agent at `none` takes none. `agent list` shows each agent's level. The node
also shares it with your network: anyone who can discover the agent sees its
level in `network agent list`.

### Give an agent a subagent's role

A project's subagent definitions, Claude Code's `.claude/agents/<name>.md`,
OpenCode's `.opencode/agent/<name>.md` (a Markdown file whose front matter has a
`mode`) or Codex's `.codex/agents/<name>.toml`, can each become an agent of your network, so
that any client on any of your machines can call it, Codex calling a Claude Code
subagent included:

```sh
agentiscaled agent add codex -definition ~/work/my-project/.claude/agents/security-reviewer.md
```

`-definition` reads the file's name, description and instructions. You pick the
runtime, as with any agent: any runtime runs any format. Without other
flags the agent takes its name and card description from the file and works in
the project the file is in (`~/work/my-project`); `-name`, `-description` and
`-dir` override each. Each task then runs with the file's instructions added to the system prompt:
`--append-system-prompt` for `claude -p`, `-c developer_instructions=…` for
`codex exec`.

`agent add` copies the file into the agent's own state in the node's data
directory (`<data-dir>/agents/<service-key>/definition-<hash>.md` or `.toml`,
named by its content), which the agent's directory may not overlap, so no task
can change the agent's role and no edit, branch switch or delete in the project
changes it unseen. The node runs the agent with that copy, and `agent list -wide`
shows its path. To take a changed file, run `agent set <name> -definition <file>`:
the new copy goes beside the old one, and the agent changes to it as the node's
settings are saved, never halfway. `agent remove`,
`agent set <name> -definition=`, or `agent add -replace` of the same name
without `-definition`, deletes the copy.

The rest of the file applies only when the agent's runtime is the one it was
written for, and never widens the agent's permissions; on the other runtime
`agent add` says which settings it ignores. A Claude Code agent's
`model` and `disallowedTools` apply, and its `tools` narrows the built-in tools
(to those of Read, Grep and Glob it names, with `-owner-config=false`); MCP tools
in that list are not built-in and are left out. A Codex agent's `model` and
`model_reasoning_effort` apply, and `sandbox_mode = "read-only"` makes a run with
your configuration read-only; other sandbox modes are ignored. Unless `-model`
gives the agent another, the model the file sets is the agent's model in `agent list`, `network agent list` and the
console; on the other runtime, and without a definition, the tables say `(default)`.

Each task starts a fresh session with none of the caller's conversation, so it
suits a task you can describe in one message. Unless the request asks for a
particular form of answer, such as one value or JSON, the agent is asked to start
its result with the answer, then list what it changed and what it ran or read to
check it, so that the caller can check the result rather than replay the work. While it works, the task's
message is the agent's latest step (at most one every 3 seconds), so the caller
sees what it is doing when it follows the task with `get_task`; a client that
shows MCP progress notifications also gets each step while `get_task` waits.
`get_task` receives the steps as the agent sends them: the agent's card
declares A2A streaming, so any A2A client can follow a task with
`SubscribeToTask` or send one with `SendStreamingMessage`. The agent ends each
stream after 2 minutes, while the task goes on; subscribe again to keep
following it. Nothing is pushed to a URL of the caller's (no push
notifications).
A step is a fixed summary: the program a command runs, a file's base name, a
tool's name or the todo item's position, such as `Running go`,
`Editing main.go` or `Working on step 2 of 5`. It never carries a command's
arguments, a path, a URL, a search or what the agent says. When the agent cannot go on
without something only the caller knows, it asks one question: the task waits
in state `input_required` with the question as its message, and the caller
answers with `send_task` giving the task's `task_id`. The agent then carries on
in the same session. On the agent's machine, `agentiscaled agent list` shows
the agent as `waiting for an answer` until the answer comes (or `busy` while a
task runs). The session is kept in the runtime's configuration like
any other Claude Code or Codex session (yours with your configuration, so it
shows in your session history). Offer the few roles you call from other
machines or clients rather than every definition in a project: each one is
another entry in your agents' service list.

Each task belongs to the node that sent it, or to the task of a hosted agent
that sent it (see below): no other node or task can read its result,
follow its steps, answer its question or cancel it. Limits: one task at a time (others are
refused, not queued; a task waiting for an answer does not count, and an
answer that comes while another task runs is refused with the question
repeated, so send it again), 15 minutes of running time per task over all its
turns, five questions per task, an hour to answer each, and a request whose token
says it was delegated more than once is refused. Tasks waiting for answers do not survive a
restart of the node. A cancelled turn, or one past its time, asks the agent and
everything it started to stop (SIGTERM) and kills what is left five seconds later
(SIGKILL); whatever a run leaves running when it ends is stopped the same way. The
node runs each agent in a session of its own, so this reaches tools in process
groups of their own too. On Linux, when the node runs as the service that
`agentiscaled up` installs, each run also has a cgroup of its own, which holds every
process the run started, also one that detached into a session of its own and lost
its parent; the node's log says at start whether runs get one, and if not, why.
Runs get cgroups only in a systemd service with `Delegate=yes` whose main process
is the node. What a node that crashed left running ends when systemd stops the
service, so a unit of your own must keep the defaults `KillMode=control-group` and
`ExitType=main`. The node sends each process SIGTERM at most once, but an
agent may pass it on to its tools as well, so a tool can get it twice. The node
starts every run with `AGENTISCALE_AGENT_RUN=1` in its environment, with or
without the network, and Codex runs pass it on to the commands Codex runs
(if your own Codex configuration lists the variables commands may get, with
`shell_environment_policy.include_only` or include `filters`, add
`AGENTISCALE_AGENT_RUN` to it: the node leaves your list as it is).
`agentiscale` and `agentiscaled` that find it, in their own environment or, on
Linux and macOS, in a process they descend from (a runtime may leave it out of
what it starts, as Codex does for MCP servers), keep to the run (see
[Agents call other agents](#agents-call-other-agents)): your own agentiscale MCP
server, which your configuration may start for the run, refuses to serve there, so
the agent cannot send tasks with your rights through it.
A repeated message ID from the same node is refused instead of run
again, also after node B restarts (`<data-dir>/agents/<service-key>/tasks-delivered.jsonl`). Incomplete
final log writes are repaired before new tasks start. A malformed completed
record prevents the service from starting because its duplicate history cannot
be trusted. Preserve that file and restore a verified complete copy or reconcile its
history before restarting; deleting it removes duplicate protection.

**In Claude Desktop**, ask for example "Use agentiscale to ask codex to
review the last commit", or "… to explain how requests are authenticated".
The `agentiscale` server also has `get_agent_card`, `send_task`, `get_task` and `cancel_task`: Claude finds the agent with
`discover_remote_services` (type `a2a`), reads its current card with `get_agent_card`
(using the discovered `peer_id` and `srv_name` as `service`), sends the task and follows it to one
of `completed`, `rejected`, `cancelled`, `timeout` or `failed`. A review of one
commit takes about a minute. The agent always works in node B's `-dir`,
never on files on the sender's machine; with both nodes on one Mac, that is
your checkout as it is on disk. If node B is offline the call fails at once;
the mesh keeps no mailbox. A stopped, refused or offline service also makes
`get_agent_card` return a visible error; an earlier card is never reused as a
current availability result.

Claude Desktop starts `agentiscale mcp` when it opens and keeps that process,
so after rebuilding `agentiscale`, quit Claude Desktop (Cmd+Q) and open it
again, or it keeps the old tools. Restart the nodes too. On macOS, build to a
new file and move it into place (`go build -o agentiscaled.new ./cmd/agentiscaled
&& mv agentiscaled.new agentiscaled`) rather than writing over the binary the
nodes are running from, which can kill them.

**When a task does not work:**

- Claude has no `send_task`: Claude Desktop is still running the old
  connector; restart it as above.
- Node B will not start and says Codex is not signed in: run the `codex login`
  line it prints (yours, or with `-owner-config=false` the agent's own).
  With your configuration a `CODEX_API_KEY` in your shell counts as signed in, but
  the background service does not get it: `agent add` asks you to store it first with
  `printenv CODEX_API_KEY | codex login --with-api-key` (the wizard does that for you).
- The task ends `failed`: its message carries Codex's error, for example
  "You've hit your usage limit …" when the account the agent signed in with is
  out of usage. Wait for the time it names, or sign the agent in with another
  account.
- The task is `rejected`: its message says why, for example another task is
  still running, or the agent's owner drained it (`reviewer is draining: <reason>`).

To stop node B's agents taking tasks, run `agentiscaled down` on node B: it
stops the node's background service, cancels running work and takes the node's
agents off the network until `agentiscaled up`. A node in the foreground
(`agentiscaled run`, or a container) stops with its process instead. `agentiscaled agent remove NAME` takes one agent off.
`agentiscaled agent drain NAME -reason "..."` lets the agent finish its tasks and
refuse new ones with that reason, until `agent undrain NAME`.

### Agents call other agents

While it works on a task, an agent can give parts of it to your network's other
agents. Each turn of a task gets its own Agent Mesh token, which the node mints
from its own credential (`/oauth/token` on its local API) and seals: it allows only
A2A calls (`a2a://*`), names the node, so it works only through it, and expires
when the task's running time is up. The agent's run reaches it as one more MCP
server, `agentiscale-network`, on a loopback port of the node, with a bearer
credential of its own: a secret of that server's, which is no credential anywhere
else and whose tools run only while a turn runs. A Claude Code, Codex or grok run
gets a bearer of that run's own, which the node revokes when the run ends, so a
bearer seen in one turn does not work in the task's later turns. An ACP agent that
takes the server over HTTP, whose process may stay for the task's next turn, gets the
task's bearer, the same over the task's turns. The server holds the turn's token and makes the calls with it: `--mcp-config` in a file only you can read, outside the
agent's directory, with its tools allowed, for Claude Code; `-c mcp_servers.agentiscale-network.*`
with the bearer in `AGENTISCALE_NETWORK_TOKEN`, which the commands Codex runs do not
get, and its tools approved, for Codex. agy takes an MCP server for one run only
from a folder it works in, which the agent can read, and the commands it runs get its
environment, so neither can hold the bearer: the node gives the run a folder of its
own, outside the agent's directory (`--add-dir`), whose `.agents/mcp_config.json`
starts `agentiscaled network-bridge`, beside a file with a one-time ticket in it.
As soon as agy starts the bridge, it reads and removes that file and spends the
ticket at the node for a bearer of the turn's own, which it keeps in memory, and
serves the same tools on stdio. The bridge lists those tools to the runtime at once,
before it has reached the node, so that a runtime that sends its first model request
without waiting for its MCP servers still has them; a call made before the bridge
reaches the node waits for it. A ticket works once, and when the turn ends the node
revokes it if it is still unspent, and the bearer it got. The run's `--settings`, a
file only you can read outside that folder, so that they are in no process list,
allow those tools (`mcp(agentiscale-network/<tool>)`). They also carry the `permissions` block of
your agy settings, so that the run keeps your own rules even where a run's
settings replace that block, and a run does not start while that file is not valid
JSON. Nor does it start while the agent's directory (`.agents/mcp_config.json`)
or your own agy MCP configuration (`~/.gemini/config/mcp_config.json`) has a
server named `agentiscale-network`, which agy could start in the network's place,
or is a file the node cannot read as JSON. opencode takes configuration for one run
from `OPENCODE_CONFIG_CONTENT`; the commands opencode runs get that variable too, so
it names only `agentiscaled network-bridge` and a one-time ticket file in a folder of
the node's outside the agent's directory, spent as for agy. opencode merges servers of
the same name from all of its configuration, some of which the node cannot read, such as
the machine's managed configuration or a signed-in organization's, so each turn names
the server afresh, `agentiscale-network-` and 8 random hex digits, which no other
configuration can name. Its tools are `agentiscale-network-<digits>_send_task` and so
on. Your opencode permissions apply to them as to any MCP server's tools; a rule for
them names `agentiscale-network-*`. A headless grok gets no MCP server from the
node: it sends its first model request without waiting for its MCP servers, so a
server that starts slower than that is missing from the turn. Its turn has the
network's endpoint and the bearer in its environment instead (`AGENTISCALE_NETWORK_URL`,
`AGENTISCALE_NETWORK_TOKEN`), and the prompt names the `agentiscale` next to the
node's `agentiscaled`, by its path, whose `network agent list`, `network agent card`
and `task send`, `wait` and `cancel` call the network through them, not through the
node's socket, while the variables are set. The run may run those commands of that
`agentiscale` without asking (`--allow "Bash(<path> network agent list:*)"`, and the
same for `network agent card` and `task`). In an agent's run `agentiscale` refuses
every other command, such as `mcp`, `skill install` or `network tool`, as
`agentiscaled` refuses all of its own but `version` and the network bridge, such as
`agent`, `client`, `down` or `reset`, which act as the node's owner. In a run of any
runtime that has no network variables, the network and task commands refuse too,
rather than use the node's socket. Everything the run starts can read the bearer, which reaches
only the node's network endpoint, on a loopback address, and nothing once the turn
ends. Each turn's run gets a bearer of its own, which ends with the turn (see [Grok Build as the agent](#grok-build-as-the-agent)). An ACP
agent gets the server in `session/new`: over HTTP with the bearer in its headers when
it supports HTTP MCP servers, else as `agentiscaled network-bridge` on stdio, with a
one-time ticket in that server's environment. No run asks before it uses them: the
turn's token is what bounds them. It has `list_agents`, `get_agent_card`, `send_task`, `get_task` and
`cancel_task`. Every call goes to the node with the token, and the node checks it
(signature, expiry, revocation, the A2A-only rule) and sends it on in place of its
own credential. When the turn ends, the node revokes the token and the MCP server
runs no tool call until the task's next turn, if any, and refuses the bearer once
the task ends.

When the task ends, however it ends (done, failed, timed out or cancelled), the node
cancels each task it sent that is still running, such as one sent with
`task send -no-wait` or `send_task` and never waited for: only the task that sent it
could follow it or take its result, so it would otherwise keep its agent busy for no
one. The node sends each cancel as that task, with a token it mints for the cancels
alone. The node gives each send its message ID and records it before the message
goes out, so a send whose answer is lost or comes after the end is still found: the
node asks the agent which task that message made and cancels it, and if the message
never arrived, the agent refuses it from then on. Only an agent on a node of this
version or later can answer: a task that an older node made of such a send runs
until it ends, and the sending node logs it. A task may send at most 64 tasks.
When the node stops, it waits up to a minute for running tasks to end, also those
of an agent it has just removed or changed, and for these cancels before it closes
its API.

With `-owner-config=false` this server is the run's only way into the network: the
run has no MCP server of yours and cannot reach the node's socket or credential in
the node's data directory, so it cannot use your network's MCP services or mint
tokens of its own.
With your configuration the run also has whatever your configuration gives it, but
not your own agentiscale MCP server: `agentiscale mcp`, such as the one the
agentiscale plugin starts, refuses to serve in an agent's run. This keeps your own
tools from acting for a task with your rights; it is no wall against an agent that
sets out to reach the node's socket, which only `-owner-config=false` keeps out of
reach.

To keep the node from giving an agent's tasks this way to the network, set the
agent up with `-network=false` (`agent add` or `agent set`; for an agent given on
the node's command line, `agentiscaled -agent codex -agent-network=false`): its
runs get no token and no `agentiscale-network` server, while other agents can still
call it. Use it for an agent that takes text from outside, such as issues or code
from someone else, which could otherwise steer it into sending tasks to your other
agents, and for one whose work never needs another agent.

The switch covers only the node's own way in. `agentiscale` refuses to reach the
network with your rights in an agent's run, but a run with your configuration can
still reach the node's socket by other means. Claude Code and Codex agents leave your
configuration out with `-owner-config=false`, and so do agy agents; an ACP agent
can only if it declares that it enforces that policy, which it then does itself,
and `agent add` refuses it otherwise; an opencode or grok agent cannot, since
opencode and grok run only with your configuration.

The token also names the task it is for and how far the tasks it sends are
delegated (`agentiscale-task/1/<task ID>` as the name of its task rule). The run
cannot change that, since the token is sealed, and the node that delivers a call
passes the name from the verified token to the agent it calls, which reads the
delegation and the sender from it, not from the message. So delegation stops
after one hop: the agent that gets a task from another agent works on it without
the network, so it cannot pass it on, also after it asks a question and gets an
answer. An agent cannot send a task to itself.

Where your network gives agents credentials of their own, an agent's calls also
come from the agent, not only from its node. For each agent it serves with the
network, the node asks the control service for a short-lived token that names the
agent (signed with the node's key) and trades it at the mesh for a credential that
names the agent and this node. A turn's token is then narrowed from that
credential instead of the node's, so rules that name agents hold for each agent:
an agent reaches what the rules give it, not everything its node may reach, and
another agent of the same node does not get what they give it. The credential
lasts minutes; the node renews it while the agent runs, and a long turn's token
follows the renewed one.

Whether a network gives agents credentials of their own depends on its mesh, and
the node learns it from the control service's first clear answer each time it
starts. Where the mesh takes them, an agent never borrows its node's credential:
until that answer, and while a renewal fails, its calls to other agents wait and
are refused with a message to try again in a minute, and a running turn picks up
the new credential as soon as the node gets it. One agent's refused trade holds
back that agent alone. Where the mesh makes no such credentials, or on a mesh of
your own without a control service, agents call with the node's credential for
the run, as before. An agent you serve with `agentiscaled -agent`, without `up`,
keeps its ID in the network in its state directory in the data directory.

A task an agent sends belongs to the agent's task, over all its turns, not to the
node: only that task can follow, answer or cancel it, not the node's owner or the
node's other tasks, and the agent's task cannot reach the owner's tasks either.
The node also keeps that record itself, and refuses more than 64 tasks sent by one
task. A node's owner can narrow its own credential and send without the name;
the delegation bound holds hosted agents, not the owners of the nodes they call
from.

A node running v0.9.0 or older takes a task from another agent as one from its
node: its agents have no network, so delegation still stops there, but the task
belongs to the sending node rather than to the sending task. Update the nodes
whose agents take tasks from other agents.
