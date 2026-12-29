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
| RT-NET-5 | The runtime can give a run a tool server that the node makes for that run alone, such as a channel's (GitHub's read tools and the answer), with a token made for the run and kept from the agent's commands, as RT-NET-1 and RT-NET-2 do for the network. |

## Node isolation

| ID | Rule |
| --- | --- |
| RT-ISO-1 | Agents can't read the node's data and keys. Linux packages run the node as its own system user, with its data folder readable by that user only and sockets that check the caller's user. On macOS the node runs as the signed-in user; there RT-ISO-2 and RT-ISO-3 are the protection, and the docs say that agents can read the node's key. Agents run as the owner either way. |
| RT-ISO-2 | Every request on the node's sockets carries a token. A turn gets only its own, revoked when the turn ends. Admin requests need the operator: the caller's user when the node runs as its own user, else an operator token. |
| RT-ISO-3 | Where the runtime's CLI has a sandbox of its own, the configuration the node writes for it denies the node's data folder and sockets. |

## Isolation levels

The owner chooses an isolation level for each agent with `agent add
-isolation none|os|vm`. The level says what enforces the boundary between the
agent and the rest of the machine: at `os` the node's sandbox holds the whole
CLI, on the owner's machine and kernel; at `vm` the agent has a kernel of its own. The default is `os` for an agent with its own configuration
(`-owner-config=false`) and `none` for one with the owner's. Two flags stay
apart from the level: `-owner-config` says whose configuration and sign-in the
agent uses, and `-read-only` says whether its runs may write. The level is
also separate from `-network`,
which says whether the agent reaches the other agents of the owner's
agentiscale network; in this section and in RT-CFG-7, "network" means the
internet and the local network instead. RT-ISO-1 to RT-ISO-3 hold at every
level, `none` included: a level adds to them and never replaces them. An instruction in the prompt makes no level, and
neither do permission rules for the commands a run starts unless a sandbox
holds them: a command is a program the CLI no longer checks.

| Level | Boundary | What the agent can write | What it can read | Network |
| --- | --- | --- | --- | --- |
| `none` | The owner's own configuration of the CLI, as when the owner runs it, plus RT-ISO-3 | What that configuration allows | What that configuration allows, except the node's data folder and sockets | What that configuration allows |
| `os` | A sandbox the kernel enforces around the whole CLI, which the node starts the CLI in (Seatbelt on macOS, bubblewrap with Landlock and seccomp on Linux): the CLI's process and everything it starts, its file and web tools, MCP servers, hooks and commands | The agent's directory and the run's temporary folder | System files the tools need, the agent's directory, and folders the owner names as read-only. Nothing else in the home folder | Through the node's proxy, for the CLI's own requests too: the agent's allowlist, and never the deny list |
| `vm` | A kernel of the agent's own: a microVM for the agent, with the CLI inside. A container counts only with a VM of its own for each agent (such as Kata Containers or Firecracker on Linux, or Apple's Containerization framework on macOS, which runs each Linux container in its own lightweight VM); containers that share a kernel, the machine's or one VM's as under Docker Desktop, are `os` at best | The agent's directory, mounted into the VM | What is in the VM, and the agent's directory | Through a proxy outside the VM, for the CLI too: the agent's allowlist, and never the deny list |

`os` is whole-process isolation. A CLI's own sandbox, however the node
configures it, holds only the commands the CLI starts, while the CLI's process,
its file tools and its own requests stay outside, so it never makes `os` on its
own; inside the node's sandbox it may stay on as a second layer for the
commands, where the system allows one. A runtime whose CLI the node can't run
inside its sandbox is refused `os` (RT-LVL-1); the status by platform says which.

The level and `-owner-config`, which says whose settings and sign-in the agent
uses, go together like this:

| Level | The owner's configuration (the default) | Its own (`-owner-config=false`) |
| --- | --- | --- |
| `none` | Yes: the default | Yes: its own sign-in and settings, and no level; its read-only runs hold as far as its RT-CFG-6 and RT-CFG-7 rows say (below) |
| `os` | No: a run in the sandbox would write the owner's configuration, which runs outside it later. A copy of owner settings the owner selects, read-only to the run, with credentials kept apart (RT-LVL-8), is the way to allow it | Yes |
| `vm` | No: the VM uses the agent's own sign-in only (RT-LVL-6) | Yes |

