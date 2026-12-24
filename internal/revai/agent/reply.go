package agent

import (
	"fmt"
	"strings"

	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/store"
	"github.com/ooshka/tooling/internal/revai/threads"
)

// reply answers every thread waiting on the agent.
var reply = kind{
	request:   Reply,
	threads:   waitingOnAgent,
	idle:      "no threads are waiting on the agent",
	writeTask: writeReply,
	answer:    &answer{schema: replySchema, apply: applyReply},
}

// ReplyResult is what a reply run did.
type ReplyResult struct {
	// Replied lists the threads the run answered.
	Replied []string `json:"replied,omitempty"`
	// Opened lists the threads split out of the ones it answered.
	Opened []string `json:"opened,omitempty"`
}

// waitingOnAgent selects every thread that waits on the agent.
func waitingOnAgent(r store.Review) (ids, held []string, err error) {
	threads, err := r.Threads()
	if err != nil {
		return nil, nil, err
	}
	for _, t := range threads {
		if t.WaitingOn() == "agent" {
			ids = append(ids, t.ID)
		}
	}
	return ids, nil, nil
}

// writeReply writes the threads to answer.
func writeReply(b *strings.Builder, in Input) {
	b.WriteString("\n<threads>\n")
	for _, t := range in.Threads {
		b.WriteString(renderThread(t, in.Repo))
	}
	b.WriteString("</threads>\n\nAnswer every thread above.\n")
}

// replySchema is the JSON Schema of a reply run's final answer.
const replySchema = `{"type":"object","additionalProperties":false,` +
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

// split opens the new threads asked for in thread id and returns the note
// that lists them there. A thread that cannot be opened has its text kept in
// the note.
func split(r store.Review, id string, asked []NewThread, res *Result) (string, error) {
	var opened, failed []string
	for _, n := range asked {
		t, err := newThread(r, n)
		if err != nil {
			where := "as a general comment"
			if n.Path != "" {
				where = "at " + n.Path + ":" + n.Lines
			}
			failed = append(failed, fmt.Sprintf("Could not open a thread %s (%v). Its text:\n\n%s", where, err, n.Body))
			continue
		}
		if t, err = threads.Open(r, t); err != nil {
			return "", err
		}
		res.Opened = append(res.Opened, t.ID)
		opened = append(opened, fmt.Sprintf("- %s · %s", t.ID, t.Location()))
	}
	var parts []string
	if len(opened) > 0 {
		parts = append(parts, "Opened from this thread:\n\n"+strings.Join(opened, "\n"))
	}
	return strings.Join(append(parts, failed...), "\n\n"), nil
}

func newThread(r store.Review, n NewThread) (model.Thread, error) {
	t := model.Thread{Origin: "agent", From: n.From}
	m, err := model.MakeMessage("agent", n.Body, nil)
	if err != nil {
		return t, err
	}
	t.Messages = []model.Message{m}
	if n.Path != "" {
		t.Anchor, err = threads.NewAnchor(r, r.RepoRoot, n.Path, "new", n.Lines)
	}
	return t, err
}

// applyReply records a reply run's answer, for threads the run was given and
// that still wait on the agent: the threads split out of each, then the
// replies, then the discussion record. The note listing a thread's splits
// goes before its replies because a bare `!` sends the last message.
func applyReply(r store.Review, in Input, out claudeOutput, res *Result) error {
	var ans Answer
	if err := decode(out, &ans); err != nil {
		return err
	}
	res.Result = ans.Summary
	var ids []string
	given := map[string]bool{}
	for _, t := range in.Threads {
		ids = append(ids, t.ID)
		given[t.ID] = true
	}
	replied := map[string]bool{}
	for _, id := range ids {
		var asked []NewThread
		for _, n := range ans.NewThreads {
			if n.From == id {
				asked = append(asked, n)
			}
		}
		if len(asked) == 0 {
			continue
		}
		_, err := r.Update(id, func(t *model.Thread) error {
			if t.WaitingOn() != "agent" {
				return nil
			}
			note, err := split(r, id, asked, res)
			if err != nil {
				return err
			}
			m, err := model.MakeMessage("agent", note, nil)
			if err != nil {
				return err
			}
			t.Messages = append(t.Messages, m)
			replied[id] = true
			res.Replied = append(res.Replied, id)
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, rep := range ans.Replies {
		if !given[rep.Thread] {
			continue
		}
		_, err := r.Update(rep.Thread, func(t *model.Thread) error {
			if t.WaitingOn() != "agent" && !replied[t.ID] {
				return nil
			}
			m, err := model.MakeMessage("agent", rep.Body, nil)
			if err != nil {
				return nil
			}
			t.Messages = append(t.Messages, m)
			if !replied[t.ID] {
				replied[t.ID] = true
				res.Replied = append(res.Replied, t.ID)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, id := range ids {
		if !replied[id] {
			res.Unanswered = append(res.Unanswered, id)
		}
	}
	return saveDiscussion(r, ans.Discussion, res)
}
