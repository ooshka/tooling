# revai

Review AI: a local PR review workspace where a developer and an AI agent
discuss code privately alongside the public Bitbucket Data Center conversation.

Each review thread holds one timeline mixing public comments, mirrored from
the pull request, with private messages between the developer and the agent
that never leave the machine. A posted comment keeps the discussion that led
to it.

## Principles

- One source of truth for every review comment, whatever its origin: the
  developer, the agent, or the remote PR.
- Deterministic code for everything that can be deterministic: storage, sync,
  anchoring and posting. The agent reviews and discusses; it never manages
  files.
- Nothing is stored in the repository under review.
- Nothing is posted to Bitbucket except a send the developer writes.
- Clients hold no review logic. They invoke the CLI and render its JSON.

revai does not replace the Bitbucket web UI (no approvals, merges or build
status) and supports only Bitbucket Data Center.

## Architecture

```
            ┌──────────────┐   ┌──────────────────┐
            │   Neovim UI  │   │ Agent (claude -p)│
            │ signs, float,│   │ instructions:    │
            │ quickfix     │   │ review, reply    │
            └──────┬───────┘   └────────┬─────────┘
                   │  revai CLI (JSON)  │
                   └─────────┬──────────┘
                     ┌───────┴────────┐
                     │     revai      │
                     │ store · anchor │
                     │ sync · post    │
                     └──┬──────────┬──┘
                        │          │
          $XDG_DATA_HOME/revai   Bitbucket DC REST API
```

- **revai** is a single Go binary using only the standard library, and the
  only component that reads or writes review data. It also owns all agent
  orchestration.
- **Neovim** (in `~/.config/nvim`, `lua/user/revai/`) is a view over
  `revai list` / `revai show`; writing a message goes through the CLI.
- **The agent** is a fresh headless `claude -p` session per request, allowed
  only `revai` commands plus read-only code access. It never posts.

## Data model

```
Thread
  id            short random id, unique within the review (bb<id> for remote)
  origin        dev | agent | remote
  anchor        { path, side: new|old, start, end, snippet, sha } | null
  remote        { comment_id, version, state: open|resolved, outdated } | null
  status        open | resolved | orphaned
  messages      [Message]
  read_through  id of the last message the developer has seen
  from          id of the thread this one was split out of, if any
  baseline      anchor of the code the thread was written about, once it has moved or
                been posted
  audit         { sha, verdict: addressed|needs_work, message } of the last check

Message
  id
  author        dev | agent | remote:<username>
  kind          comment | send
  body          markdown
  created_at    ISO 8601
  send          { state: queued|posted|failed, remote_id, error, unconfirmed } (kind send)
  mine          the developer wrote this remote message on Bitbucket
```

- Messages are append-only and ordered by creation. Only sync (remote
  messages), posting (the `send` block) and `revai unqueue` change or remove an
  existing message.
- `comment` messages from dev and agent are private. `remote:<username>`
  messages are public and owned by sync.
- A thread with no anchor is a general comment on the PR.
- A thread is unread when anyone but the developer wrote after its
  `read_through` message.
- A thread whose last message is a developer `comment` is waiting on the
  agent; one whose last message is from the agent or the remote is waiting on
  the developer. A `send` waits on no one, nor does a comment the developer
  wrote on Bitbucket, recognised as by the user the access token belongs to.
- A thread's **stage**, in `revai list --json` and counted by `revai status`,
  says who has to act:
  - `dev`: it waits on the developer, or a send failed to post.
  - `agent`: it waits on the agent, or the active run is answering it.
  - `ready`: nobody's turn, with sends queued for `revai post`.
  - `done`: resolved, or nothing left to say or post.

- An audit's **verdict** says why a thread is the developer's turn; it is not
  a stage. `revai list --json` gives it as `verdict` only while the message
  that carries it is the thread's last and the thread is not resolved, so any
  answer ends it.

### Sends

A `send` is the developer's decision to post, and only the developer can
create one. Its body is fixed when it is written:

