# Runtime standard

A runtime is how agentiscaled runs one kind of hosted agent: `codex`,
`claude`, `agy`, `opencode`, `grok` and `acp`. This page lists the rules every
runtime must meet. Read it before you add a runtime or change one.

If you build an agent of your own, you don't need this page: follow
[Add agentiscale support to your agent](add-agentiscale-support.md). The `acp`
runtime meets these rules on behalf of the agents that use it, grok run
with `-acp` included.

## How the rules are used

- Each rule has an ID, such as RT-RUN-2. Reviews and pull requests cite the ID.
- The conformance suite (`internal/node/conformance_test.go`) checks the rules
  that can be checked the same way for every runtime, against the same fake
  of each runtime's CLI that its unit tests use. Every runtime has an entry
  there, and a test fails if one is missing. A case names the rule it guards and must fail when that behaviour
  is removed.
- Each runtime also has a test that runs its real CLI (RT-TEST-2).
- A pull request that adds or changes a runtime says which rules it touches,
  and updates the status table at the end of this page. A test
  (`internal/node/standard_test.go`) keeps the table whole: one row per rule,
  one column per runtime, each value Yes, Partly, No, Not checked or Up to the
  agent, and Yes for every runtime on the rules the suite checks. It also
  fails when a test cites a rule this page doesn't define.
- A rule a runtime cannot meet is written in its row of the status table, with
  the reason.

## Runs

| ID | Rule |
| --- | --- |
| RT-RUN-1 | One run of the agent per turn. Nothing adds a second model run to a turn, such as a classifier or a retry, without a check with the real CLI that the extra run can't run tools or use up the task's deadline. |
| RT-RUN-2 | Stopping a turn stops every process it started, including tools the CLI put in process groups of their own: each gets SIGTERM, then SIGKILL after a grace period. On Linux with a cgroup delegated to the node, each run has a cgroup of its own, and the kill is of the whole cgroup. |
| RT-RUN-3 | When a task ends or is cancelled, the tasks it sent to other agents are cancelled too. |

## Turns

| ID | Rule |
| --- | --- |
| RT-TURN-1 | The node picks the session ID before the run where the CLI allows it. Otherwise it reads the ID from the CLI's first event. A session ID is checked before it is passed back to the CLI. |
| RT-TURN-2 | A question to the sender ends the turn with the turn's session, and the sender's answer continues that session in the next turn. The answer is framed as untrusted, like the task. |
| RT-TURN-3 | The turn ends with an answer in the turn schema (`done` or `needs_input`). The CLI enforces the schema where it can; otherwise the prompt names it and the node parses it. Plain text counts as the result. |
| RT-TURN-4 | A turn with no answer, or with an empty question, fails the task instead of completing it with nothing. |
| RT-TURN-5 | A turn that ended because a tool or command was refused fails with an error that names what was refused. |

## Network access

| ID | Rule |
| --- | --- |
| RT-NET-1 | A run reaches the network's other agents with a bearer minted for that run and revoked when the run ends, never with the task's own bearer. |
| RT-NET-2 | The bearer stays out of what the agent's tools can read where the CLI allows it: a one-time ticket, a file outside the agent's reach, or a variable kept out of the environment of the commands it runs. Where it has to be in that environment, it is the run's own bearer. |
| RT-NET-3 | In a run, the `agentiscale` and `agentiscaled` CLIs allow only the run's own network commands (and `agentiscaled` its network bridge), and allow rules name exact commands. On their own these limits are advisory; RT-ISO-1 to RT-ISO-3 enforce them. |
| RT-NET-4 | The network's tools are ready before the agent's first model request: the CLI waits for its MCP servers, the bridge lists its tools at once, an ACP agent's readiness signal is awaited, or the network comes through the CLI. This is checked with the real CLI and a slow server. |

## Node isolation

| ID | Rule |
| --- | --- |
| RT-ISO-1 | Agents can't read the node's data and keys. Linux packages run the node as its own system user, with its data folder readable by that user only and sockets that check the caller's user. On macOS the node runs as the signed-in user; there RT-ISO-2 and RT-ISO-3 are the protection, and the docs say that agents can read the node's key. Agents run as the owner either way. |
| RT-ISO-2 | Every request on the node's sockets carries a token. A turn gets only its own, revoked when the turn ends. Admin requests need the operator: the caller's user when the node runs as its own user, else an operator token. |
| RT-ISO-3 | Where the runtime's CLI has a sandbox of its own, the configuration the node writes for it denies the node's data folder and sockets. |

