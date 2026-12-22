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

The agent gives its answer through the node, which has the control service
post it as the App once the task ends: a review on the commit the agent read, with a summary and up to
30 inline comments on lines of the diff, or a reply for a mention. It never
approves or requests changes, and an event gets one answer. An agent that
gives none gets its final answer posted instead, as a review without inline
comments or as the reply. When the agent asks a question back about a
mention, such as which function you meant, the question is posted as the
reply; answer it by mentioning `@agentiscale-net` again. The task for a mention
gets the latest 20 comments of the conversation before it, the App's earlier
replies among them, so a short answer keeps the question it answers. A review that asks
a question posts nothing, as no one is there to answer it.

A pull request's events for one agent run one at a time, oldest first, so two
reviews of one pull request never run at once. A review is posted on the
commit the agent read, whatever was pushed meanwhile: with **After every
push**, the newer commit gets its own review. A diff an agent reviewed already
gets no second review from it on its own, only when someone asks. That holds
on a new commit too, as long as the pull request still makes the same changes
at the same lines, as after an empty commit, or a clean merge of the base
branch or a clean rebase that changes nothing above or around them in their
files. The same change at another place is reviewed again.

### Later reviews build on earlier ones

A later review of a pull request by the same agent picks up where the last
one left off. The control service tells the node, with each event, which of
the agent's reviews of that pull request were posted (the commit, GitHub's
ID and the IDs of the review threads each started, never the text), and the
node reads the rest from GitHub. The agent gets:

- its latest review's summary and the commit it was on;
- the open threads its earlier reviews started, named T1, T2 and so on, each
  with its finding, the latest replies people wrote in it (saying when
  earlier replies were left out) and whether its lines changed since;
- what people wrote in the conversation since that review;
- the changes since that commit, when the branch still holds it, to start
  with. The review still covers the whole diff, which can hold code no
  earlier review saw, as after the base branch changed. After a
  rebase or force push that dropped it, or when those changes are too long
  to show whole or GitHub can't give them, the agent reviews the whole diff
  again, with its earlier review in mind.

A review that starts on its own focuses on what changed; one asked for with
`@agentiscale-net review` covers the whole pull request again. Either way the
agent says which earlier findings still stand without repeating them, and
answers the replies. With `post_review`'s `resolve`, it names its open
threads whose issue the changes fixed. When the node reports the posted
review to the control service, it names the threads the review started and
those the agent named. The control service keeps the first, and resolves
those of the second that are the agent's: only threads that the same agent's
earlier reviews of that pull request started, as GitHub confirms. GitHub
resolves a thread only for a token that may write the repository's contents,
so the control service resolves them with a token of the App's that it
mints for that alone and never hands out: the node's and the agent's access
to the code stays read-only. So it never resolves another agent's or a
person's thread, nor any when the review wasn't posted. A thread that fails
to resolve stays open for a later review, as do threads of an installation
whose owner hasn't accepted the App's Contents write permission. A review
whose run the control service no longer keeps (runs are kept 30 days) isn't
built on, and a review posted before the control service kept threads has
none to build on.

## What the agent can access

