package agent

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/reanchor"
	"github.com/ooshka/tooling/internal/revai/store"
	"github.com/ooshka/tooling/internal/revai/threads"
)

// audit checks the threads on the PR against its latest commit.
var audit = kind{
	request:   Audit,
	threads:   toAudit,
	idle:      "no threads to audit",
	writeTask: writeAudit,
	answer:    &answer{schema: auditSchema, apply: applyAudit},
}

// AuditResult is an audit run's verdict on each thread.
type AuditResult struct {
	Addressed []string `json:"addressed,omitempty"`
	NeedsWork []string `json:"needs_work,omitempty"`
	Untouched []string `json:"untouched,omitempty"`
}

// toAudit re-places the local threads and returns the ones on the PR not yet
// checked against HEAD, and those held back from the audit. It refuses unless
// the PR's latest commit is checked out, since the agent judges the code it
// can read.
func toAudit(r store.Review) (ids, held []string, err error) {
	meta, err := r.Meta()
	if err != nil {
		return nil, nil, err
	}
	if meta.PR == nil || meta.PR.Head == "" {
		return nil, nil, Error{"the PR's latest commit is not known; run `revai sync` first"}
	}
	head := gitx.HeadSHA(r.RepoRoot)
	if head == nil || *head != meta.PR.Head {
		at := "no commit"
		if head != nil {
			at = fmt.Sprintf("%.10s", *head)
		}
		return nil, nil, Error{fmt.Sprintf("the checkout is at %s but the PR's latest commit was %.10s when last synced; "+
			"pull or push, run `revai sync`, then audit", at, meta.PR.Head)}
	}
	if _, err := reanchor.Local(r); err != nil {
		return nil, nil, err
	}
	all, err := r.Threads()
	if err != nil {
		return nil, nil, err
	}
	for _, t := range all {
		switch {
		case t.NeedsAudit(*head):
			ids = append(ids, t.ID)
		case t.AuditHeld(*head):
			held = append(held, t.ID)
		}
	}
	return ids, held, nil
}

// auditSchema is the JSON Schema of an audit run's final answer.
const auditSchema = `{"type":"object","additionalProperties":false,` +
	`"required":["summary","audits","discussion"],"properties":{` +
	`"summary":{"type":"string"},` +
	`"discussion":{"type":["string","null"]},` +
	`"audits":{"type":"array","items":{"type":"object","additionalProperties":false,` +
	`"required":["thread","verdict","note","followup","path","lines"],"properties":{` +
	`"thread":{"type":"string"},` +
	`"verdict":{"type":"string","enum":["addressed","needs_work","untouched"]},` +
	`"note":{"type":["string","null"]},"followup":{"type":["string","null"]},` +
	`"path":{"type":["string","null"]},"lines":{"type":["string","null"]}}}}}}`

const verdictUntouched = "untouched"

// ThreadAudit is the agent's verdict on one thread. Note is for the
// developer and Followup a comment ready for the author. Path and Lines say
// where the code of an orphaned thread went.
type ThreadAudit struct {
	Thread   string `json:"thread"`
	Verdict  string `json:"verdict"`
	Note     string `json:"note"`
	Followup string `json:"followup"`
	Path     string `json:"path"`
	Lines    string `json:"lines"`
}

// bodies are the messages the audit adds to its thread. The follow-up goes
// last because a bare `!` sends the last message.
func (a ThreadAudit) bodies() []string {
	var out []string
	if strings.TrimSpace(a.Note) != "" {
		out = append(out, a.Note)
	}
	if a.Verdict == model.VerdictNeedsWork && strings.TrimSpace(a.Followup) != "" {
		out = append(out, a.Followup)
	}
	return out
}

type auditAnswer struct {
	Summary    string        `json:"summary"`
	Discussion *string       `json:"discussion"`
	Audits     []ThreadAudit `json:"audits"`
}