Read-only is a property of a run, apart from the level and from whose
configuration the agent uses. A read-only run writes nothing, reads only its
directory, and reaches nothing of the internet or the local network but the
provider's search of its index and the node's own servers for the run
(RT-CFG-6, RT-CFG-7). The owner makes an
agent's runs read-only with `-read-only`, which is on by default with
`-owner-config=false`; every
channel task is read-only whatever the agent's setting. Without it, an `os` or
`vm` agent writes in its directory as its level allows. Read-only is not a level: at
`none`, RT-CFG-6 and RT-CFG-7 are held by the CLI's own settings and sandbox,
as far as that runtime's rows say Yes, with the CLI's process outside any
sandbox; at `os` and `vm` the node's sandbox holds the whole run read-only as
well (RT-LVL-3). Where the node can't hold a runtime at `os`, `agent add`
refuses the default `os` (RT-LVL-1), and the owner may choose `-isolation
none`, with only what those rows promise. `vm` adds a kernel of the agent's
own, which makes it the level for nodes on servers, in CI and in the cloud.
The node makes no VM yet: it runs an agent at `vm` only where it is told that the
machine is the agent's own (RT-LVL-9). At every level, what the agent writes
is untrusted: the owner reviews it before running it, building it or opening
the directory in a tool that runs its files.

Each run's network policy is computed by the node from the level and whether
the run is read-only, never from the run itself:

| Run | At `none` | At `os` and `vm`, through the node's proxy (RT-LVL-5, RT-LVL-7) |
| --- | --- | --- |
| Writable | What the CLI's configuration allows | The model provider's endpoints of the runtime, the node's servers made for the run, and the agent's allowlist |
| Read-only, channel tasks included | The CLI's own settings, as far as its RT-CFG-7 row says | The model provider's endpoints of the runtime and the node's servers made for the run; the agent's allowlist is not used |

The provider's endpoints are named by the runtime, not by the owner, so an
empty allowlist still reaches the model; a provider web search that serves an
index only (RT-CFG-7) goes to those endpoints too.

