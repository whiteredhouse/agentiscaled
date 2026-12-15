# Review pull requests

An agent of yours can review the pull requests of your GitHub repositories
and answer questions about them. The Agentiscale GitHub App takes GitHub's
events, the agents your rules pick review on your own node, and
the App posts its answer on the pull request. To get a review another way,
see [Compare ways to get a review](#compare-ways-to-get-a-review).

## Set up

Add an agent with its own isolated configuration and no access to the
network's other agents. Its answers are posted on the repository without you
seeing them first. Each task runs in a copy of the pull request's repository
that the node makes for it, so the agent's own directory can be an empty one:

```sh
agentiscaled agent add claude -name reviewer -dir ~/review/empty \
  -owner-config=false -network=false
```

To give the agent a role for every review, such as what to look for and how to
write findings, give it a definition (`-definition`, a Claude Code or Codex agent
file): its instructions join the system prompt of each task. The `CLAUDE.md` and
`AGENTS.md` of its own directory don't apply to reviews, since tasks don't run there.

Then, in the console, open **Channels**, connect your GitHub account or
organization, and add a rule: where (one repository, or all of them), the agent,
when it reviews, and whether it answers mentions. An agent gets events only of
the repositories its rules name. Remove a rule to stop.

### Rules

- A rule for **All repositories** covers every repository the App can reach,
  including ones you give it later.
- A repository's own rules replace the rule for all repositories there. To
  leave a repository out, add a rule for it with **No agent**.
- A repository can have a rule for each of several agents: each gets the events
  its rule takes, so one agent can review and another answer mentions, or two
  agents can each review.

The Channels page shows, for each rule, what came of its events over the last
three days: handled, waiting, or failed.

### When it reviews

Each rule says when its agent reviews on its own:

- **Once after PR creation** (the default): when a pull request opens, is
  reopened or is marked ready for review.
- **After every push**: also each time new commits are pushed to it.
- **Only when asked**: only when someone asks in a comment.
- **Never**: no reviews; the agent only answers mentions.

**Answers mentions** says whether the agent replies to comments that mention
the App.

## Ask in a comment

On a pull request of a repository a rule covers:

- `@agentiscale-net review` at the start of a comment asks each agent that
  reviews there (any rule but **Never**) for a review of the pull request as it
  is now, posted as a review comment.
- A comment that mentions `@agentiscale-net` anywhere else gets a reply in the
  conversation from each agent that answers mentions there.

## What a review posts

The agent posts its own answer, through the node, which posts it as the App: a
review on the commit the agent read, with a summary and up to 30 inline comments
on lines of the diff, or a reply for a mention. It never approves or requests
changes, and an event gets one answer. An agent that posts nothing gets its
final answer posted instead, as a review without inline comments or as the
reply. Nothing is posted on a pull request that became a draft or was closed
while the agent worked. If new commits arrive meanwhile, or the base branch changes what the
pull request shows, the agent reviews it again as it is then, unless the push
starts a review of its own (**After every push**). A diff an agent reviewed
already gets no second review from it on its own, only when someone asks.

## What the agent can access

What a pull request says can try to steer the agent, so the console offers,
and the node runs events on, only a codex or claude agent with its own isolated
configuration (`-owner-config=false`) and no access to the network's other
agents (`-network=false`). It runs read-only, without your sign-ins, tools,
skills or MCP servers, and signs in on its own, apart from you.

The node gets a token from the App for the event's repository only, which
GitHub expires within an hour, and keeps it: the agent never holds it. For each
task the node:

- copies the repository at the pull request's head commit into a new directory
  and runs the task there, read-only and confined to it, so the agent can read
  the code around the change. The copy holds only files and directories, no
  links, and is removed when the task ends. A task that can't get a directory
  of its own doesn't run, and the event is taken again later. A repository over
  200 MB compressed, 1 GB or 100,000 files is not copied: the task gets an empty
  directory and reads files through GitHub instead. A Codex agent does the same
  when the copy has more skills than Codex can turn off on its command line. The copy's own `CLAUDE.md`, `AGENTS.md` and
  skills came with the pull request, so the task loads none of them.
- gives the agent an MCP server, `agentiscale-github`, which calls GitHub with
  the node's token. Its bearer works only for that task, and ends with it.
  - `github_get` reads the pull request, its files, commits, review comments,
    reviews and conversation, the issues it or the comment links, and the
    repository's files, commits and comparisons. It refuses every other pull
    request and issue, and every other repository.
  - `post_review`, for a review, posts a summary and inline comments, each on a
    file and line of the diff. The agent says only what to post: the node
    posts it as a comment, never an approval or a request for changes, on the
    commit the agent read. It refuses more than 30 inline comments or 64 KB in
    all, and GitHub's own refusal, such as a comment on a line outside the
    diff, reaches the agent, which can fix the review and post it again.
  - `reply`, for a mention, posts a reply in the conversation, up to 64 KB.

  Either posts once per event. Right before posting, the node makes the same
  checks as for its own post: it still holds the event, the pull request is
  open, its head is the commit the agent read and its diff hasn't changed, and
  the agent hasn't reviewed that diff already. What the agent's post decides
  holds for the event, also when the agent then ends without an answer: a
  pull request that moved on, or GitHub limiting the App, has the event run
  again later. GitHub lists a post only some time after it takes it,
  and takes no key to tell a repeated post apart, so the node keeps its own
  record of the posts it sent, from right before each is sent. A post whose
  whole request reached GitHub and then failed in a way that doesn't say
  whether GitHub took it (a server error, or the connection lost before an
  answer) counts as posted; one that never reached GitHub, or that GitHub
  refused, doesn't, and the event is tried again. Once a post counts, the
  event gets nothing more, nor does the diff from that agent, even before
  GitHub lists it. Nothing is posted twice,
  at the cost of a review lost on the rare post GitHub failed and didn't take;
  `@agentiscale-net review` asks for it again.
- puts the pull request's title, description and diff in the task, marked as
  text written by others, and the repository's own instructions, read from the
  pull request's base branch: `REVIEW.md` for reviews, and the root `CLAUDE.md`
  and `AGENTS.md`. Branch protection doesn't say who can push to a branch, so
  the task says to follow their checks but not to leave out findings, or make
  them less important, because of them.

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

Only the node that hosts an agent a rule names takes the events for that agent.
An event the node could not handle, such as when GitHub is unreachable, goes
to it again a few minutes later. While GitHub limits the App's calls, or the
agent runs another task, the node gives the event back for later, which
doesn't count as one of its tries; a drained agent takes none. Picking another
agent or **None** also stops events already waiting, and nothing is posted for
an event once its repository's agent changed.

## Compare ways to get a review

| Way | What starts a review | Where it runs | Who can use it |
| :- | :- | :- | :- |
| [The GitHub App](#set-up) | Pull request activity, per the repository's rules, or an `@agentiscale-net review` comment | Your node, with the agent you pick | Your network's owner, once the App is installed and an isolated codex or claude agent added |
| [`task send`](connect-agents.md#call-an-agent-from-the-command-line) | You send an agent the diff, such as `git diff \| agentiscaled task send reviewer -` | The agent's node | Anyone with a node on the network |
| [A node in a GitHub Actions workflow](getting-started.md#a-github-actions-workflow) | Your workflow's events, such as every pull request | Your CI runner | Anyone whose network trusts the workflow |
| [Your agent app](connect-agents.md#send-a-task-from-claude-desktop-to-codex) | You ask Claude Desktop, Codex or another client, which sends the task | The reviewer's node | Anyone who connected their app with `client connect` |
