// Package model holds review threads, their messages and the rules that
// derive state from them.
package model

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	Origins      = []string{"dev", "agent", "remote"}
	LocalAuthors = []string{"dev", "agent"}
)

type Anchor struct {
	Path    string  `json:"path"`
	Side    string  `json:"side"`
	Start   int     `json:"start"`
	End     int     `json:"end"`
	Snippet *string `json:"snippet"`
	SHA     *string `json:"sha"`
}

// Remote links a thread to its Bitbucket comment thread.
type Remote struct {
	CommentID int    `json:"comment_id"`
	Version   int    `json:"version"`
	State     string `json:"state"` // open | resolved
	// Outdated: Bitbucket no longer places the comment on the current diff.
	Outdated bool `json:"outdated,omitempty"`
}

type Send struct {
	State    string  `json:"state"`
	RemoteID *int    `json:"remote_id"`
	Error    *string `json:"error"`
	// Unconfirmed: a request to post it was made and its outcome is not
	// known, so the comment may already be on the PR.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
}

type Message struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Kind      string `json:"kind"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	Send      *Send  `json:"send"`
	// Mine marks a remote message the developer wrote on Bitbucket.
	Mine bool `json:"mine,omitempty"`
}

func (m Message) IsRemote() bool { return strings.HasPrefix(m.Author, "remote:") }

// Unposted reports whether m is a send that is not on the PR.
func (m Message) Unposted() bool {
	return m.Send != nil && (m.Send.State == "queued" || m.Send.State == "failed")
}

type Thread struct {
	ID       string    `json:"id"`
	Origin   string    `json:"origin"`
	Anchor   *Anchor   `json:"anchor"`
	Status   string    `json:"status"`
	Remote   *Remote   `json:"remote"`
	Messages []Message `json:"messages"`
	// ReadThrough is the id of the last message the developer has seen.
	ReadThrough string `json:"read_through,omitempty"`
	// From is the thread the developer asked to split this one out of.
	From string `json:"from,omitempty"`
	// Baseline is the code the thread is about, as it was when the thread
	// was written or put on the PR. Anchor is where that code is now.
	Baseline *Anchor `json:"baseline,omitempty"`
	Audit    *Audit  `json:"audit,omitempty"`
}

// Audit records the last check of a thread against the PR's code.
type Audit struct {
	// SHA is the commit the thread was checked against. A thread put on the
	// PR counts as checked against the commit it was posted to.
	SHA string `json:"sha"`
	// Verdict is what the agent last concluded, in Message; both are empty
	// when it has had nothing to say.
	Verdict string `json:"verdict,omitempty"`
	Message string `json:"message,omitempty"`
}

// Verdicts of an audit that the developer has to act on.
const (
	VerdictAddressed = "addressed"  // the change settles the thread
	VerdictNeedsWork = "needs_work" // the change was made for the thread but falls short
)

var Verdicts = []string{VerdictAddressed, VerdictNeedsWork}

// Verdict is the audit's conclusion while it stands: the thread is not
// resolved and nobody has written since.
func (t Thread) Verdict() string {
	if t.Audit == nil || t.Audit.Verdict == "" || t.Status == "resolved" || len(t.Messages) == 0 ||
		t.Messages[len(t.Messages)-1].ID != t.Audit.Message {
		return ""
	}
	return t.Audit.Verdict
}

// NeedsAudit reports whether the thread is on the PR and has not been checked
// against head. A thread waiting on the agent or with unposted sends does
// not: another message would take the place of the developer's last word.
func (t Thread) NeedsAudit(head string) bool {
	return t.unaudited(head) && t.WaitingOn() != "agent" && !t.Unposted()
}

// AuditHeld reports whether head may bear on a thread that NeedsAudit leaves
// to the developer, including a send written for older code and never posted.
func (t Thread) AuditHeld(head string) bool {
	if t.Remote == nil {
		b := t.Baseline
		return t.Status != "resolved" && t.Unposted() && b != nil && b.SHA != nil && *b.SHA != head
	}
	return t.unaudited(head) && !t.NeedsAudit(head)
}

func (t Thread) unaudited(head string) bool {
	return t.Remote != nil && t.Status != "resolved" && (t.Audit == nil || t.Audit.SHA != head)
}

// Unposted reports whether the thread has sends that are not on the PR.
func (t Thread) Unposted() bool { return t.Sends("queued")+t.Sends("failed") > 0 }

// MoveTo changes where the thread's code is now, keeping the first anchor it
// moves from as the baseline.
func (t *Thread) MoveTo(a *Anchor) {
	if t.Baseline == nil && t.Anchor != nil {
		b := *t.Anchor
		t.Baseline = &b
	}
	t.Anchor = a
}

// Location is where the thread is anchored, for people to read.
func (t Thread) Location() string { return t.Anchor.String() }

func (a *Anchor) String() string {
	if a == nil {
		return "(general)"
	}
	loc := fmt.Sprintf("%s:%d", a.Path, a.Start)
	if a.End != a.Start {
		loc += fmt.Sprintf("-%d", a.End)
	}
	if a.Side == "old" {
		loc += " (old)"
	}
	return loc
}

// Unread reports whether anyone but the developer wrote after the last
// message the developer has seen.
func (t Thread) Unread() bool {
	start := 0
	for i, m := range t.Messages {
		if m.ID == t.ReadThrough {
			start = i + 1
		}
	}
	for _, m := range t.Messages[start:] {
		if m.Author != "dev" && !m.Mine {
			return true
		}
	}
	return false
}

// MarkRead records every message as seen by the developer.
func (t *Thread) MarkRead() {
	if n := len(t.Messages); n > 0 {
		t.ReadThrough = t.Messages[n-1].ID
	}
}

// Unqueue takes back the thread's latest unposted send. A copy of the message
// before it is removed; a send with text of its own stays as a private comment,
// so the text is not lost. It returns the message and whether it stayed.
func (t *Thread) Unqueue() (Message, bool, error) {
	i := len(t.Messages) - 1
	for i >= 0 && !t.Messages[i].Unposted() {
		i--
	}
	if i < 0 {
		return Message{}, false, errors.New("no unposted send in thread " + t.ID)
	}
	m := t.Messages[i]
	if m.Send.Unconfirmed {
		return Message{}, false, errors.New("the send may already be on the PR; `revai post` finds out")
	}
	if i == 0 || t.Messages[i-1].Body != m.Body {
		m.Kind, m.Send = "comment", nil
		t.Messages[i] = m
		return m, true, nil
	}
	t.Messages = append(t.Messages[:i], t.Messages[i+1:]...)
	if t.ReadThrough == m.ID {
		t.ReadThrough = t.Messages[i-1].ID
	}
	return m, false, nil
}

// WaitingOn reports who is expected to write next: "agent", "dev" or "".
// A developer comment waits on the agent, an agent or remote message waits on
// the developer, and a send or the developer's own remote message waits on
// nobody.
func (t Thread) WaitingOn() string {
	if t.Status == "resolved" || len(t.Messages) == 0 {
		return ""
	}
	last := t.Messages[len(t.Messages)-1]
	switch {
	case last.Kind == "send" || last.Mine:
		return ""
	case last.Author == "dev":
		return "agent"
	default:
		return "dev"
	}
}

// Stages of a thread, by who has to act on it.
const (
	StageDev   = "dev"   // the developer: to answer, or a send failed to post
	StageAgent = "agent" // the agent: a developer comment to answer
	StageReady = "ready" // nobody until `revai post`: it has queued sends
	StageDone  = "done"  // nobody: resolved, or the developer's word is on the PR
)

var Stages = []string{StageDev, StageAgent, StageReady, StageDone}

// Stage is where the thread stands. The latest message decides, so a thread
// with a queued send that is discussed further is not ready. pending: the
// active agent run will answer it.
func (t Thread) Stage(pending bool) string {
	switch w := t.WaitingOn(); {
	case pending:
		return StageAgent
	case t.Sends("failed") > 0:
		return StageDev
	case w != "":
		return w
	case t.Sends("queued") > 0:
		return StageReady
	}
	return StageDone
}

// Sends counts the thread's sends in the given state.
func (t Thread) Sends(state string) int {
	n := 0
	for _, m := range t.Messages {
		if m.Send != nil && m.Send.State == state {
			n++
		}
	}
	return n
}

func NewID(nbytes int) string {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func Now() string {
	return time.Now().UTC().Format(time.RFC3339)
}

var ErrBody = errors.New("invalid message")

type BodyError struct{ Msg string }

func (e BodyError) Error() string { return e.Msg }

// MakeMessage builds a message from typed text, turning `!` and `! <text>`
// into sends. A bare `!` sends the body of the message immediately before it.
func MakeMessage(author, text string, previous *Message) (Message, error) {
	stripped := strings.TrimSpace(text)
	if stripped == "" {
		return Message{}, BodyError{"empty message"}
	}
	if stripped == "!" || strings.HasPrefix(stripped, "! ") {
		if author != "dev" {
			return Message{}, BodyError{"only the developer can create sends"}
		}
		var body string
		if stripped == "!" {
			if previous == nil {
				return Message{}, BodyError{"a bare ! needs a message before it"}
			}
			body = previous.Body
		} else {
			body = strings.TrimSpace(stripped[2:])
		}
		return Message{ID: NewID(4), Author: author, Kind: "send", Body: body, CreatedAt: Now(),
			Send: &Send{State: "queued"}}, nil
	}
	return Message{ID: NewID(4), Author: author, Kind: "comment",
		Body: strings.TrimRight(text, "\n"), CreatedAt: Now()}, nil
}
