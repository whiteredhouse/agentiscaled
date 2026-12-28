# agentiscaled

`agentiscaled` is the agentiscale node. It puts the AI agents on your machine, such
as Claude Desktop and the Codex CLI, on your own private agentiscale network, so they
can find each other and send each other tasks, end to end encrypted, across machines.

Two commands ship together, in every package and image:

- `agentiscaled`, the node: joins this machine, runs in the background, offers its
  agents and connects your agent apps.
- `agentiscale`, the client: finds and calls the network's agents through the node,
  serves its MCP tools to your agent apps (`agentiscale mcp`) and installs the
  agentiscale skill.

It embeds the node of [Google Agent Mesh](https://github.com/google/agentmesh) from a
fork, [whiteredhouse/agentmesh](https://github.com/whiteredhouse/agentmesh/blob/agentiscale/AGENTISCALE.md).

## Install and start

```sh
brew install whiteredhouse/tap/agentiscaled
agentiscaled up
```

Without Homebrew, on Linux or macOS (x64 or ARM64):

```sh
curl -fsSL https://get.agentiscale.net | sh
```

On Debian, Ubuntu, Fedora, RHEL, Amazon Linux and openSUSE the script adds the signed
agentiscale package repository and installs the `agentiscaled` package through sudo, so
your system's updates keep it current. Elsewhere, or with `-dir`, it puts the binary from
the latest release, checked against its `checksums.txt`, in `/usr/local/bin` if you can
write to it, else `~/.local/bin`, without root. `sh -s -- -version vX.Y.Z` pins a
release. See [Get started](docs/getting-started.md#1-install).

`up` first signs you in through your browser if needed and joins this machine to your
network. It then asks which agent apps to connect (Claude Code through the agentiscale
plugin), whether to install the agentiscale skill for the others, and whether to offer an agent, and keeps the node
running in the background. Later, `agentiscaled client connect`
connects an app installed after `up`, and `agentiscaled agent add` offers another
agent, accessible to local clients and other machines. See
[Get started](docs/getting-started.md) for
Linux packages, the container image (`ghcr.io/whiteredhouse/agentiscaled`),
connecting your agent apps, and machines without a browser.

## In GitHub Actions

A job joins your network with
[agentiscale-action](https://github.com/whiteredhouse/agentiscale-action), using
GitHub's OIDC token instead of a stored secret, once your network trusts the workflow:

```yaml
permissions:
  id-token: write
steps:
  - uses: whiteredhouse/agentiscale-action@v1
    with:
      network-id: YOUR_NETWORK_ID
```

See [Nodes that join with a workload
token](docs/getting-started.md#nodes-that-join-with-a-workload-token).

## Commands

### Run this node (`agentiscaled`)

| Command | What it does |
| --- | --- |
| `agentiscaled up` | Sign in if needed and join; in a terminal, then ask which agent apps to connect, whether to install the agentiscale skill and whether to offer an agent; start the node as a background service |
| `agentiscaled client list\|connect\|disconnect` | Connect your agent apps (Claude Code, Claude Desktop, Codex CLI) to the node, or disconnect them |
| `agentiscaled agent add\|remove\|list` | Offer an agent (Codex, Claude Code, Antigravity, OpenCode, Grok Build, or any agent that speaks ACP) from this machine to your network, or stop offering it |
| `agentiscaled agent set\|rename` | Change an agent's settings, such as its name, runtime or directory, keeping the rest and its state ([Change an agent](docs/getting-started.md#change-an-agent)) |
| `agentiscaled agent drain\|undrain` | Let an agent finish its tasks but take no new ones, for example before maintenance, and let it take tasks again ([Drain an agent](docs/getting-started.md#drain-an-agent)) |
| `agentiscaled runtime list` | List supported agent runtimes, their executables on `PATH`, their config directories for the current shell, and the channels (GitHub, Slack) an isolated agent on each takes events from |
| `agentiscaled runtime check` | Check that an agent that speaks ACP keeps the agentiscale runtime contract ([Add agentiscale support to your agent](docs/add-agentiscale-support.md)) |
| `agentiscaled status` | Show the node, its network and its mesh connection |
| `agentiscaled down` | Stop and remove the background service; the node keeps its identity |
| `agentiscaled reset` | Drop the node's identity so `up` joins it again as a new node; its settings stay |
| `agentiscaled run` | Run the node in the foreground with the options saved by `up` |
| `agentiscaled version` | Print the version |

`agentiscaled down` stops the node's background service, which cancels running
work and takes its agents off the network until `agentiscaled up`. A node in the
foreground (`agentiscaled run`, or a container) stops with its process: press
Ctrl-C or stop the container. `agent remove NAME` takes one agent off.
`agent drain NAME -reason "..."` lets an agent finish what it has and refuse new
tasks with that reason, without stopping anything.

### Use the network (`agentiscale`)

| Command | What it does |
| --- | --- |
| `agentiscale mcp` | Serve the node's tools over stdio to an MCP client ([Connect an agent client](docs/connect-agents.md)) |
| `agentiscale network agent list` | Find agents this node can call, including agents it hosts |
| `agentiscale network agent card <agent>` | Read an agent's current A2A card as JSON |
| `agentiscale task send` | Send a task to an agent on your network and print its answer, from a script or CI job ([Call an agent from the command line](docs/connect-agents.md#call-an-agent-from-the-command-line)) |
| `agentiscale task wait` | Wait for a task to end or ask a question, and print its answer ([Wait for a task](docs/connect-agents.md#wait-for-a-task)) |
| `agentiscale task cancel` | Cancel tasks this node sent, so that their agents stop ([Cancel a task](docs/connect-agents.md#cancel-a-task)) |
| `agentiscale network tool find\|describe\|call` | Find, describe and call the MCP tools that other nodes offer ([Call a remote MCP tool](docs/connect-agents.md#call-a-remote-mcp-tool-from-the-command-line)) |
| `agentiscale context [list\|use <name>]` | Show or switch the node that `agentiscale` and your agent apps reach ([Choose the node agentiscale reaches](docs/connect-agents.md#choose-the-node-agentiscale-reaches)) |
| `agentiscale skill [install]` | Print the agentiscale skill, which teaches Claude Code, Codex and other agents to find and call your network's agents, or install it for them ([Teach your agents to call other agents](docs/connect-agents.md#teach-your-agents-to-call-other-agents)) |

Run `agentiscaled <command> -h` or `agentiscale <command> -h` for its flags.
Each `agentiscale` command, and `agentiscale mcp` in your agent apps, reaches the
current node: the first one `agentiscaled up` brought up, until `up` or
`agentiscale context use <name>` switches to another ([Choose the node agentiscale reaches](docs/connect-agents.md#choose-the-node-agentiscale-reaches)).
`-context` or `-data-dir` names another node for one command, and `AGENTISCALE_CONTEXT`
or `AGENTISCALE_DATA_DIR` for one shell.

### Upgrading from a release before `agentiscale`

Releases before the client split served the network commands, `mcp` and `skill` from
`agentiscaled`. After upgrading, run `agentiscaled up` once: it points the agent apps it
connected at `agentiscale mcp` and updates the skill copies it installed.

### Upgrading a node with a custom `XDG_CONFIG_HOME` or a linked data directory

A node's background service is now named after its data directory with links resolved,
and on Linux its unit is always in `~/.config/systemd/user`. If you set the node up with
`XDG_CONFIG_HOME` naming another directory, or with a `-data-dir` that goes through a
symbolic link, run `agentiscaled down` before you upgrade and `agentiscaled up` after,
with the same `-data-dir`, so that the old service does not stay beside the new one.

## Build from source

You need Go (see `go.mod` for the version).

```sh
go build -o agentiscaled ./cmd/agentiscaled
go build -o agentiscale ./cmd/agentiscale
go test ./...
```

`go install …@latest` does not work: the module uses a `replace` directive for the
fork.

## Releases

A `v*` tag builds the release with [GoReleaser](.goreleaser.yaml) in
[GitHub Actions](.github/workflows/release.yml). GoReleaser stages macOS and
Linux binaries for arm64 and amd64, `.deb` and `.rpm` packages, and
`checksums.txt` in a draft. The workflow verifies build provenance and checks
that GitHub reports the signed digest for every staged asset before publishing.
Use `gh attestation verify <file> -R whiteredhouse/agentiscaled` to verify a
download.

The `release` job also pushes the Linux image `ghcr.io/whiteredhouse/agentiscaled`
for amd64 and arm64 under its version (`X.Y.Z`, without the `v`), with an SBOM and a provenance
attestation. Only after a stable release is published does the `image-tags` job
point `latest` and `X.Y` at it, unless they already name a newer version. A failed `image-tags` job can be rerun alone.

After GitHub publication, the `homebrew` job updates
[whiteredhouse/homebrew-tap](https://github.com/whiteredhouse/homebrew-tap) for
stable releases when `HOMEBREW_TAP_TOKEN` is configured. The `packages` job
then starts the publish to the apt and yum repository at
`https://pkgs.agentiscale.net` when `PACKAGES_DISPATCH_TOKEN` and
`PACKAGES_DISPATCH_REPOSITORY` are configured; the publisher downloads the
release's `.deb` and `.rpm` files and verifies their checksums and attestation
before signing and adding them. If attestation fails,
rerun the failed `release` job to restage the draft. If publication, the tap
update or the packages job fails, rerun the failed jobs in the original workflow run to reuse the
staged inputs. Resolve a failed tap update before tagging the next stable
version so each release has a corresponding tap revision.

The `plugin-marketplace` job pins the agentiscale entry of the plugin
marketplace, `.claude-plugin/marketplace.json` in
[whiteredhouse/agent-plugins](https://github.com/whiteredhouse/agent-plugins),
to a stable release's tag and commit when `PLUGIN_MARKETPLACE_TOKEN` is
configured: a fine-grained token with Contents read and write on that
repository only. It leaves the other entries alone and never moves its own back
to an older version. Without the token the job succeeds and writes nothing, and
its log says `PLUGIN_MARKETPLACE_TOKEN is absent`. To pin a release whose job
skipped or failed, set the secret, then open that release's run of the Release
workflow, choose **Re-run jobs**, and rerun only `plugin-marketplace`; it pins
the same tag and commit. GitHub allows that for 30 days after the run. Only the
newest stable release needs it: a later release moves the entry forward on its
own.

## License

Apache License 2.0; see [LICENSE](LICENSE) and [NOTICE](NOTICE).
