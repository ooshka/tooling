# revai roadmap

revai ("review ai") is a local PR review workspace shared by a developer and an
AI agent. Each review thread mixes a public conversation, mirrored from
Bitbucket Data Center, with a private conversation between the developer and
the agent that never leaves the machine.

## Goals

- One source of truth for every review comment, whatever its origin: the
  developer, the agent, or the remote PR.
- Private discussion alongside public comments, so a posted reply keeps the
  reasoning that led to it.
- Deterministic code for everything that can be deterministic (storage, sync,
  anchoring, posting). The agent reviews and discusses; it never manages files.
- Nothing stored in the repository under review.
- Nothing posted to Bitbucket except a `send` the developer writes.

## Non-goals

- Replacing the Bitbucket web UI: no approvals, merges or build status.
- Other forges (GitHub, Bitbucket Cloud). Keep the remote behind an interface,
  but implement Data Center only.
- Multi-user sync of the private layer.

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

- **revai** is a single Go binary that uses only the standard library. It is
  the only component that reads or writes review data.
- **Neovim** is a view over `revai list` / `revai show`. Writing a comment adds
  a message through the CLI; there is no file editing.
- **The background agent** is a headless `claude -p` session per review,
  allowed only `Bash(revai *)` plus read-only code access. It never posts.
- **Posting** happens when the developer saves a send: its exact text is
  already in front of them, so saving it is the confirmation.

### Data model

```
Thread
  id            short random id, unique within the review
  origin        dev | agent | remote
  anchor        { path, side: new|old, start, end, snippet, sha } | null
  remote        { comment_id, version, state: open|resolved } | null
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

- Messages are append-only and ordered by creation; nothing edits an existing
  message except sync (remote messages) and posting (the `send` block).
- `comment` messages from dev and agent are private. Messages from
  `remote:<username>` are public and owned by sync.
- A `send` message is the developer's decision to post. Its body is fixed when
  it is created: `! <text>` uses `<text>`; a bare `!` copies the body of the
  message immediately before it, whatever its author. Posting fills in
  `remote_id`, so the private discussion and the published comment sit together
  in one timeline.
- A local thread whose first `send` is posted gains a `remote` block; later
  sends in that thread post as replies.

### Storage

```
$XDG_DATA_HOME/revai/                       (default ~/.local/share/revai)
  <host>/<project>/<repo>/
    pr-<id>/ | branch-<name>/
      review.json        base, head, PR id, agent session id and cost
      context.md         the agent's brief of the change
      threads/<id>.json  one file per thread
```

- The repository key comes from the git remote URL, so clones and worktrees of
  one repository share a store.
- The review key is the PR id when one exists, otherwise the branch. A branch
  review is renamed to its PR key when `sync` first sees the PR, and
  `review.json` keeps the branch so the branch still resolves to it.
- Every write goes to a temporary file followed by a rename. One file per
  thread keeps concurrent writers (Neovim, agent, sync) off each other's data.
- The data directory is plain JSON so it can be backed up or synced between
  workstations with any file-sync tool.

### CLI

All commands take `--json` for machine output and detect the repository and
review from the working directory (`--review` overrides).

```
revai status                                   current review, counts, session
revai list [--waiting-on agent|dev] [--path P] [--origin O] [--all]
revai show THREAD | --all                      rendered thread(s)
revai new --path P --lines A-B [--side old] [--as agent] < body
revai reply THREAD --as dev|agent < body       a body of `!` or `! <text>` is a send
revai resolve THREAD | reopen THREAD           local status
revai read THREAD                              mark seen (replying as dev does too)
revai sync                                     re-anchor local threads (and pull remote)
revai post [--dry-run]                         retry sends that did not post
revai context [--set]                          the agent's brief (stdin with --set)
revai agent review|reply|cancel|reset          run, stop or reset the review agent
revai gc                                       archive reviews of closed PRs
```

A thread is unread when anyone but the developer wrote after its
`read_through` message.

"Waiting on" is derived from each thread's last message: a thread whose last
message is a developer `comment` is waiting on the agent; a `send` never is.
The agent never
replies to remote messages on its own; it joins a remote thread only when the
developer writes a private message there asking it to.

### Anchoring

- **Remote threads** use Bitbucket's anchor (`path`, `line`, `lineType`,
  `fileType`) as given; Bitbucket tracks outdated comments itself.
- **Local threads** on the new side store `snippet` and `sha`. `sync`
  re-places them in the working tree: follow a rename of the file since
  `sha`; when the snippet (whitespace-insensitive) matches exactly once, move
  there; otherwise map the range through `git diff -U0 <sha>`, keeping the
  lines that survived, and use that to choose among several snippet matches.
  A placed thread gets a fresh snippet and sha.
- An open thread that cannot be placed becomes `orphaned`; an orphaned
  thread that can be placed again reopens. Resolved threads move but keep
  their status. Old-side and general threads are left alone.
- The agent may later serve as a fallback to place orphaned threads.

Sync is only ever run on request, never on a schedule.

### Bitbucket Data Center

- Server: `$BITBUCKET_URL`, else `git config revai.bitbucketUrl` (the HTTP
  base, e.g. `http://host:7990`, since clones use ssh), else the origin URL
  when it is an http(s) clone URL. Project and repo come from the origin URL.
- Find the PR: the one recorded in `review.json`, the `pr-<id>` key, or
  `GET /rest/api/1.0/projects/{key}/repos/{slug}/pull-requests?at=refs/heads/<branch>&direction=OUTGOING&state=ALL`,
  preferring an open PR.
- Read comments: `GET .../pull-requests/{id}/activities` (paged), keeping
  `COMMENTED`/`ADDED` actions; replies are nested under each comment's
  `comments`. Activities are only roughly newest first, so threads are sorted
  by creation time.