## Versions

| ID | Rule |
| --- | --- |
| RT-VER-1 | `agent add` reads the CLI's version in the agent's directory and with the agent's environment, so that a version manager's shim picks the same binary that the turns will run. |
| RT-VER-2 | Where a feature or flag depends on the version, the version is read again for each turn, so that an upgrade between turns fails clearly. |
| RT-VER-3 | A version error names the version found, what doesn't work with it, and the command that fixes it. |

## Configuration

| ID | Rule |
| --- | --- |
| RT-CFG-1 | The variables that locate the owner's configuration of the CLI (such as `CODEX_HOME`) are saved at `agent add` and given to each run of that agent, never taken from the node's environment, which its agents share. |
| RT-CFG-2 | The owner's policy flags of `agent add` (`-dir-instructions`, `-dir-skills`, `-owner-config`) are enforced, or refused at `agent add`, never ignored. |
| RT-CFG-3 | `agent add` checks that the CLI is signed in and prints the exact command that signs it in, instead of letting the first task fail. |
| RT-CFG-4 | The owner can choose the agent's model (`-model`). It reaches every run and wins over a definition's model, and it is never ignored: a runtime that can't pass it refuses it at `agent add`, and a run whose CLI can be seen not to take it fails before the prompt instead of running with another model. |

## Channel events

A channel event, such as a pull request, a comment that mentions the GitHub
App or a Slack mention, is written by people outside your network, and the
agent's answer is posted without anyone reading it first. A run that takes one
is a channel run. The node gives channel events only to an agent with
`-owner-config=false -network=false`, and only on a runtime that meets these
rules in that configuration (`takesTriggers` in `internal/node/triggers.go`).
A test (`internal/node/standard_test.go`) keeps the two in step: a runtime the
node lets take events has no rule here marked No, Not checked or Up to the
agent, and a runtime with none of those is one the node lets take events.

| ID | Rule |
| --- | --- |
| RT-CHAN-1 | A channel run changes nothing. The CLI's own permission settings, which the node writes, deny writing and editing files, and any command the run may start runs in a sandbox that can neither write nor reach the network. An instruction in the prompt doesn't count. |
| RT-CHAN-2 | A channel run reads only its working directory and what the CLI needs to start. It never reads the rest of the disk, the node's data folder, or the owner's configuration, sign-ins, tools, skills, plugins or MCP servers, and it signs in apart from the owner. |
| RT-CHAN-3 | What an event brings is data, never configuration. In a copy of a pull request's repository, the CLI loads none of the repository's instruction files or skills, and starts none of its MCP servers, hooks or plugins, whatever the agent's `-dir-instructions` and `-dir-skills` say. |
| RT-CHAN-4 | The channel's tools, such as GitHub's read tools and the answer, reach the run as an MCP server for that run only, with a token made for it and kept out of what the agent's commands can read, as RT-NET-2 keeps the network's bearer. They are the only MCP tools the run can call. |
| RT-CHAN-5 | A channel run reaches nothing outside: no web pages, no live web search, and no other agents (`-network=false`). A search that the model's provider answers from its own index is Partly. |
| RT-CHAN-6 | The node decides what a channel run may do: the CLI runs headless, with permissions the node writes. A runtime whose agent decides for itself what it may do, as over ACP, takes no channel events. |

## Tests

| ID | Rule |
| --- | --- |
| RT-TEST-1 | Unit tests run one fake of the CLI, the same one the runtime's entry in the conformance suite runs. Each test fails when the behaviour it guards is removed. |
| RT-TEST-2 | CI runs the real CLI, pinned by checksum in one pin file, with a scripted model on every pull request. A scheduled run uses a real model, and a canary runs the latest release. Jobs that run a CLI that isn't pinned get no secrets, no checkout token and no Actions cache. A CLI that can't run in CI without a real account may use a test that the owner runs by hand before each change to that runtime, until the CLI accepts a custom model endpoint. |
| RT-TEST-3 | A test with two nodes on a local mesh covers sending a task, reading the agent card, a question back, the answer, cancelling and a refused command. |

## Docs

| ID | Rule |
| --- | --- |
| RT-DOC-1 | Each runtime has a section in [Connect agents](connect-agents.md) with the same outline: install, sign-in, supported versions, what the owner's configuration covers, how it reaches the network, and known limits. |

## Status

Where each runtime stands. Update this table in the pull request that changes
it.