| ID | Rule |
| --- | --- |
| RT-LVL-1 | A runtime enforces the level the owner chose, or `agent add` refuses that level and says how to fix the machine (for example, install bubblewrap). The check is made again for each turn, and a turn whose CLI or machine can no longer enforce the level fails before the prompt. An agent never runs at a lower level than its own: where a CLI's own sandbox would fall back to running without it, silently or with a warning, the node turns that fallback off or checks that the sandbox holds before the turn. |
| RT-LVL-2 | At `os` and `vm`, the limits hold for everything the agent acts through: the commands it runs and the processes they start, the CLI's built-in file and web tools, and the MCP servers, hooks and plugins the CLI starts. What the CLI can't confine is turned off for the run, except the node's own network server. The CLI's own sandbox may be off where the node's sandbox enforces the whole policy, as it must be where the system allows only one layer; where it stays on, its ways around it (unsandboxed retries, excluded commands) are off, and where the node's settings and the owner's configuration disagree, the node's win. This holds for every process the node starts for the agent, not only turns: the CLI's path, resolved once to a file the agent can't write; version and sign-in checks; an ACP process from its initialization, and while it is kept between turns; a resumed session; and the processes and background services the CLI starts. All of them start through one launcher that applies the agent's sandbox, and a stop or cancel ends the run's sandbox, proxy grant and network bearer together. A CLI that hands work to a service started outside the run is refused the level. The one exception is the owner's interactive sign-in at `agent add`, which writes only the agent's profile. |
| RT-LVL-3 | At `os` and `vm`, the agent writes only in its directory and the run's temporary folder, and reads only what the table above lists. In a read-only run the directory is read-only too: the sandbox mounts it read-only (Linux) or grants it only reads (macOS), whatever the CLI's own settings say. What such a run can write is listed by name in the sandbox's policy: the run's temporary folder and the task's state (RT-LVL-8). The node's data folder and sockets and `~/.ssh` are never readable or writable, whatever the owner names, and the agent's profile is held as RT-LVL-8 says. In the directory, no file that Git reads as configuration or runs is writable, since Git runs the commands they name (`core.fsmonitor`, `core.hooksPath`, filter drivers) the next time the owner runs it, even for `git status`: under `.git`, `config`, `config.worktree`, the configuration of each worktree and submodule (`worktrees/*/`, `modules/**/`), `hooks` and `info`; and any file a Git configuration includes (`include.path`, `includeIf`). Git's objects, refs, index and logs stay writable for the commands the agent runs. |
| RT-LVL-4 | At `os` and `vm`, every process that enters the sandbox, the CLI included, starts with an environment the node builds, not the node's own: the core variables (`HOME`, `PATH`, `USER` and the like), those the runtime names as needed to run its CLI, the run's own (its proxy and network endpoint), and those the owner names at `agent add`. Where the CLI has to be started with its sign-in variables, they are unset for its commands. |
| RT-LVL-5 | At `os` and `vm`, network requests go through a proxy that allows only the run's network policy (the table above): the runtime's model provider endpoints, the node's servers made for the run, and, in a writable run, the agent's allowlist, which is empty unless the owner sets it at `agent add`. A deny list that no allowlist overrides covers loopback, link-local and private addresses, also when a name resolves to one, except the run's own network endpoint; and cloud metadata names. It names no kinds of sites, such as paste sites: no such list can be complete, and the empty allowlist already keeps them out. The CLI's built-in web tools follow the same allowlist or are off, and a web search the model provider runs serves cached results or is off. |
| RT-LVL-6 | At `vm`, each agent has a microVM of its own, with only the agent's directory mounted. The agent's sign-in is never inside: the provider relay holds it outside the VM and adds it to the requests to the model provider (RT-LVL-8), so `vm` requires the relay. The run's network policy also covers the CLI's requests. From inside, the node is reachable only through the run's network endpoint, with the run's bearer. A `vm` agent uses its own configuration, so `agent add` refuses it with `-owner-config`. |
| RT-LVL-7 | The node's proxy ties every connection to one run, and through it to its agent, task and allowlist, by where the connection arrives, never by what the request says: each run has a listener of its own (on Linux a socket mounted into that run's sandbox alone; on macOS a loopback port that only that run's profile may reach), and a credential made for that run, which must match the listener it arrives on. Each run owns every connection opened under it, both ends of each CONNECT tunnel and each forwarded request. When the run is revoked (it ends, its task is cancelled, its agent is removed or changed, or its allowlist changes), the proxy closes its listener and every one of those connections at once, and no tunnel outlives the run's deadline. The proxy resolves each name itself, once, checks every address against the allowlist and the deny list, and dials the address it checked, never the name again, so a second answer to the same name (DNS rebinding) can't swap another address in; it checks the address of the socket it actually connected as well. Behind an upstream proxy it sends that upstream the checked address, not the name. TLS stays end to end, so the CLI still checks the certificate against the name. |
| RT-LVL-8 | At `os` and `vm`, the agent's profile is four parts, each with its own rule, so that one task can neither change what the next runs with nor leave it anything to read. **Configuration** (settings, instruction files, skills, MCP servers, hooks, plugins) is written only by the node, at `agent add` and `agent set`, and is read-only to every run, read-only or not. **Credentials** are kept by the node apart from the profile, the agent's directory and the task state. Where the agent is promised that it can't read its sign-in, the node's provider relay holds that sign-in outside the sandbox and adds it to the requests to the model provider, and no credential is inside. The relay belongs to one run: it answers only a placeholder made for that run and ends with it; it sends on only the requests a turn needs, to the provider's own addresses, never one the run names; it shows the run no answer that quotes the sign-in; when the agent gets the sign-in of another account (another user, workspace or key), or loses it, the relay ends the turn with every request and connection under way, for good; where the provider binds an account's requests to a backend or region, no turn starts until the relay has learned which; and the run's network policy leaves the provider's endpoints out, so nothing goes around it. Without the relay, the CLI's sign-in is in the sandbox, readable by the agent, and nothing promises otherwise, so the level requires that sign-in to be the agent's own, revocable without touching any other, and scoped to what the agent needs, and the docs say that the agent can read it. Only the node renews a sign-in: a run, and a check of the CLI, get a sign-in that can't renew itself (no refresh token), so nothing in the sandbox can renew it or spend it, and nothing a run writes is copied back to the store. Where a sign-in would expire during a run, the node renews it first, outside the sandbox, by asking the provider itself over TLS; it keeps the renewal only when the provider issued it for the same account, and replaces the stored one atomically (written to a new file with the store's permissions, synced, renamed over it, and the folder synced). The owner's new sign-in never goes into the store directly: it is written beside it and the node takes it in, under the same lock as its renewals and its copies for runs, so a sign-in of the owner's always wins over a renewal under way, and over its failure. A sign-in it can't renew stays as it is, and the agent signs in again when it expires. **Task state** (the CLI's sessions, caches and temporary files) is a copy made for each task from the configuration, kept for its answer turns and resumed sessions, and deleted when the task ends. **Retained session data** is only what the runtime names as needed to continue that task later: kept for that task alone, until a set expiry, and never readable by another task. A writable agent's directory persists between tasks by design; the level doesn't keep tasks apart there. |
| RT-LVL-9 | On a machine of the agent's own (`agentiscaled exec -own-vm`), the node runs the agent at `vm` with no sandbox of its own, and this rule takes the place of RT-LVL-2 to RT-LVL-8. Whoever starts the machine vouches for it, since the node can't check it: its kernel runs nothing but this one agent, it is thrown away or kept for that agent alone, and its network is limited from outside to what the agent's runs need. The node then runs only what the runtime's own settings hold read-only with no sandbox (RT-CFG-6, RT-CFG-7): a run in which the CLI starts no commands and its file tools keep to the directory. It refuses any other runtime, an ACP agent and the owner's configuration, and it never runs an agent so without `-own-vm`. The credential of the executor's link is out of the agent's reach: its file is deleted once read, before any process of the agent starts; nothing the executor starts inherits a file it was started with; and the executor's memory and environment are closed to other processes of its user. So `-own-vm` refuses to start where the agent would hold a capability that reads them all the same (`CAP_SYS_PTRACE`, `CAP_SYS_ADMIN` or `CAP_PERFMON`), as root does outside a container. The agent runs as the node's user there, so only the CLI's settings keep it from the node's data folder, its own sign-in and its profile, which its tasks share: nothing on the machine may be worth more than that agent. |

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
| RT-CFG-5 | With `-owner-config=false` the agent has a configuration of its own: it signs in apart from the owner, and none of the owner's configuration, sign-ins, tools, skills, plugins or MCP servers reach its runs. |
| RT-CFG-6 | A read-only run changes nothing but its temporary folder and its task state (RT-LVL-8), and reads only its directory and the system files its tools need. The limits are set before the run starts, by the node in the CLI's own settings or in the sandbox it starts the CLI in, and nothing in the run can widen them. Every command the run may start runs in a sandbox that can neither write nor reach the network. Where the node's sandbox is the only layer (RT-LVL-2), the commands share it with the CLI, and may do only what the run itself may: read the CLI's sign-in where the provider relay doesn't hold it (RT-LVL-8), write its temporary folder and task state, and reach the run's network policy (the model provider's endpoints and the node's servers for the run) through the node's proxy, or its provider relay; never the directory, the configuration, the credential store or any other host. The CLI's file tools are held to the directory for every path as it is when it is read, including files made after the run began. An instruction in the prompt doesn't count. |
| RT-CFG-7 | A read-only run reaches nothing of the internet or the local network: no web page, and no request to localhost, the local network or cloud metadata, but the node's servers made for that run alone and reached with a token made for it (RT-NET-1, RT-NET-5), such as a channel's tools. The other exception is a web search that the model's provider runs from its index of pages, set by the node, not left to a default: no live search, and no fetch of an address the run names, since a query to an address of the run's choosing can carry what the agent read. |
| RT-CFG-8 | The runtime can run a turn in which the CLI starts none of the directory's MCP servers, hooks or plugins, as the node needs for a run in a copy of someone else's repository. |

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

