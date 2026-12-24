package agent

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ooshka/tooling/internal/revai/model"
)

// instructions holds the agent's instructions for each request, given to it
// inline with the request.
//
//go:embed instructions/*.md
var instructions embed.FS

func instruction(name string) string {
	data, err := instructions.ReadFile("instructions/" + name + ".md")
	if err != nil {
		panic("no instructions for " + name)
	}
	return string(data)
}

const preamble = `You are the review agent for this repository, running headless for a
developer who reviews code in Neovim. Nobody can answer questions mid-run, so
make reasonable choices and mention them in your summary.

All review data lives in the revai store and is reached only through the
revai CLI (run ` + "`revai --help`" + `). You cannot edit files. Messages from
remote:<user> authors are the public Bitbucket conversation; everything else
is private between you and the developer.

Each run starts with no memory of earlier runs. What carries over is below:
the brief of the change and the discussion record, which you keep up to date.
`

const prBrief = `The brief is missing or was written for an older HEAD. Before anything
else, write it: read ` + "`git diff %[1]s...HEAD`" + ` and enough surrounding code to
understand the change, then save the brief with ` + "`revai context --set`" + ` (body
on stdin): base and head sha, the purpose of the change, each touched file
with one line on what changed, and the areas of risk. Keep it under 60 lines,
hard-wrapped at 80.
`

const exploreBrief = `The brief is missing or was written for an older HEAD. There is no change
under review: HEAD has no commits beyond %[1]s, so the developer's threads are
questions asked while learning this project. Before anything else, write an
orientation brief: read the threads and the code they point at, then save it
with ` + "`revai context --set`" + ` (body on stdin): what the project does, the main
modules involved and how they fit together, and recurring themes in the
questions. Start it with ` + "`Mode: explore`" + `, keep it under 60 lines,
hard-wrapped at 80.
`

// Input is everything a run's prompt is built from.
type Input struct {
	Request    Request
	Mode, Base string
	Repo       string
	Head       *string
	Brief      string
	// Focus is the developer's direction for the review, if any.
	Focus string
	// BriefStale: the brief is missing or predates HEAD, so the agent
	// rewrites it first.
	BriefStale bool
	Discussion string
	// Threads are the threads a reply run answers or an audit run checks.
	Threads []model.Thread
}

// Prompt is the whole prompt of one run. The parts that change least come
// first, so consecutive runs share a cacheable prefix.
func Prompt(in Input) string {
	var b strings.Builder
	b.WriteString(preamble)
	b.WriteString("\n<instructions>\n" + instruction(string(in.Request)) + "</instructions>\n")

	if in.BriefStale {
		brief := prBrief
		if in.Mode == "explore" {
			brief = exploreBrief
		}
		b.WriteString("\n" + fmt.Sprintf(brief, in.Base))
	} else {
		b.WriteString("\n<brief>\n" + strings.TrimRight(in.Brief, "\n") + "\n</brief>\n")
	}

	if focus := strings.TrimSpace(in.Focus); focus != "" {
		b.WriteString("\n<focus>\n" + focus + "\n</focus>\n")
	}

	discussion := strings.TrimRight(in.Discussion, "\n")
	if discussion == "" {
		discussion = "(empty: nothing recorded yet)"
	}
	b.WriteString("\n<discussion>\n" + discussion + "\n</discussion>\n")

	if in.Request == Review {
		b.WriteString("\nReview the change.\n")
		return b.String()
	}
	if in.Request == Audit {
		writeAudit(&b, in)
		return b.String()
	}
	b.WriteString("\n<threads>\n")
	for _, t := range in.Threads {
		b.WriteString(renderThread(t, in.Repo))
	}
	b.WriteString("</threads>\n\nAnswer every thread above.\n")
	return b.String()
}

func renderThread(t model.Thread, repo string) string {
	var b strings.Builder
	where := "general comment on the change"
	if a := t.Anchor; a != nil {
		where = fmt.Sprintf("%s:%d-%d (%s side)", a.Path, a.Start, a.End, a.Side)
	}
	if t.From != "" {
		where += " · split from " + t.From
	}
	fmt.Fprintf(&b, "\n## Thread %s · %s · %s\n", t.ID, t.Origin, where)
	if code := excerpt(t.Anchor, repo); code != "" {
		b.WriteString("\n```\n" + code + "```\n")
	}
	writeMessages(&b, t)
	return b.String()
}

func writeMessages(b *strings.Builder, t model.Thread) {
	for _, m := range t.Messages {
		kind := m.Kind
		if m.Send != nil {
			kind = "send, " + m.Send.State
		}
		fmt.Fprintf(b, "\n**%s** (%s):\n%s\n", m.Author, kind, strings.TrimRight(m.Body, "\n"))
	}
}

// excerptMargin is how many lines around an anchor the agent sees inline.
const excerptMargin = 8

// excerpt is the anchored lines with some context, numbered, from the working
// tree. Anchors on removed code fall back to their stored snippet.
func excerpt(a *model.Anchor, repo string) string {
	if a == nil {
		return ""
	}
	if a.Side != "new" {
		if a.Snippet != nil {
			return strings.TrimRight(*a.Snippet, "\n") + "\n"
		}
		return ""
	}
	data, err := os.ReadFile(filepath.Join(repo, a.Path))
	if err != nil {
		return ""
	}
	return numbered(string(data), a)
}

// numbered is the lines of a in text with some context, marked and numbered.
func numbered(text string, a *model.Anchor) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	from, to := max(a.Start-excerptMargin, 1), min(a.End+excerptMargin, len(lines))
	var b strings.Builder
	for i := from; i <= to; i++ {
		mark := " "
		if i >= a.Start && i <= a.End {
			mark = ">"
		}
		fmt.Fprintf(&b, "%s%5d  %s\n", mark, i, lines[i-1])
	}
	return b.String()
}

// answerSchema is the JSON Schema a request's final answer is held to, or ""
// when its answer is free text.
func answerSchema(req Request) string {
	switch req {
	case Reply:
		return AnswerSchema
	case Audit:
		return AuditSchema
	}
	return ""
}

// AnswerSchema is the JSON Schema of a reply run's final answer.
const AnswerSchema = `{"type":"object","additionalProperties":false,` +
	`"required":["summary","new_threads","replies","discussion"],"properties":{` +
	`"summary":{"type":"string"},` +
	`"discussion":{"type":["string","null"]},` +
	`"new_threads":{"type":"array","items":{"type":"object","additionalProperties":false,` +
	`"required":["from","path","lines","body"],"properties":{"from":{"type":"string"},` +
	`"path":{"type":["string","null"]},"lines":{"type":["string","null"]},"body":{"type":"string"}}}},` +
	`"replies":{"type":"array","items":{"type":"object","additionalProperties":false,` +
	`"required":["thread","body"],"properties":{"thread":{"type":"string"},"body":{"type":"string"}}}}}}`

// NewThread is a thread the developer asked, in thread From, to have opened.
// Without a Path it is a general comment on the change.
type NewThread struct {
	From  string `json:"from"`
	Path  string `json:"path"`
	Lines string `json:"lines"`
	Body  string `json:"body"`
}

// Answer is a reply run's final answer. Replies to one thread are added in
// order. A nil Discussion leaves the record as it is.
type Answer struct {
	Summary    string      `json:"summary"`
	Discussion *string     `json:"discussion"`
	NewThreads []NewThread `json:"new_threads"`
	Replies    []struct {
		Thread string `json:"thread"`
		Body   string `json:"body"`
	} `json:"replies"`
}