- Each root comment becomes thread `bb<comment id>` (origin `remote`), its
  replies flattened into messages ordered by time with private messages
  interleaved. The anchor comes from the comment (`fileType` TO is the new
  side, FROM the old); `orphaned` becomes `remote.outdated`, and those threads
  get no sign. `threadResolved` sets `remote.state`, and the thread's status
  follows it whenever it changes. A deleted comment's messages are dropped;
  the thread goes too unless it has private messages, in which case it is
  orphaned. Comments that are posted sends are not duplicated, and replies to
  them join the local thread that posted them.
- Post: `POST .../pull-requests/{id}/comments` with `text`, an optional
  `anchor` for inline comments, and an optional `parent: {id}` for replies.
  An inline anchor takes the last line of the thread's range, `diffType`
  `EFFECTIVE`, and the `lineType` the PR's diff gives that line. Bitbucket
  accepts lines outside the diff and does not check `lineType`, so revai
  checks instead: a new-side file must match the PR's latest commit, or the
  send fails asking for a push or fetch.
- Auth: an HTTP access token read from `$BITBUCKET_READ_TOKEN`, never from the
  data directory or a repository. A read-scoped token can comment, as its
  owner: commenting needs only repository read access.

### Posting

- Only `send` messages are posted, and only the developer creates them.
- Polishing happens in the discussion: asked to polish, the agent replies with
  only the comment text, so a bare `!` after it queues exactly that text.
- A send posts as soon as it is saved: `revai new` or `revai reply` with a
  `!` body creates the send and posts it, together with any earlier sends of
  that thread still waiting. Saving is the developer's confirmation, since the
  send's text is fixed and visible when it is written. The background agent
  can neither create sends nor run `revai post`.
- A failed post leaves the message `failed` with its error, and the command
  that saved it exits non-zero; a send that cannot be posted at all (no PR,
  server or token) fails the same way. Nothing is marked posted without a
  `remote_id` from Bitbucket. `revai post` retries every send that did not
  post, and `--dry-run` lists them. A failure stops the rest of that thread's sends, so replies keep their
  order; other threads still post. Orphaned threads without a remote comment
  are refused.

### Agent

- revai owns all agent orchestration; clients only request runs and display
  their state.
- `revai agent review|reply` runs requests in the review's `claude -p`
  session, its id and running cost kept in `review.json`. The first request
  builds `context.md`: PR mode (base...HEAD diff) or explore mode (the threads
  and the code they reference).
- One run per review is active at a time, described in `agent.json`. A
  request made during a run becomes that run's follow-up and returns at once;
  however many arrive, one follow-up run serves them all. A reply run with no
  thread waiting does nothing.
- `revai list` marks threads the active run (or its follow-up) will answer as
  `pending`, and `revai status` reports the run. `revai agent cancel` stops
  the run, the agent's own commands, and the follow-up.
- The agent runs with `REVAI_AGENT=1`, under which revai refuses everything
  but agent-authored comments and the brief: no `--as dev`, sends, status
  changes, posting or nested agent runs.
- The agent's instructions are built into revai
  (`internal/agent/instructions/`) and sent with each request. Nothing is
  installed into Claude Code, so instructions never drift from the binary:
  - review: review the change, creating threads with `--as agent`, and
    skip issues already raised in remote threads.
  - reply: reply to every thread waiting on the agent. When asked to
    polish, reply with only the comment text, ready to post, with no preamble;
    anything else to say goes in a separate message before it.
- Neovim requests a reply run on every developer `comment`.

### Neovim client

- Signs and quickfix built from `revai list --json`, coloured by origin and
  marked by state (agent working, unread, waiting on you, failed to post, orphaned).
- A thread opens as a read-only timeline (author, time, public and private
  styled apart) with a compose buffer below it. Saving or closing the compose
  buffer adds the text as a developer message; empty text adds nothing. There
  are no prefixes: everything typed is the developer's, and only `!` has
  meaning.
- The timeline re-renders when the thread changes, so agent replies appear in
  place.
- Keymaps keep the current `<leader>m` layout where it still applies.
- Lives in the user's Neovim config (`~/.config/nvim`), not in this
  repository. The CLI's `--json` output is the only interface between them,
  and the client holds no review logic of its own: it invokes and renders.

## Implementation steps

Each step ends with tests passing and the tool usable at that level.

1. **Scaffold.** Package layout, CLI entry point, test runner, CI-free
   `make test`.
2. **Store.** Data model, repository and review resolution, atomic thread I/O,
   `status`, `list`, `show`, `new`, `reply` (including sends), `resolve`. Fixture tests
   for every command.
3. **Neovim client.** Signs, timeline and compose windows, quickfix and
   navigation on top of the CLI, in `~/.config/nvim`; retire
   `user/review.lua`.
4. **Agent.** Background queue, automatic runs on developer replies, session
   handling against the CLI; review and reply instructions; retire the
   `pr-*` skills.
5. **Local anchoring.** Deterministic re-anchoring in `revai sync` for local
   threads, with orphan marking.
6. **Bitbucket read.** PR discovery, activities fetch, remote threads in the
   store, manual `revai sync`. Tests against recorded API responses.
7. **Bitbucket post.** Sends post when saved, `revai post` retries with
   dry-run previews, failure handling.
8. **Housekeeping.** `revai gc`, release builds
   and installation with `go install`.

## Open questions

- Whether outdated remote threads should be re-placed locally (their old
  line through the diff) instead of losing their sign.
- Packaging alongside Hive and the Neovim config across workstations (tracked
  outside this project).