## Features that need rules

Some features of the node work only on runtimes that fully meet a set of
these rules: Yes in the status table. Partly is not enough, since these
rules keep what strangers write from reaching what you have, and a part met
is a way in. The code keeps
one record of the rules each runtime meets (`runtimeRules` in
`internal/node/runtime_rules.go`, and `platformRules` for the level rules on
each system) and of the rules each feature needs (`channelRules`), and turns a
feature on from them, never from a runtime's name. A test (`internal/node/standard_test.go`) checks that record against
the status table, and the lists below against the code. A runtime that
comes to meet a feature's rules gets the feature by updating its row and
its entry, with nothing else to change.

Channel events, such as a GitHub pull request or comment or a Slack mention, are written by people outside your network, and the agent's answer is posted without anyone reading it first, so anything the agent can read may end up in it. The node gives them only to an agent with `-owner-config=false -network=false`, on a runtime that meets each channel's list below, which holds the read-only runs the node gives them, as RT-CFG-6 and RT-CFG-7 ask: the agent can't change anything or run code on your machine, reads only its own directory with none of your sign-ins, tools or MCP servers, and reaches no other agent and nothing on your machine or network.

Channel tasks also need enforced read-only execution and whole-process
isolation: the agent runs at `os` or `vm`, and its runtime meets the level
rules in each channel's list on the system the node runs on, as the status by
platform says. On a system where it doesn't, the agent takes no channel's
events there. An agent at `none` takes none anywhere. On a machine of the
agent's own (RT-LVL-9) there is no sandbox of the node's: the machine is the
isolation, and the runtime's own settings hold the run read-only.