// applyAudit records an audit run's verdicts on the threads it was given.
// A thread that was written to or resolved during the run, or whose verdict
// comes without an explanation, is left as it was and reported unanswered.
func applyAudit(r store.Review, in Input, out claudeOutput, res *Result) error {
	var ans auditAnswer
	if err := decode(out, &ans); err != nil {
		return err
	}
	res.Result = ans.Summary
	head := *in.Head
	for _, g := range in.Threads {
		i := slices.IndexFunc(ans.Audits, func(a ThreadAudit) bool { return a.Thread == g.ID })
		if i < 0 {
			res.Unanswered = append(res.Unanswered, g.ID)
			continue
		}
		a, done := ans.Audits[i], false
		_, err := r.Update(g.ID, func(t *model.Thread) error {
			if t.NeedsAudit(head) && lastID(*t) == lastID(g) {
				done = record(r, t, a, head)
			}
			return nil
		})
		if err != nil {
			return err
		}
		switch {
		case !done:
			res.Unanswered = append(res.Unanswered, g.ID)
		case a.Verdict == model.VerdictAddressed:
			res.Addressed = append(res.Addressed, g.ID)
		case a.Verdict == model.VerdictNeedsWork:
			res.NeedsWork = append(res.NeedsWork, g.ID)
		default:
			res.Untouched = append(res.Untouched, g.ID)
		}
	}
	return saveDiscussion(r, ans.Discussion, res)
}

func lastID(t model.Thread) string {
	if n := len(t.Messages); n > 0 {
		return t.Messages[n-1].ID
	}
	return ""
}

// record applies one verdict to t and reports whether it could. An untouched
// thread keeps its earlier verdict.
func record(r store.Review, t *model.Thread, a ThreadAudit, head string) bool {
	next := model.Audit{SHA: head}
	switch a.Verdict {
	case verdictUntouched:
		if t.Audit != nil {
			next.Verdict, next.Message = t.Audit.Verdict, t.Audit.Message
		}
	case model.VerdictAddressed, model.VerdictNeedsWork:
		var added []model.Message
		for _, body := range a.bodies() {
			m, err := model.MakeMessage("agent", body, nil)
			if err != nil {
				return false
			}
			added = append(added, m)
		}
		if len(added) == 0 {
			return false
		}
		t.Messages = append(t.Messages, added...)
		next.Verdict, next.Message = a.Verdict, lastID(*t)
	default:
		return false
	}
	t.Audit = &next
	if t.Status == "orphaned" && a.Path != "" && a.Lines != "" {
		// A location that does not exist leaves the thread orphaned.
		if anchor, err := threads.NewAnchor(r, r.RepoRoot, a.Path, "new", a.Lines); err == nil {
			t.MoveTo(anchor)
			t.Status = "open"
		}
	}
	return true
}

// Limits on what the prompt quotes from git; the agent reads the rest itself.
const (
	maxDiffLines   = 250
	maxChangeLines = 60
)

// writeAudit writes the threads to audit, each with the code it was written
// about, the code there now and the file's diff between them, after an
// overview of the commits since each point the threads refer to.
func writeAudit(b *strings.Builder, in Input) {
	b.WriteString("\n<changes>\n")
	var shas []string
	for _, t := range in.Threads {
		for _, sha := range []string{baselineSHA(t), auditSHA(t)} {
			if sha != "" && !slices.Contains(shas, sha) {
				shas = append(shas, sha)
			}
		}
	}
	for _, sha := range shas {
		fmt.Fprintf(b, "\n## %.10s to HEAD\n", sha)
		log, err := gitx.Git(in.Repo, "log", "--oneline", sha+"..HEAD", "--")
		if err != nil {
			b.WriteString("\nThis commit is not in the local repository.\n")
			continue
		}
		stat, err := gitx.Git(in.Repo, "diff", "--stat", sha, "HEAD", "--")
		if err != nil {
			stat = err.Error()
		}
		fmt.Fprintf(b, "\n```\n%s\n%s```\n", head(log, maxChangeLines), head(stat, maxChangeLines))
	}
	b.WriteString("</changes>\n\n<threads>\n")
	diffs := map[string]string{} // git arguments -> thread that shows the diff
	for _, t := range in.Threads {
		writeAudited(b, t, in.Repo, diffs)
	}
	fmt.Fprintf(b, "</threads>\n\nAudit every thread above against HEAD (%s).\n", *in.Head)
}

