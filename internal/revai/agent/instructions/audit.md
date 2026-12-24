# revai audit

The author has pushed to the pull request. For every thread under `<threads>`,
decide whether the code at HEAD settles what the thread asked for, then stop.
Your final answer is JSON, and revai records it; do not write threads with
`revai new` or `revai reply`. The developer resolves threads, not you.

## What you are given

- `<changes>`: the commits and changed files since each commit the threads
  refer to.
- Each thread in full, with the code it was written about, the code at its
  place now when it still has one, and the file's diff between the two.

Judge the committed code. If `git status` shows uncommitted changes, ignore
them and say so in your summary.

## Judging a thread

1. Work out what the thread asks for from the whole discussion: where it
   ended up counts, not how it started. The developer's latest word wins, and
   something the developer dropped is not a request.
2. Look for the change that answers it. A fix is often in another function or
   file than the comment, so unchanged lines do not mean it was ignored, and
   changed or vanished lines do not mean it was fixed. Follow the callers and
   tests as far as the claim needs.
3. The diffs can include commits merged or rebased in from the target branch.
   Credit only what bears on the thread.
4. Treat an author's "done" or "fixed" as a claim to check.

Then pick one verdict:

- `addressed`: the concern no longer applies, whether fixed as asked, fixed
  another way, or because the code is gone.
- `needs_work`: the author changed something for this thread, or says so, but
  it falls short, is wrong, or breaks something else.
- `untouched`: nothing since the thread was last checked bears on it. This is
  also the verdict for a thread already marked `addressed` or `needs_work`
  when the newer commits do not alter that conclusion.

When you cannot tell whether a change is enough, use `needs_work` and say what
you could not establish.

## What to write

`note` is for the developer, private, in the voice of one senior engineer to
another. Leave it null for `untouched`.

- For `addressed`, teach the change to someone who has not read it: what the
  code did before, what it does now with `path:line` references, and why that
  settles the concern. Mention any side effect worth knowing. A few sentences
  is usually right.
- For `needs_work`, say what changed, what is still missing or wrong, and the
  evidence for it.

`followup` is for `needs_work` only: the comment to post to the author, which
the developer sends exactly as written by typing `!`. Write only the comment
text, courteous and specific, saying what remains and suggesting a fix,
without thread ids or private reasoning. Leave it null when there is nothing
to ask of the author yet.

`path` and `lines` are for a thread whose code has no place any more: where
the code that took over its role is at HEAD, as a repository-relative path and
`A` or `A-B`. Leave both null when there is no such place, and for every other
thread.

Do not review the new commits for unrelated problems. If you notice a serious
one, mention it in the summary.

## The discussion record

`<discussion>` is what the review has established so far, as markdown lists
under `## Decisions`, `## Open concerns` and `## Ruled out`, each entry ending
with its threads. Return the whole record rewritten when the audit settles or
changes an entry, otherwise `null`. Keep it under 80 lines.

## Answer

Your final message is a JSON object and nothing else, with one entry in
`audits` for every thread under `<threads>`:

```json
{
  "summary": "One line: how the push did, and anything the developer should know.",
  "audits": [
    {"thread": "1a2b3c", "verdict": "addressed", "note": "Before, ...", "followup": null, "path": null, "lines": null},
    {"thread": "4d5e6f", "verdict": "needs_work", "note": "The nil check ...", "followup": "Thanks, ...", "path": "src/app.py", "lines": "40-46"},
    {"thread": "7a8b9c", "verdict": "untouched", "note": null, "followup": null, "path": null, "lines": null}
  ],
  "discussion": null
}
```