- **Slack events.** RT-CFG-5, RT-CFG-6, RT-CFG-7, RT-LVL-1, RT-LVL-2, RT-LVL-3, RT-LVL-4, RT-LVL-5 and RT-LVL-7. The task runs in the agent's own directory, and the node reads the thread and posts the answer itself.
- **GitHub events.** RT-CFG-5, RT-CFG-6, RT-CFG-7, RT-CFG-8, RT-NET-5, RT-LVL-1, RT-LVL-2, RT-LVL-3, RT-LVL-4, RT-LVL-5 and RT-LVL-7. The task runs in a copy of the pull request's repository, whose MCP servers, hooks and plugins must not start, and reads GitHub through tools the node gives the run. Where the runtime can, the node also turns off the repository's instruction files and skills (RT-CFG-2), but a runtime doesn't need to.
- **Webhook events.** RT-CFG-5, RT-CFG-6, RT-CFG-7, RT-LVL-1, RT-LVL-2, RT-LVL-3, RT-LVL-4, RT-LVL-5 and RT-LVL-7. The task runs in the agent's own directory with the request's body, which the node reads for it. Nothing is posted.
- **Any channel on a machine of the agent's own.** RT-LVL-1 and RT-LVL-9. They take the place of the RT-LVL rules in that channel's list; its other rules stay.

## Status

Where each runtime stands on the rules other than the isolation levels, which
the status by platform gives. Update these tables in the pull request that
changes them.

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
| RT-NET-5 | Yes | Yes | No: not built for channel tools | No: not built for channel tools | No: not built for channel tools | No: not built for channel tools |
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
| RT-CFG-5 | Yes | Yes | Yes | No: opencode has no configuration of its own for an agent, so `-owner-config=false` is refused | No: grok has no configuration of its own for an agent, so `-owner-config=false` is refused | Up to the agent |
| RT-CFG-6 | Yes | Yes | Partly: settings deny each entry beside the path to the run's directory as they are when the turn starts, so a file made outside it later can be read; agy has no sandbox of its own and the node starts it in none yet | No: `-owner-config=false` is refused | No: `-owner-config=false` is refused | Up to the agent |
| RT-CFG-7 | Yes | Yes | Partly: read_url and execute_url are denied, but agy's web search, which Google runs, has no setting, so whether it searches only an index isn't checked | No: `-owner-config=false` is refused | No: `-owner-config=false` is refused | Up to the agent |
| RT-CFG-8 | Yes | Yes | No: agy starts the MCP servers, hooks and plugins of a workspace's `.agents`; the node could remove them from the copy first | No: opencode reads the directory's `opencode.json`, which can start MCP servers | Not checked | Up to the agent |
| RT-TEST-1 | Partly | Partly | Partly | Partly | Yes | Partly |
| RT-TEST-2 | Partly: pinned, no scheduled run or canary | Partly: pinned and a nightly canary, no scheduled run with a real model | Partly: pinned, with a stand-in model, only with `-owner-config=false`; with your configuration by hand; no scheduled run or canary | Partly: pinned and a nightly canary, both with a stand-in model; no scheduled run with a real model | Yes | Partly: Claude Code's ACP adapter, pinned and a nightly canary, both with a stand-in model; no scheduled run with a real model |
| RT-TEST-3 | Partly: a fake agent | No | No | No | Yes | No |
| RT-DOC-1 | Partly | Partly | Partly | Partly | Partly | Partly |

