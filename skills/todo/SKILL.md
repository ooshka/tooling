---
name: todo
description: Manage the user's personal global todo list, grouped into p1/p2/p3 priority with a hand-set order inside each group. Use when the user invokes /todo, or asks to add, complete, drop, reorder, reprioritize, snooze, annotate, or review their todo items or what they finished recently.
---

# Todo

A single global todo list, the same from every directory. Items sit in three
priority buckets: p1 (highest), p2, p3; inside a bucket the user sets the order by
hand. There are no due dates. All reads and writes go through the `todo` command
on PATH; never edit its data file directly. Run `todo help` for the full usage.

| `todo` subcommand | Purpose |
| --- | --- |
| `list [--limit N] [--all] [--area SLUG]` | Summary by bucket, p1 first. Default top 10; `--all` includes everything, snoozed items too. |
| `add TITLE [--priority p1\|p2\|p3] [--top] [--area SLUG] [--link URL]...` | New item, last in its bucket (`--top` for first). Priority defaults to p2. |
| `edit ID [--title T] [--priority P] [--area SLUG\|none] [--add-link URL]` | Change an item. A new priority puts it last in that bucket. |
| `move ID --top\|--bottom\|--to N\|--before ID\|--after ID [--priority P]` | Reorder. `--to N` is the 1-based position in the bucket; `--before/--after` joins the other item's bucket; `--priority` with `--top/--bottom/--to` moves into that bucket. |
| `note ID TEXT` | Attach a dated note, shown in the summary. |
| `snooze ID DATE\|none` | Hide from the summary until DATE. |
| `done ID` / `drop ID [--reason R]` | Archive as completed or abandoned. |
| `reopen ID` | Restore an archived item, last in its bucket. |
| `archive [--since DATE] [--status done\|dropped] [--area SLUG]` | Query archived items. |
| `show ID` | One item, active or archived. |
| `areas` | Area slugs from the org knowledge graph (`~/projects/org/graph/areas`). |

## Interpreting the request

- **No prompt:** run `todo list` and present the result.
- **"all" / "everything":** `list --all`. **Filter by area** ("show CI stuff"):
  `list --area <slug>`.
- **Add:** extract title, priority, area, and any links (URLs, ADO case numbers,
  PRs). Omit what the user did not give and the defaults apply; don't ask. "Urgent",
  "top of the list" or "next up" means `--top` (with `--priority p1` if implied).
- **Reorder:** "move 4 above 2" → `move 4 --before 2`; "make the
  nexus one first" → `move ID --top`; "3 to p3" → `edit 3 --priority p3`;
  "bump 5 to p1 and put it first" → `move 5 --priority p1 --top`. Map words
  to buckets: high/urgent → p1, medium/normal → p2, low/someday → p3.
- **Complete / drop / note / edit / snooze / reopen:** map to the command.
- **"What did I finish this week?"** and similar: `archive --since <date> --status done`.

Resolve natural-language dates (snooze, archive queries) yourself to `YYYY-MM-DD`
from today's date in context, and say which date you used.

### Identifying items

Items are referred to only by their permanent id, the number shown at the start of
each summary line; the summary has no separate rank.
- A bare number ("move 4 above 2", "3 to p3", "done 7") or `#7` is an id.
- A description ("the nexus one") is matched against titles; if more than one item
  could match, ask instead of guessing.
- Always state the id and title you acted on.

### Areas

Tag items with an area slug from the org knowledge graph when the work clearly
belongs to one; run `todo areas` to get the current slugs. Leave personal or
non-team items untagged. If the area is a guess, mention it so the user can correct
it.

## Presenting the summary

Show the command's output as a compact list keeping the bucket headings, ids, area, links and notes. Do not invent or reorder items; the command's order is
authoritative. After a change, a one-line confirmation is enough (for a move, show
the bucket's new order the command prints); don't reprint the whole list unless asked.
