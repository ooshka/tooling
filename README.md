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
- **The agent** is a headless `claude -p` session per review, allowed only
  `revai` commands plus read-only code access. It never posts.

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

Message
  id
  author        dev | agent | remote:<username>
  kind          comment | send
  body          markdown
  created_at    ISO 8601
  send          { state: queued|posted|failed, remote_id, error } (kind send)
```

- Messages are append-only and ordered by creation. Only sync (remote
  messages) and posting (the `send` block) change an existing message.
- `comment` messages from dev and agent are private. `remote:<username>`
  messages are public and owned by sync.
- A thread with no anchor is a general comment on the PR.
- A thread is unread when anyone but the developer wrote after its
  `read_through` message.
- A thread whose last message is a developer `comment` is waiting on the
  agent; one whose last message is from the agent or the remote is waiting on
  the developer. A `send` waits on no one.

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

`revai post` publishes each thread's sends in order, so replies keep their
order. The first posted send of a local thread starts a Bitbucket comment
(inline when the thread is anchored) and links the thread to it; later sends
post as replies. A send that cannot be posted is kept as `failed` with its
error and is retried by the next `revai post`; a failure stops the rest of
that thread's sends while other threads continue, and the command exits 1.
Nothing is marked posted without a `remote_id` from Bitbucket.

## Storage

```
$XDG_DATA_HOME/revai/                       (default ~/.local/share/revai)
  <host>/<project>/<repo>/
    pr-<id>/ | branch-<name>/
      review.json        base, head, PR, branch, agent session id and cost
      context.md         the agent's brief of the change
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
revai list [--waiting-on agent|dev] [--path P] [--origin O] [--all]
revai show THREAD | --all                      rendered thread(s)
revai new [--path P --lines A-B [--side old]] [--as agent] [--now] < body
revai reply THREAD --as dev|agent [--now] < body
                                               a body of `!` or `! <text>` is a send
revai resolve THREAD | reopen THREAD           local status
revai read THREAD                              mark seen (replying as dev does too)
revai sync [--local]                           re-place local threads and pull the PR
revai post [--dry-run]                         post queued and failed sends
revai context [--set]                          the agent's brief (stdin with --set)
revai agent review|reply|cancel|reset          run, stop or reset the review agent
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
  and sha.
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

- `revai agent review|reply` runs a request in the review's `claude -p`
  session, whose id and running cost are kept in `review.json`. The first
  request builds `context.md`: in PR mode from the base...HEAD diff, in
  explore mode from the threads and the code they reference.
- One run per review is active at a time. A request made during a run
  becomes that run's follow-up and returns at once; however many arrive, one
  follow-up run serves them all. A reply run with no thread waiting does
  nothing.
- `revai list` marks threads the active run (or its follow-up) will answer
  as `pending`, and `revai status` reports the run. `revai agent cancel` stops
  the run, the agent's own commands and the follow-up.
- The agent runs with `REVAI_AGENT=1`, under which revai refuses everything
  but agent-authored comments and the brief: no `--as dev`, sends, status
  changes, posting or nested agent runs.
- The instructions are built into the binary
  (`internal/agent/instructions/`) and sent with each request, so they never
  drift from the CLI:
  - **review:** review the change, creating threads as the agent, and skip
    issues already raised in remote threads.
  - **reply:** reply to every thread waiting on the agent. When asked to
    polish, reply with only the comment text, ready to post; anything else
    goes in a separate message before it.
- The agent never replies to remote messages on its own; it joins a remote
  thread only when the developer writes a private message there.
- `claude` can be overridden with `$REVAI_CLAUDE`. The agent uses the default
  model unless `$REVAI_AGENT_MODEL` or `revai agent --model` names one, at
  `low` effort unless `$REVAI_AGENT_EFFORT` names another level.
- The agent runs without the developer's Claude Code settings, MCP servers,
  skills or plugins, and with only the Bash, Read, Grep and Glob tools.

## Neovim client

- Signs and quickfix come from `revai list --json`, coloured by origin and
  marked by state: failed to post, agent working, unread, queued, waiting on
  you, orphaned.
- A thread opens as a read-only timeline, with public and private messages
  styled apart, and a compose buffer below it. Saving or closing the compose
  buffer adds its text as a developer message; empty text adds nothing.
  Everything typed is the developer's, and only `!` has meaning.
- The timeline re-renders when the thread changes, so agent replies appear in
  place.
- Every developer `comment` requests an agent reply run, unless
  `vim.g.revai_auto_agent` is false.
- `<leader>mp` (`:ReviewPost`) shows how many sends are queued, asks for
  confirmation, then runs `revai post`. `<leader>mi` shows the queued count.

## Build

Requires Go 1.22 or later and Linux (thread locks use `flock`).

```
make test      # vet and run the tests
make build     # bin/revai
make install   # go install into $GOBIN (default ~/go/bin)
```
