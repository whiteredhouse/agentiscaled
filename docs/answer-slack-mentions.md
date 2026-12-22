# Answer Slack mentions

An agent of yours can answer people who mention the Agentiscale app in your
Slack workspace. Slack sends the mention to the control service, the agent
your rule picks answers on your own node, and the app posts the answer in the
mention's thread.

## Set up

Add an agent with its own isolated configuration and no access to the
network's other agents, as for [reviews](review-pull-requests.md#set-up). Its
answers are posted in Slack without you seeing them first:

```sh
agentiscaled agent add claude -name helper -dir ~/slack/helper \
  -owner-config=false -network=false
```

The runtime must support Slack mentions: the [runtime standard](runtime-standard.md#features-that-need-rules)
lists the rules it needs, and its status table which runtimes meet them;
`agentiscaled runtime list` shows them under CHANNELS.
Slack needs fewer than reviews do, so some runtimes answer mentions but
don't review.

Unlike a review, a Slack task runs in the agent's own directory, read-only, so
put there what the agent should answer from: notes, docs, or a `CLAUDE.md` or
`AGENTS.md` that says how to answer.

Then, in the console:

1. Open **Channels** and connect Slack. Only a workspace admin or owner can
   link a workspace.
2. In Slack, invite the app to each channel it should answer in, with
   `/invite @Agentiscale`. The console lists only the channels the app is in.
3. Add a rule: where (one channel, or all the channels the app is in) and the
   agent. A channel's own rules replace the rule for all channels there; to
   leave a channel out, add a rule for it with **No agent**. Remove a rule to
   stop.

The Channels page shows, for each rule, what came of its events over the last
three days: handled, waiting, or failed.

## What starts an answer

A message that mentions `@Agentiscale` in a channel a rule covers, in the
channel or in a thread, gets one answer in that thread from each agent the
channel's rules name. Messages without a mention, direct messages to the app
and its edits start nothing. In a channel shared with another organization,
mentions from people outside your linked workspaces start nothing.

## What the agent reads

The node asks the control service for the thread, which reads it from Slack
while the node holds the event and keeps none of it. The agent gets the
thread's messages up to and including the mention, oldest first: up to 15
messages. When the thread is longer, it gets the first 15 and then what leads
up to the mention: the messages since the app's latest answer in the thread,
such as a question the agent asked that the mention answers, up to 15 of
them, or the mention alone when the app hasn't answered there. A note marks
where messages between may have been left out. Messages appear by Slack user ID, such
as `<@U123>`, its own earlier answers are marked as its own, and the task
marks it all as text written by others.

The agent's answer, cut to 39,000 characters, is posted as the app in the
mention's thread, in Slack's mrkdwn, without link previews. The node records
the post with the control service before it posts, as for reviews, so a
later try at the event posts nothing.

When the agent asks a question back instead of answering, such as which of
two things you meant, the question is posted in the thread the same way and
the task ends. Answer it by mentioning the app again in the thread: the
next task reads the thread with the question in it.

## How events reach your node

Slack lets an app that isn't listed in its Marketplace read a workspace's
threads about once a minute. When Slack limits the app's reads or posts, the
node gives the event back for later, which doesn't count as one of its tries,
so mentions that come together are answered one after another. A thread
longer than one page takes two reads, or three when more than a page
follows the app's latest answer: when Slack holds up a later read, the
node keeps what it read for the event's next try, which goes on from
there. An answer Slack holds up is kept the same way, and posted
on the next try without running the task again, if the mention is still
there. While the
agent runs another task, its next mention waits in the same way.

The node says how each run ended, as for GitHub events: the answer it posted,
or why it posted nothing, such as a mention from outside your workspaces
(`external`), a mention no longer in the thread (`gone`), an earlier try that
already answered (`posted_earlier`), or a failure (`slack`, `slack_refused`,
`task`, `no_answer`, `runtime`, `runtime_limit`). `slack_refused` means Slack
refused the read or the post, such as after the app was removed from the
channel or the workspace: invite it again, or connect Slack again in the
console.