func writeAudited(b *strings.Builder, t model.Thread, repo string, diffs map[string]string) {
	fmt.Fprintf(b, "\n## Thread %s · %s · %s\n", t.ID, t.Origin, t.Location())
	if v := t.Audit; v != nil {
		verdict := v.Verdict
		if verdict == "" {
			verdict = "no verdict"
		}
		fmt.Fprintf(b, "\nLast checked against %.10s: %s.\n", v.SHA, verdict)
	}
	base := t.Baseline
	if base == nil {
		base = t.Anchor
	}
	if base != nil {
		sha := baselineSHA(t)
		fmt.Fprintf(b, "\nWritten about %s", base)
		if sha != "" {
			fmt.Fprintf(b, " at %.10s", sha)
		}
		b.WriteString(":\n")
		if code := baselineCode(base, repo); code != "" {
			b.WriteString("\n```\n" + code + "```\n")
		}
		writeNow(b, t, repo)
		if sha != "" {
			writeDiff(b, t, base.Path, sha, repo, diffs)
		}
	}
	writeMessages(b, t)
}

// writeNow writes the code at the thread's anchor when the anchor still
// points at it.
func writeNow(b *strings.Builder, t model.Thread, repo string) {
	switch {
	case t.Status == "orphaned" || (t.Remote != nil && t.Origin == "remote" && t.Remote.Outdated):
		b.WriteString("\nNow: those lines are gone or rewritten; the thread has no place in the current code.\n")
	case t.Anchor.Side == "new":
		if code := excerpt(t.Anchor, repo); code != "" {
			fmt.Fprintf(b, "\nNow, %s:\n\n```\n%s```\n", t.Anchor, code)
		}
	}
}

func writeDiff(b *strings.Builder, t model.Thread, from, sha, repo string, diffs map[string]string) {
	args := []string{"diff", "-M", sha, "HEAD", "--", from}
	if t.Anchor != nil && t.Anchor.Path != from {
		args = append(args, t.Anchor.Path)
	}
	key := strings.Join(args, " ")
	if id, ok := diffs[key]; ok {
		fmt.Fprintf(b, "\nThe file's diff since is under thread %s.\n", id)
		return
	}
	diff, err := gitx.Git(repo, args...)
	switch {
	case err != nil:
	case diff == "":
		b.WriteString("\nThe file has not changed since.\n")
	default:
		diffs[key] = t.ID
		fmt.Fprintf(b, "\nThe file's diff since:\n\n```diff\n%s```\n", head(diff, maxDiffLines))
	}
}

func baselineSHA(t model.Thread) string {
	a := t.Baseline
	if a == nil {
		a = t.Anchor
	}
	if a == nil || a.SHA == nil {
		return ""
	}
	return *a.SHA
}

func auditSHA(t model.Thread) string {
	if t.Audit == nil {
		return ""
	}
	return t.Audit.SHA
}

// baselineCode is the anchored text as it was, from the stored snippet or
// else from the anchor's commit.
func baselineCode(a *model.Anchor, repo string) string {
	if a.Snippet != nil {
		return strings.TrimRight(*a.Snippet, "\n") + "\n"
	}
	if a.SHA == nil {
		return ""
	}
	text, err := gitx.Git(repo, "show", *a.SHA+":"+a.Path)
	if err != nil {
		return ""
	}
	return numbered(text, a)
}

// head is the first n lines of text, saying how many more there are.
func head(text string, n int) string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= n {
		return text + "\n"
	}
	return fmt.Sprintf("%s\n... %d more lines; read them with git\n", strings.Join(lines[:n], "\n"), len(lines)-n)
}