- `! <text>` posts `<text>`.
- A bare `!` posts the body of the message immediately before it, whatever
  its author. Asked to polish, the agent replies with only the comment text,
  so `!` after it posts exactly that.

A send is saved as `queued` and nothing reaches Bitbucket until `revai post`,
so a review is written locally and published in one go, as with a Bitbucket
review. `revai status` counts the queued sends and `revai post --dry-run`
lists what would be posted. `--now` on `revai new` or `revai reply` posts the
thread's waiting sends as soon as the send is saved.

`revai unqueue THREAD` takes back the thread's latest send that is not posted.
A send that copies the message before it is removed; one with text of its own
stays as a private comment, which a bare `!` right after it queues again. An
`unconfirmed` send is refused, since it may already be on the PR.

`revai post` publishes each thread's sends in order, so replies keep their
order. The first posted send of a local thread starts a Bitbucket comment
(inline when the thread is anchored) and links the thread to it; later sends
post as replies. A send that cannot be posted is kept as `failed` with its
error and is retried by the next `revai post`; a failure stops the rest of
that thread's sends while other threads continue, and the command exits 1.
Nothing is marked posted without a `remote_id` from Bitbucket.

A send is saved as `unconfirmed` before its request goes out, and stays so when
no answer comes back (a timeout, a server error, an interrupted run). The next
`revai post` first looks on the PR for a comment of yours with its text, in the
same place and no older than the send, and links to that instead of posting
again.

## Storage

```
$XDG_DATA_HOME/revai/                       (default ~/.local/share/revai)
  <host>/<project>/<repo>/
    pr-<id>/ | branch-<name>/
      review.json        base, head, PR, branch, agent spend
      context.md         the agent's brief of the change
      discussion.md      the agent's record of what the review has established
      agent.json         the active agent run, if any
      threads/<id>.json  one file per thread
```

- The repository key comes from the git remote URL, so clones and worktrees
  of one repository share a store.
- The review key is the PR id when one exists, otherwise the branch. A branch
  review moves to its PR key when `sync` first finds the PR, and the branch
  still resolves to it.
- Every write goes to a temporary file followed by a rename, and thread
  updates hold a per-thread lock, so Neovim, the agent, sync and posting never
  overwrite each other.
- The data is plain JSON, so it can be backed up or synced between
  workstations with any file-sync tool.

## CLI

Every command takes `--json` for machine output and finds the repository and
review from the working directory. `--review KEY` (or `$REVAI_REVIEW`)
overrides the review; a bare PR number selects `pr-<number>`.

```
revai status                                   current review, counts, agent run
revai list [--waiting-on agent|dev] [--path P] [--origin O] [--verdict V] [--all]
revai show THREAD | --all                      rendered thread(s)
revai new [--path P --lines A-B [--side old]] [--as agent] [--now] < body
revai reply THREAD --as dev|agent [--now] < body
                                               a body of `!` or `! <text>` is a send
revai unqueue THREAD                           take back its latest unposted send
revai resolve THREAD | reopen THREAD           local status
revai read THREAD                              mark seen (replying as dev does too)
revai sync [--local]                           re-place local threads and pull the PR
revai post [--dry-run]                         post queued and failed sends
revai context [--set]                          the agent's brief (stdin with --set)
revai focus [--set|--clear]                    your direction for the agent, in every prompt (stdin with --set)
revai agent review|reply|audit|cancel|reset    run or stop the agent; reset forgets
                                               its brief and discussion
revai clear [--yes]                            delete the review; asks unless --yes
```

Exit codes: 0 on success, 1 when a command fails, 2 on a usage error.

## Anchoring

Sync runs only on request, never on a schedule.

- **Local threads** on the new side store a `snippet` and the `sha` they were
  placed at. `revai sync` re-places them in the working tree: it follows a
  rename of the file since `sha`; when the snippet (whitespace-insensitive)
  matches exactly once it moves there; otherwise it maps the range through
  `git diff -U0 <sha>`, keeping the lines that survived, and uses that to
  choose among several snippet matches. A placed thread gets a fresh snippet
  and sha. When this clone does not have `sha`, only a snippet that matches
  exactly once places the thread.