The RT-CFG-6 and RT-CFG-7 rows cover the runs the node makes read-only: every
run of an agent with `-owner-config=false`, and every channel task. An agent
definition that asks for read-only runs with the owner's configuration is only
passed on to the CLI: Codex then runs its read-only sandbox, which reads the
whole disk, with the owner's web search and MCP servers, so such a run meets
neither rule.

## Status by platform

The isolation levels are held by the node's sandbox, which differs from one
system to another, so where each runtime stands on the RT-LVL rules is given
for each platform. RT-LVL-1 is met by refusing a level the node can't hold as
well as by holding it. RT-LVL-6 is about a VM the node makes, which it can't
yet; RT-LVL-9 is about a machine that is the agent's already.

| ID | codex Linux | codex macOS | claude Linux | claude macOS | agy Linux | agy macOS | opencode Linux | opencode macOS | grok Linux | grok macOS | acp Linux | acp macOS |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| RT-LVL-1 | Yes | Yes | Yes | Yes | Yes | Yes | Yes | Yes | Yes | Yes | Yes | Yes |
| RT-LVL-2 | Yes | Yes | Yes | Yes | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused; Grok Build 2 hands headless turns to a background service started outside the run | No: `os` is refused; Grok Build 2 hands headless turns to a background service started outside the run | No: `os` is refused | No: `os` is refused |
| RT-LVL-3 | Yes | Yes | Yes | Yes | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused |
| RT-LVL-4 | Yes | Yes | Yes | Yes | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused |
| RT-LVL-5 | Yes | Yes | Yes | Yes | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused |
| RT-LVL-6 | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused | No: `vm` is refused |
| RT-LVL-7 | Yes | Yes | Yes | Yes | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused |
| RT-LVL-8 | Partly: the sign-in is kept in the profile, not apart from it; no run gets it: the node's provider relay holds it and adds it to the run's requests to OpenAI, and the run signs in to the relay with a placeholder of its own that ends with it; the node renews the sign-in outside the sandbox when its access token is about to expire | Partly: the sign-in is kept in the profile, not apart from it; no run gets it: the node's provider relay holds it and adds it to the run's requests to OpenAI, and the run signs in to the relay with a placeholder of its own that ends with it; the node renews the sign-in outside the sandbox when its access token is about to expire | Partly: a task's state starts as a copy of the profile's settings, which the run can change for that task's later turns; the node keeps the sign-in, an API key or a long-lived token, apart from the profile, and no run gets it: the node's provider relay holds it and adds it to the run's requests to Anthropic, and the run signs in to the relay with a placeholder of its own that ends with it | Partly: a task's state starts as a copy of the profile's settings, which the run can change for that task's later turns; the node keeps the sign-in, an API key or a long-lived token, apart from the profile, and no run gets it: the node's provider relay holds it and adds it to the run's requests to Anthropic, and the run signs in to the relay with a placeholder of its own that ends with it | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused | No: `os` is refused |
| RT-LVL-9 | No: with no sandbox of the node's, Codex holds its commands in a bubblewrap sandbox of its own, which can't start on many such machines, so `-own-vm` refuses it | No: `-own-vm` is for Linux | Yes | No: `-own-vm` is for Linux | No: `-own-vm` refuses it | No: `-own-vm` is for Linux | No: `-own-vm` refuses it | No: `-own-vm` is for Linux | No: `-own-vm` refuses it | No: `-own-vm` is for Linux | No: `-own-vm` refuses it | No: `-own-vm` is for Linux |
