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
            │ quickfix     │   │ discuss          │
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

- **revai** is a single Python package that uses only the standard library. It
  is the only component that reads or writes review data.
- **Neovim** is a view over `revai list` / `revai show`. Writing a comment adds
  a message through the CLI; there is no file editing.
- **The agent** is a headless `claude -p` session per review, allowed only
  `Bash(revai *)` plus read-only code access. Skills describe how to review and
  discuss, and the three or four commands to use.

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
  visibility    private | public
  body          markdown
  created_at    ISO 8601
  remote_id     Bitbucket comment id (public messages only)
  posted_from   id of the private draft this was published from
  state         draft | queued | posted | failed (outgoing messages only)
  error         last post error, when state is failed
```

- Messages are append-only. The only mutation is `amend` on your own unsent
  draft.
- A thread with `origin: remote` mirrors a Bitbucket thread; its public messages
  are owned by sync. Private messages may be added to any thread.
- Posting turns a draft into a public message with `remote_id` and
  `posted_from`, so the private discussion and the published reply sit together
  in one timeline.
- A local thread that gets posted gains a `remote` block; from then on sync
  owns its public messages too.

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
revai reply THREAD --as dev|agent [--draft] < body
revai amend MESSAGE < body                     unsent drafts only
revai resolve THREAD | reopen THREAD           local status
revai queue MESSAGE                            mark a draft ready to post
revai sync                                     pull remote, re-anchor local threads
revai post [MESSAGE | --queued] [--dry-run]    send queued drafts
revai import PR_REVIEW_DIR                     one-off migration from markdown
revai gc                                       archive reviews of closed PRs
```

"Waiting on" is derived from each thread's last message: a thread whose last
message is from the developer (or a remote user, for threads the developer has
asked the agent to watch) is waiting on the agent.

### Anchoring

- **Remote threads** use Bitbucket's anchor (`path`, `line`, `lineType`,
  `fileType`) as given; Bitbucket tracks outdated comments itself.
- **Local threads** store `snippet` and `sha`. `sync` re-anchors them: when the
  snippet matches exactly once, move there; otherwise map the line through
  `git diff <sha> HEAD`. A thread that still cannot be placed is marked
  `orphaned`, with the agent as an optional fallback to place it.

### Bitbucket Data Center

- Find the PR:
  `GET /rest/api/1.0/projects/{key}/repos/{slug}/pull-requests?at=refs/heads/<branch>&direction=OUTGOING`
- Read comments: `GET .../pull-requests/{id}/activities`, keeping `COMMENTED`
  actions; replies are nested under each comment's `comments`.
- Post: `POST .../pull-requests/{id}/comments` with `text`, an optional
  `anchor` for inline comments, and an optional `parent: {id}` for replies.
- Auth: an HTTP access token read from `$REVAI_BITBUCKET_TOKEN` or a file under
  `$XDG_CONFIG_HOME/revai/`, never from the data directory or a repository.
  Verify with a test post that a read-scoped token can comment.

### Posting

- The agent never posts. Drafts become `queued` only through a developer
  action, and `revai post` sends only queued messages.
- Neovim steps through queued messages in a float (post / edit / skip) before
  calling `revai post`.
- A failed post leaves the message `failed` with its error; nothing is marked
  posted without a `remote_id` from Bitbucket.

### Agent

- One `claude -p` session per review, its id and running cost kept in
  `review.json`. The first request builds `context.md`: PR mode (base...HEAD
  diff) or explore mode (the threads and the code they reference).
- Skills:
  - `revai-review`: review the change, creating threads with `--as agent`, and
    skip issues already raised in remote threads.
  - `revai-discuss`: reply to every thread waiting on the agent; on request,
    write a polished public draft for a thread.
- Queueing and status (pending, unread) stay in the Neovim client, keyed by
  thread id.

### Neovim client

- Signs and quickfix built from `revai list --json`, coloured by origin and
  marked by state (agent working, unread, waiting on you, queued, orphaned).
- The thread float shows the timeline (public messages and private messages
  styled apart) with a compose area for the next message.
- Keymaps keep the current `<leader>m` layout where it still applies.
- Lives in this repository under `nvim/` as a plugin, loaded by the user's
  config.

## Implementation steps

Each step ends with tests passing and the tool usable at that level.

1. **Scaffold.** Package layout, CLI entry point, test runner, CI-free
   `make test`.
2. **Store.** Data model, repository and review resolution, atomic thread I/O,
   `status`, `list`, `show`, `new`, `reply`, `amend`, `resolve`. Fixture tests
   for every command.
3. **Import.** `revai import` from existing `pr_review/*.md` files (dev, agent
   and `A:`/`D:`/`!` lines), so current reviews carry over.
4. **Neovim client.** Signs, thread float, quickfix and navigation on top of
   the CLI; retire `user/review.lua`.
5. **Agent.** Background queue and session handling against the CLI; the
   `revai-review` and `revai-discuss` skills; retire the `pr-*` skills.
6. **Local anchoring.** Deterministic re-anchoring in `revai sync` for local
   threads, with orphan marking.
7. **Bitbucket read.** PR discovery, activities fetch, remote threads in the
   store, sync on project open. Tests against recorded API responses.
8. **Bitbucket post.** Drafts, queueing, `revai post`, the Neovim confirmation
   flow, failure handling. Confirm token scope first.
9. **Housekeeping.** `revai gc`, branch-to-PR review renames, packaging for
   installation with `pipx`.

## Open questions

- Whether remote threads should ever be waiting on the agent automatically,
  or only when the developer asks.
- How resolved and outdated remote threads appear in signs and quickfix.
- Packaging alongside Hive and the Neovim config across workstations (tracked
  outside this project).
