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
- Nothing posted to Bitbucket without explicit confirmation.

## Non-goals

- Replacing the Bitbucket web UI: no approvals, merges or build status.
- Other forges (GitHub, Bitbucket Cloud). Keep the remote behind an interface,
  but implement Data Center only.
- Multi-user sync of the private layer.

## Architecture

```
            ┌──────────────┐   ┌──────────────────┐
            │   Neovim UI  │   │ Agent (claude -p)│
            │ signs, float,│   │ skills: review,  │
            │ quickfix     │   │ reply, post      │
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
- **Posting** runs in an interactive agent session the developer starts, which
  previews every queued message before sending.

### Data model

```
Thread
  id            short random id, unique within the review
  origin        dev | agent | remote
  anchor        { path, side: new|old, start, end, snippet, sha } | null
  remote        { comment_id, version, state: open|resolved } | null
  status        open | resolved | orphaned
  messages      [Message]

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
  review is renamed to its PR key when the PR is first seen.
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
revai sync                                     pull remote, re-anchor local threads
revai post [MESSAGE | --queued] [--dry-run]    send queued messages
revai gc                                       archive reviews of closed PRs
```

"Waiting on" is derived from each thread's last message: a thread whose last
message is a developer `comment` is waiting on the agent; a `send` never is.
The agent never
replies to remote messages on its own; it joins a remote thread only when the
developer writes a private message there asking it to.

### Anchoring

- **Remote threads** use Bitbucket's anchor (`path`, `line`, `lineType`,
  `fileType`) as given; Bitbucket tracks outdated comments itself.
- **Local threads** store `snippet` and `sha`. `sync` re-anchors them: when the
  snippet matches exactly once, move there; otherwise map the line through
  `git diff <sha> HEAD`. A thread that still cannot be placed is marked
  `orphaned`, with the agent as an optional fallback to place it.

Sync is only ever run on request, never on a schedule.

### Bitbucket Data Center

- Find the PR:
  `GET /rest/api/1.0/projects/{key}/repos/{slug}/pull-requests?at=refs/heads/<branch>&direction=OUTGOING`
- Read comments: `GET .../pull-requests/{id}/activities`, keeping `COMMENTED`
  actions; replies are nested under each comment's `comments`.
- Post: `POST .../pull-requests/{id}/comments` with `text`, an optional
  `anchor` for inline comments, and an optional `parent: {id}` for replies.
- Auth: an HTTP access token read from `$BITBUCKET_READ_TOKEN`, never from the
  data directory or a repository. Verify with a test post that a read-scoped
  token can comment.

### Posting

- Only `send` messages are posted, and only the developer creates them.
- Polishing happens in the discussion: asked to polish, the agent replies with
  only the comment text, so a bare `!` after it queues exactly that text.
- The `revai-post` skill runs in an interactive session: it previews each
  queued message (`revai post --dry-run`), and posts only after the developer
  confirms. The background agent is never allowed to run `revai post`.
- A failed post leaves the message `failed` with its error; nothing is marked
  posted without a `remote_id` from Bitbucket.

### Agent

- One `claude -p` session per review, its id and running cost kept in
  `review.json`. The first request builds `context.md`: PR mode (base...HEAD
  diff) or explore mode (the threads and the code they reference).
- Skills:
  - `revai-review`: review the change, creating threads with `--as agent`, and
    skip issues already raised in remote threads.
  - `revai-reply`: reply to every thread waiting on the agent. When asked to
    polish, reply with only the comment text, ready to post, with no preamble;
    anything else to say goes in a separate message before it.
  - `revai-post`: interactive; preview and post queued messages.
- Neovim starts the background agent automatically on every developer
  `comment`. While a run is pending, further replies do not start new runs:
  the next run answers every waiting thread.
- Run queueing and status (pending, unread) stay in the Neovim client, keyed by
  thread id.

### Neovim client

- Signs and quickfix built from `revai list --json`, coloured by origin and
  marked by state (agent working, unread, waiting on you, queued, orphaned).
- A thread opens as a read-only timeline (author, time, public and private
  styled apart) with a compose buffer below it. Saving or closing the compose
  buffer adds the text as a developer message; empty text adds nothing. There
  are no prefixes: everything typed is the developer's, and only `!` has
  meaning.
- The timeline re-renders when the thread changes, so agent replies appear in
  place.
- Keymaps keep the current `<leader>m` layout where it still applies.
- Lives in the user's Neovim config (`~/.config/nvim`), not in this
  repository. The CLI's `--json` output is the only interface between them.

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
   handling against the CLI; the `revai-review` and `revai-reply` skills;
   retire the `pr-*` skills.
5. **Local anchoring.** Deterministic re-anchoring in `revai sync` for local
   threads, with orphan marking.
6. **Bitbucket read.** PR discovery, activities fetch, remote threads in the
   store, manual `revai sync`. Tests against recorded API responses.
7. **Bitbucket post.** `revai post` with dry-run previews, the `revai-post`
   skill, failure handling. Confirm token scope first.
8. **Housekeeping.** `revai gc`, branch-to-PR review renames, release builds
   and installation with `go install`.

## Open questions

- How resolved and outdated remote threads appear in signs and quickfix.
- Packaging alongside Hive and the Neovim config across workstations (tracked
  outside this project).
