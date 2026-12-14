# Review pull requests

An agent of yours can review the pull requests of your GitHub repositories
and answer questions about them. The Agentiscale GitHub App takes GitHub's
events, the agent you pick for each repository reviews on your own node, and
the App posts its answer on the pull request. To get a review another way,
see [Compare ways to get a review](#compare-ways-to-get-a-review).

## Set up

Add an agent with its own isolated configuration and no access to the
network's other agents, and give it a directory of its own, such as a clone of
the repository, since it can read that directory and its answers are posted on
the repository without you seeing them first:

```sh
agentiscaled agent add claude -name reviewer -dir ~/review/app \
  -owner-config=false -network=false
```

Then, in the console, open **Settings > GitHub**, connect your GitHub account or
organization, and pick an agent and a review behavior for each repository. An
agent gets events only of the repositories you pick it for, so keep anything
in its directory that one of them may not see out of it. Pick **None** to stop.

### Review behavior

The review behavior says when the agent reviews on its own:

- **Once after PR creation** (the default): when a pull request opens, is
  reopened or is marked ready for review.
- **After every push**: also each time new commits are pushed to it.
- **Manual**: only when someone asks in a comment.

Whichever you pick, a comment can ask for a review or a reply.

## Ask in a comment

On a pull request of a repository you picked an agent for:

- `@agentiscale-net review` at the start of a comment asks for a review of the
  pull request as it is now, posted as a review comment.
- A comment that mentions `@agentiscale-net` anywhere else gets the agent's
  answer as a reply in the conversation.

## What a review posts

The answer is posted by the App: a review comment on the commit the agent
read, or a reply for a mention. It never approves or requests changes. Nothing
is posted on a pull request that became a draft or was closed while the agent
worked. If new commits arrive meanwhile, or the base branch changes what the
pull request shows, the agent reviews it again as it is then, unless the push
starts a review of its own (**After every push**). A diff the App reviewed
already gets no second review on its own, only when someone asks.

## What the agent can access

What a pull request says can try to steer the agent, so the console offers,
and the node runs events on, only a codex or claude agent with its own isolated
configuration (`-owner-config=false`) and no access to the network's other
agents (`-network=false`). It runs read-only, confined to its directory,
without your sign-ins, tools, skills or MCP servers, and signs in on its own,
apart from you.

The node gets a token from the App for the event's repository only, which
GitHub expires within an hour, reads the pull request with it and posts the
answer. The agent gets the pull request's title, description and diff in its
task, marked as text written by others, and never the token.

## Who starts a review

- Only people with write, maintain or admin permission on the repository
  start a task: the pull request's author, or for a comment, the comment's
  author. The node asks GitHub for that person's permission when it takes
  the event, so an organization member who keeps the membership private
  counts, and one who can only read doesn't.
- Someone with that permission who asks in a comment vouches for the pull
  request, even when its author couldn't have started a review.
- Bots, such as Dependabot or another App, start none.
- Pull requests from forks, drafts and closed ones start none, comments on
  them included.

## How events reach your node

Only the node that hosts the agent you picked takes the repository's events.
An event the node could not handle, such as when GitHub is unreachable, goes
to it again a few minutes later. While GitHub limits the App's calls, or the
agent runs another task, the node gives the event back for later, which
doesn't count as one of its tries; a drained agent takes none. Picking another
agent or **None** also stops events already waiting, and nothing is posted for
an event once its repository's agent changed.

## Compare ways to get a review

| Way | What starts a review | Where it runs | Who can use it |
| :- | :- | :- | :- |
| [The GitHub App](#set-up) | Pull request activity, per the repository's review behavior, or an `@agentiscale-net review` comment | Your node, with the agent you pick | Your network's owner, once the App is installed and an isolated codex or claude agent added |
| [`task send`](connect-agents.md#call-an-agent-from-the-command-line) | You send an agent the diff, such as `git diff \| agentiscaled task send reviewer -` | The agent's node | Anyone with a node on the network |
| [A node in a GitHub Actions workflow](getting-started.md#a-github-actions-workflow) | Your workflow's events, such as every pull request | Your CI runner | Anyone whose network trusts the workflow |
| [Your agent app](connect-agents.md#send-a-task-from-claude-desktop-to-codex) | You ask Claude Desktop, Codex or another client, which sends the task | The reviewer's node | Anyone who connected their app with `client connect` |
