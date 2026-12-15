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
}

// Location is where the thread is anchored, for people to read.
func (t Thread) Location() string {
	a := t.Anchor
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