- Placing a thread leaves its `baseline` alone: `anchor` is where the code is
  now, `baseline` what the thread was written about. Posting a thread sets the
  baseline to the code it was posted on; a remote thread's is the anchor it was
  first imported with.
- Sync reports the threads on the PR not yet checked against HEAD, and warns
  when the checkout is not the PR's latest commit. It never runs the agent.
- An open thread that cannot be placed becomes `orphaned`; an orphaned thread
  that can be placed again reopens. Resolved threads move but keep their
  status. Old-side and general threads are left alone.
- **Remote threads** use Bitbucket's anchor as given; Bitbucket tracks
  outdated comments itself, and outdated threads get no sign.

## Bitbucket Data Center

- **Server:** `$BITBUCKET_URL`, else `git config revai.bitbucketUrl` (the HTTP
  base, e.g. `http://host:7990`, since clones usually use ssh), else the
  origin URL when it is an http(s) clone URL. Project and repo come from the
  origin URL.
- **Auth:** an HTTP access token in `$BITBUCKET_READ_TOKEN`, never stored in
  the data directory or a repository. A read-scoped token is enough to
  comment, as its owner.
- **Finding the PR:** the one recorded in `review.json`, the `pr-<id>` key,
  or the PRs from the current branch, preferring an open one.
- **Reading:** each root comment of the PR's activities becomes thread
  `bb<comment id>`, its replies flattened into messages by time with private
  messages interleaved. `fileType` TO is the new side, FROM the old.
  Bitbucket's resolved state sets `remote.state`, and the thread's status
  follows it whenever it changes. A deleted comment's messages are dropped;
  the thread goes too unless it has private messages, in which case it is
  orphaned. Posted sends are not duplicated, and replies to them join the
  local thread that posted them.
- **Posting:** an inline comment anchors on the last line of the thread's
  range with the `lineType` the PR's diff gives that line. Bitbucket accepts
  any line and does not check `lineType`, so revai requires a new-side file
  to match the PR's latest commit; otherwise the send fails asking for a push
  or fetch. Orphaned threads without a remote comment cannot post.

## Agent

- `revai agent review|reply|audit` runs a request in a new `claude -p` session; the
  running cost of every run is kept in `review.json`. Nothing carries over
  between runs except what revai puts in the prompt:
  - `context.md`, the brief of the change. A run writes it first when it is
    missing or was written for an older HEAD or another base: in PR mode from
    the base...HEAD diff, in explore mode from the threads and the code they
    reference.
  - `discussion.md`, the record of decisions, open concerns and things ruled
    out across threads, each entry naming its threads.
  - For a reply run, every thread waiting on the agent in full, with the code
    around its anchor.
- A reply run answers its whole batch in one structured answer
  (`--json-schema`): its replies, one line of summary, and the rewritten
  discussion record or `null`. revai adds the replies, in order, to threads
  of the batch that still wait on the agent, ignores replies to any other
  thread, and reports batch threads left unanswered. The reply agent cannot
  write threads itself.
- Asked in a thread to split it up, the agent returns the new threads in the
  same answer, worded for the author unless the developer wants a discussion.
  revai opens them and lists them in the original thread, ahead of the
  agent's replies so that a bare `!` there still sends the last reply. The
  text of one that cannot be placed is kept in that list.
- An audit run follows a push: pull, `revai sync`, `revai agent audit`. It
  covers the unresolved threads on the PR not yet checked against HEAD, giving
  the agent each thread's baseline code, the code there now and the diff
  between them. The agent returns a verdict per thread and revai records it:
  - `addressed`: a message explaining what changed and why that settles the
    thread. The developer reads it and resolves the thread; the audit never
    does.
  - `needs_work`: what is still missing, then a follow-up for the author as
    the last message, so a bare `!` sends it.
  - `untouched`: no message; an earlier verdict stands.

  Threads waiting on the agent or with unposted sends are left alone and
  reported as held, as are unposted drafts written for older code. An orphaned
  thread is re-anchored when the agent finds where its code went. An audit
  re-places local threads first, and refuses to run unless HEAD is the PR's
  latest commit as of the last sync.