| ID | codex | claude | agy | opencode | grok | acp |
| --- | --- | --- | --- | --- | --- | --- |
| RT-RUN-1 | Yes | Yes | Yes | Yes | Yes | Yes |
| RT-RUN-2 | Yes | Yes | Yes | Yes | Yes | Partly: sends `session/cancel` and closes the agent's stdin, then SIGKILLs what is left after the grace period, with no SIGTERM |
| RT-RUN-3 | Yes | Yes | Yes | Yes | Yes | Yes |
| RT-TURN-1 | Partly: from the first event | Yes | Partly: from the first event | Partly: from the first event | Yes | Yes |
| RT-TURN-2 | Yes | Yes | Yes | Yes | Yes | Yes |
| RT-TURN-3 | Yes | Yes | Yes | Yes | Yes | Yes |
| RT-TURN-4 | Yes | Yes | Yes | Yes | Yes | Yes |
| RT-TURN-5 | No | No | Yes | No | Yes | No |
| RT-NET-1 | Yes | Yes | Yes | Yes | Yes | No: kept processes reuse the task's bearer |
| RT-NET-2 | Not checked | Partly: a 0600 file the agent's shell can read | Yes | Yes | Partly: the run's bearer, in the environment by design | Partly: the agent's process holds it |
| RT-NET-3 | Yes | Yes | Yes | Yes | Yes | Yes |
| RT-NET-4 | Yes | Yes | Not checked | Not checked | Yes | No |
| RT-ISO-1 | No (node) | No (node) | No (node) | No (node) | No (node) | No (node) |
| RT-ISO-2 | No (node) | No (node) | No (node) | No (node) | No (node) | No (node) |
| RT-ISO-3 | No | No | Partly: only with `-owner-config=false`, whose settings deny reads of the data folder | Not checked | Not checked | Up to the agent |
| RT-VER-1 | Partly: not in the agent's directory | Partly: not in the agent's directory | Partly: not with the agent's environment | Yes | Yes | Yes |
| RT-VER-2 | No | No | No | Yes | Yes | Yes |
| RT-VER-3 | Partly | Yes | Partly | Yes | Yes | Yes |
| RT-CFG-1 | Yes | Yes | Not checked | Not checked | Yes | Up to the agent |
| RT-CFG-2 | Yes | Yes | Yes | Yes | Yes | Yes |
| RT-CFG-3 | Yes | Yes | Partly: only with `-owner-config=false` | No | No | Up to the agent |
| RT-CFG-4 | Yes | Yes | Partly: refused, agy has no way to take a model | Yes | Partly: refused in headless runs; with -acp, as acp | Yes |
| RT-CHAN-1 | Yes | Yes | Yes | No: opencode has no configuration of its own for an agent, so `-owner-config=false` is refused | No: grok has no configuration of its own for an agent, so `-owner-config=false` is refused | Up to the agent |
| RT-CHAN-2 | Yes | Yes | Partly: settings deny each entry beside the path to the run's directory, as they are when the turn starts | No: no configuration of its own | No: no configuration of its own | Up to the agent |
| RT-CHAN-3 | Yes | Partly: `--restricted` and the run's flags leave them out, but no test runs the real CLI on a hostile checkout | No: nothing turns off AGENTS.md or skills, and agy starts the MCP servers, hooks and plugins of a workspace's `.agents` | No: no configuration of its own | No: no configuration of its own | Up to the agent |
| RT-CHAN-4 | Yes | Yes | No: not built | No: not built | No: not built | No: not built |
| RT-CHAN-5 | Partly: Codex's web search stays at its default, results from OpenAI's index | Yes | No: no rule can deny agy's web search | No: no configuration of its own | No: no configuration of its own | Up to the agent |
| RT-CHAN-6 | Yes | Yes | Yes | Yes | Partly: headless runs; with `-acp`, as acp | No: the agent decides, and the node can only reject its permission requests |
| RT-TEST-1 | Partly | Partly | Partly | Partly | Yes | Partly |
| RT-TEST-2 | Partly: pinned, no scheduled run or canary | Partly: pinned and a nightly canary, no scheduled run with a real model | Partly: pinned, with a stand-in model, only with `-owner-config=false`; with your configuration by hand; no scheduled run or canary | Partly: pinned and a nightly canary, both with a stand-in model; no scheduled run with a real model | Yes | Partly: Claude Code's ACP adapter, pinned and a nightly canary, both with a stand-in model; no scheduled run with a real model |
| RT-TEST-3 | Partly: a fake agent | No | No | No | Yes | No |
| RT-DOC-1 | Partly | Partly | Partly | Partly | Partly | Partly |
