# Launched nodes

`agentiscaled launched` runs a node that the control service starts for its owner on a
machine that keeps nothing between starts, such as a container started on demand. It
joins, restores its agents' state, serves its agents until they have had no work for a
while, saves their state and exits. The next start begins again from nothing but that
saved state.

```sh
AGENTISCALE_LAUNCH_TOKEN=... agentiscaled launched -agent-user agent
```

| Flag | Default | What it does |
| --- | --- | --- |
| `-control` | `https://control.agentiscale.net` | The control service that issued the token |
| `-token-path` | `AGENTISCALE_LAUNCH_TOKEN` | File holding the launch token. The node reads the variable instead when no file is named, and clears it, so that no agent run inherits it |
| `-data-dir` | as for other commands | The node's data directory. What a former start left in it is replaced |
| `-agent-user` | none | Run the agents as this user (see below) |
| `-work-dir` | `work` in the agent user's home | Each agent gets a new, empty directory under it at every start |
| `-idle-exit` | `15m` | Stop once no agent has run a task, and no trigger event has been held, for this long. `0` never stops for that |
| `-listen`, `-log-level`, `-hostname` | as for the foreground node | |

The node also stops five minutes before its launch expires, and when it gets SIGTERM.
It then saves its state, which can take up to a minute after its agents stop: give the
process two minutes to exit.

## Identity

Each start is a new node. The node makes a new key, sends the launch token with its peer
ID to the control service, and enrolls at the network's mesh with the bootstrap token
the control service answers with. The network removes the node when the launch expires.
The node saves no identity: it removes its store when it starts and when it exits, so
the machine's disk never holds a credential that outlives the launch.

A launch token admits one node. When the answer is lost or the network is still
starting, the node sends the same token again for the same peer; any other refusal is
final.

A network that removes the node, or no longer accepts its credential, ends it with an
error, instead of leaving it waiting for its owner to reset it as other nodes do.

## Agents as a user of their own

With `-agent-user`, every agent run, and every check of an agent's runtime, runs as
that user, with its group and no supplementary groups, and with its home as `HOME`.
The node keeps its data directory to itself (owned by the node, mode 0700), so an agent
cannot read the node's key, credential or API token, whatever its task tells it to do.
The node hands each run the files it needs: the run's own temporary files become the
agent user's, and a copy of a repository it reviews is opened to it read-only.

Each agent's profile, its runtime's own configuration and sign-in, lives in the agent
user's home, under `.agentiscale/profiles`, instead of in the data directory. All of a
node's agents run as the same user, so they can read each other's profiles.

The node must run as root to start processes as another user and hand it files. The
agent user must not be root or the node's own user, and its home must not overlap the
data directory.

## GitHub events

A launched node takes a GitHub event only when the control service reads GitHub and
posts the answer for it (relay mode), so the node never holds a GitHub token. It drops
any other GitHub event, with the reason `relay_required`.

## State

The node keeps its agents' state in one gzipped tar, which the control service stores:

| Entry | What it holds |
| --- | --- |
| `data/agentiscaled.json` | The node's settings, its agents among them |
| `data/agent.env` | The agents' pinned environment, if any |
| `data/agents/...` | Each agent's state: its definition, drain, task history and, without `-agent-user`, its profile |
| `profiles/...` | With `-agent-user`, each agent's profile |

The archive holds no identity, no workspace, and none of the node's sockets, API token
or logs. Only directories and regular files are kept: links and sockets are left out,
and so is any file in a profile that is not the agent user's. A restore writes only these
entries, at most 100,000 files and 1 GiB, from an archive of at most 256 MiB.

The node never holds the storage's credentials. The control service gives it a link to
read the archive when it starts and a link to write it when it saves, each for that one
transfer, and keeps whatever key the storage encrypts it with. A start that cannot read
its archive exits without saving, so that it never replaces the archive with an empty
state.

## The control service's side

`POST /v1/enroll/launch` admits the node:

```json
{"launch_token": "...", "peer_id": "12D3KooW...", "machine_name": "..."}
```

It answers as a join does, with the node's agents and the link to read its archive:

```json
{
  "network_id": "...",
  "mesh_url": "https://....mesh.agentiscale.net",
  "bootstrap_token": "...",
  "expires_at": "2026-12-17T20:00:00Z",
  "agents": [{"runtime": "claude", "name": "reviewer", "id": "reviewer", "uid": "...", "own_config": true, "no_network": true}],
  "state": {"url": "https://...", "headers": {"...": "..."}, "sha256": "..."}
}
```

`agents`, when present, replaces the agents of the restored settings; each takes the
fields an agent has in `agentiscaled.json`, and its directory is the node's to choose.
`state` is absent until the node has saved once. `sha256`, when present, is checked
against the archive read.

`POST /v1/node-state/save` gives the link to write the archive. The node signs it with
its key, as it signs its inbox requests, over

```
agentiscale-node-state-save
<network_id>
<peer_id>
<timestamp_ms>
<size>
<sha256>
```

and sends `network_id`, `peer_id`, `timestamp_ms`, `signature`, `size` and `sha256`. The
answer is `{"url": "...", "headers": {...}}`: the node sends a `PUT` of exactly `size`
bytes to `url`, with those headers, and takes any 2xx answer as saved.