- One run per review is active at a time; a request made during a run is
  refused. A reply or audit run with no thread to work on does nothing.
- `revai list` marks threads the active run will answer as `pending`, and
  `revai status` reports the run. `revai agent cancel` stops the run and the
  agent's own commands. `revai agent reset` deletes the brief and the
  discussion record.
- The base is the PR's target branch once `sync` has found the PR, otherwise
  `origin/HEAD` or `main`. A run stops when the target branch is not in the
  clone.
- The prompt goes to `claude` on stdin, and `$BITBUCKET_READ_TOKEN` is removed
  from the agent's environment.
- The agent runs with `REVAI_AGENT=1`, under which revai refuses everything
  but agent-authored comments and the brief: no `--as dev`, sends, status
  changes, posting or nested agent runs.
- The instructions are built into the binary
  (`internal/revai/agent/instructions/`) and sent with each request, so they never
  drift from the CLI:
  - **review:** review the change, creating threads as the agent, and skip
    issues already raised in remote threads.
  - **reply:** answer every thread in the batch and keep the discussion
    record. When asked to polish, reply with only the comment text, ready to
    post; anything else goes in a separate reply before it.
  - **audit:** judge whether the pushed code settles each thread, and explain
    the change to the developer.
- The agent never replies to remote messages on its own; it joins a remote
  thread only when the developer writes a private message there.
- `claude` can be overridden with `$REVAI_CLAUDE`. The agent uses the default
  model unless `$REVAI_AGENT_MODEL` or `revai agent --model` names one, at
  `low` effort unless `$REVAI_AGENT_EFFORT` names another level.
- The agent runs without the developer's Claude Code settings, MCP servers,
  skills or plugins, and with only the Bash, Read, Grep and Glob tools.

## Neovim client

- Signs, quickfix, thread borders and the statusline all come from
  `revai list --json` and show each thread's stage with the same icon and
  colour, adding whether a send failed, the agent is working or there is
  something unread.
- The statusline counts threads by stage, and progress as the ready and done
  ones out of all.
- `<leader>mw` lists the threads waiting on you, `<leader>mq` those with sends
  to post and `<leader>ml` every open one, by stage. A list keeps its order
  while threads change, and a thread that leaves it does not make `]q` skip
  the next.
- A thread opens as a read-only timeline, with public and private messages
  styled apart, and a compose buffer below it. Saving or closing the compose
  buffer adds its text as a developer message; empty text adds nothing.
  Everything typed is the developer's, and only `!` has meaning.
- The timeline and the preview (`<leader>mk`) open at the first unread
  message, or at the end, and re-render when the thread changes, so agent
  replies appear in place.
- `<leader>my` queues the last message of the thread in the preview or thread
  window, as a reply of `!` does. It refuses a message that is already queued
  or on the PR, or that arrived after the thread was drawn.
- `<leader>mY` takes back the latest unposted send of the thread in the preview
  or thread window (`revai unqueue`), leaving the window open.
- The agent runs only on request: `<leader>ma` asks it to answer every
  thread waiting on it, as one batch, `<leader>mr` to review the change and
  `<leader>mv` to audit the PR's threads after a push. Verdicts show in lists
  and window titles, and `<leader>mV` lists the addressed threads to resolve.
- `<leader>mp` (`:ReviewPost`) shows how many sends are queued, asks for
  confirmation, then runs `revai post`. `<leader>mi` shows the queued count.

## Build

Requires Go 1.22 or later and Linux (thread locks use `flock`). Building and
installing are shared by every tool in this repo; see the
[repository README](../../README.md).