What a pull request says can try to steer the agent, so the console offers,
and the node runs events on, only an agent with its own isolated
configuration (`-owner-config=false`) and no access to the network's other
agents (`-network=false`), on a runtime that supports reviews (the
[runtime standard](runtime-standard.md#features-that-need-rules) lists the
rules it needs and which runtimes meet them; `agentiscaled runtime list`
shows them under CHANNELS). It runs read-only, without your sign-ins, tools,
skills or MCP servers, and signs in on its own, apart from you.

The node holds no GitHub token. The control service, which keeps the App's
key, reads GitHub for the node while it holds the event, only in the event's
repository and never to change anything, with a read-only token that stays in
the service. Everything the node and the agent read from GitHub passes
through the service on the way, and it keeps none of it: the pull request's
text, diff and conversation, the repository's instruction files, and any file
the agent reads with `github_get` (all of the agent's file reads when the
repository isn't copied). Only the copy of the repository skips the service:
GitHub gives a link to its archive that works for a few minutes, and the node
downloads it from GitHub with no access of its own. Nothing on your
machine can write to GitHub either: the service posts each answer for the
node, where the event says and only as a comment, and keeps no text of it.
(With a control service from before that, the node gets a read-only token from
the App for the event's repository only, which GitHub expires within an hour,
and reads GitHub itself; with one from before posting, its token may also
comment, and the node posts itself.) For each task the node:

- copies the repository at the pull request's head commit into a new directory
  and runs the task there, read-only and confined to it, so the agent can read
  the code around the change. The copy holds only files and directories, no
  links, and is removed when the task ends. A task that can't get a directory
  of its own doesn't run, and the event is taken again later. A repository over
  200 MB compressed, 1 GB or 100,000 files is not copied: the task gets an empty
  directory and reads files through GitHub instead. A Codex agent does the same
  when the copy has more skills than Codex can turn off on its command line. The copy's own `CLAUDE.md`, `AGENTS.md` and
  skills came with the pull request, so the task loads none of them.
- gives the agent an MCP server, `agentiscale-github`, which reads GitHub with
  the node's access. Its bearer works only for that task, and ends with it.
  - `github_get` reads the pull request, its files, commits, review comments,
    reviews and conversation, the issues it or the comment links, and the
    repository's files, commits and comparisons. It refuses every other pull
    request and issue, and every other repository.
  - `post_review`, for a review, gives a summary and inline comments, each on
    a file and line of the diff. The agent says only what to post: it is
    posted as a comment, never an approval or a request for changes, on the
    commit the agent read. It refuses more than 30 inline comments or 64 KB in
    all, and an inline comment on a line the diff doesn't show, saying why, so
    the agent can fix the review and give it again.
    With `resolve`, it names the open threads of its earlier reviews that the
    changes fixed, which are resolved once the review is posted.
  - `reply`, for a mention, gives a reply for the conversation, up to 64 KB.

  Nothing is posted while the task runs: the node keeps the last answer the
  agent gave and has it posted once the task ends, also when the task then
  fails. Right before posting, the node records the post with the control service,
  which grants it only while the node holds the event, and keeps it as
  metadata (a review or a reply, the commit, the inline comment count; never
  the text): afterwards the node says how the post went, with GitHub's ID for
  it. A later try at the event, on any node, then posts nothing, whatever
  became of that post, so nothing is posted twice. If GitHub surely refused
  the post (no connection to GitHub was made, or GitHub limits the App's
  calls), the node records the refusal and gives the event back, and the
  event runs again later. If GitHub refuses a review's inline comments, as
  when the diff changed under them, the review is posted again with them in
  its summary, and the run counts no inline comments. A post that reached a
  connection to GitHub and then failed in a way that doesn't say whether
  GitHub took it (a server error, a timeout, or the connection lost before an
  answer) counts as posted, at the cost of a review lost on the rare post
  GitHub didn't take; `@agentiscale-net review` asks for it again. When the
  control service posts, it records how the post went itself, and holds the
  event while the post is out, so a later try learns whether it went out.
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
Like a CI runner with its queue, an agent takes one event at a time, the
oldest that is ready: while it runs a task, its other events wait in the
control service's queue, and the node takes them once the agent is free. An
event waiting out a retry, or given back for later, isn't ready, so a newer
event of another pull request can go first; the events of one pull request
always go in order. An event the node could
not handle, such as when GitHub or the model's API is unreachable, goes back
to the queue and is taken again after a wait that grows with each try: a
minute, then 4, then 16, then an hour, so its 5 tries span more than an hour.
After the last, no node takes it again.
While GitHub limits the App's calls, or the agent's runtime account is out of
its usage limit, the node gives the event back for later, which doesn't count
as one of its tries; a drained agent takes none. Picking **None** stops events
already waiting. Picking another agent moves them to that agent, with their
tries afresh, so moving a repository off an agent whose node is down keeps its
waiting reviews; nothing is posted for a moved event by the agent before.

Each time the node takes an event is a run, which the control service keeps
for 30 days as metadata only: how it ended, and what was posted, never the
text. The node says how each run ended: what it posted, or why it posted
nothing, such as a fork, draft or closed pull request (`fork`, `draft`,
`closed`), a newer commit (`superseded`), a person who may not push
(`not_allowed`), a diff the App already reviewed (`reviewed`) or an earlier
try already answered (`posted_earlier`), or a failure (`no_token`, `token`,
`github`, `github_refused`, `checkout`, `task`, `no_answer`). An agent whose
runtime stopped on an error ends as `runtime_limit` when the runtime's account
hit its usage limit or ran out of credits, and as `runtime` otherwise, such as
an overloaded model API. A `runtime` run is taken again while tries remain. A
`runtime_limit` run's event waits and is taken again every 30 minutes, without
spending its tries, until it expires after 72 hours: lift the limit with the
runtime's provider, or move the agent to another runtime
(`agent set -runtime`). The runtime's message is in the node's log, as
`task … of AGENT ended failed: …`. A run given back for
later ends as deferred, and one whose node stopped answering, as lost.

## Compare ways to get a review

| Way | What starts a review | Where it runs | Who can use it |
| :- | :- | :- | :- |
| [The GitHub App](#set-up) | Pull request activity, per the repository's rules, or an `@agentiscale-net review` comment | Your node, with the agent you pick | Your network's owner, once the App is installed and an isolated agent added on a runtime that supports reviews |
| [`task send`](connect-agents.md#call-an-agent-from-the-command-line) | You send an agent the diff, such as `git diff \| agentiscale task send reviewer -` | The agent's node | Anyone with a node on the network |
| [A node in a GitHub Actions workflow](getting-started.md#a-github-actions-workflow) | Your workflow's events, such as every pull request | Your CI runner | Anyone whose network trusts the workflow |
| [Your agent app](connect-agents.md#send-a-task-from-claude-desktop-to-codex) | You ask Claude Desktop, Codex or another client, which sends the task | The reviewer's node | Anyone who connected their app with `client connect` |
