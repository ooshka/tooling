// Package post publishes the review's sends as comments on its Bitbucket pull
// request and links their threads to them.
package post

import (
	"fmt"
	"strings"
	"time"

	"github.com/ooshka/tooling/internal/revai/bitbucket"
	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/store"
)

type Error struct{ Msg string }

func (e Error) Error() string { return e.Msg }

func errorf(format string, a ...any) error { return Error{fmt.Sprintf(format, a...)} }

// Result is what happened, or would happen, to one send.
type Result struct {
	Thread   string `json:"thread"`
	Message  string `json:"message"`
	Action   string `json:"action"` // reply | inline | general
	State    string `json:"state"`  // posted | failed | planned
	RemoteID *int   `json:"remote_id,omitempty"`
	Error    string `json:"error,omitempty"`
}

// Poster posts sends to one open pull request.
type Poster struct {
	client        bitbucket.Client
	project, repo string
	pr            *bitbucket.PR
	root          string
}

// New reads the current state of the review's pull request, for posting to it
// through client. With open set, one that is no longer open is refused.
func New(r store.Review, pr store.PR, client bitbucket.Client, project, repo string, open bool) (*Poster, error) {
	client.User = new(string)
	current, err := client.PR(project, repo, pr.ID)
	if err != nil {
		return nil, err
	}
	if open && current.State != "OPEN" {
		return nil, errorf("PR %d is %s", current.ID, strings.ToLower(current.State))
	}
	return &Poster{client: client, project: project, repo: repo, pr: current, root: r.RepoRoot}, nil
}

// PR is the id of the pull request posted to.
func (p *Poster) PR() int { return p.pr.ID }

// Thread publishes a thread's queued and failed sends in order: a send on
// a thread linked to a remote comment becomes a reply, the first send of any
// other thread starts a new comment, inline when the thread has an anchor. A
// failed send stops the rest of the thread so replies keep their order. The
// thread is saved around every request, so an interrupted run leaves its send
// unconfirmed rather than looking as if it was never tried.
func (p *Poster) Thread(r store.Review, id string) ([]Result, error) {
	var results []Result
	_, err := r.Update(id, func(t *model.Thread) error {
		results = nil
		for i := range t.Messages {
			m := &t.Messages[i]
			if !m.Unposted() {
				continue
			}
			res := Result{Thread: t.ID, Message: m.ID, Action: action(*t, t.Remote != nil)}
			posted, found, err := p.send(r, t, m)
			if err != nil {
				msg := err.Error()
				m.Send.State, m.Send.Error = "failed", &msg
				res.State, res.Error = "failed", msg
				results = append(results, res)
				return nil
			}
			m.Send.State, m.Send.RemoteID, m.Send.Error, m.Send.Unconfirmed = "posted", &posted.ID, nil, false
			if t.Remote == nil {
				t.Remote = &model.Remote{CommentID: posted.ID, Version: posted.Version, State: "open"}
				// A comment found on the PR was made for an unknown commit,
				// so its thread stays unaudited.
				if !found {
					t.Audit = &model.Audit{SHA: p.pr.FromRef.LatestCommit}
				}
				if t.Anchor != nil && (!found || t.Baseline == nil) {
					b := *t.Anchor
					t.Baseline = &b
				}
			}
			res.State, res.RemoteID = "posted", &posted.ID
			results = append(results, res)
			if err := r.Save(*t); err != nil {
				return err
			}
		}
		return nil
	})
	return results, err
}

// Plan lists what Thread would post for t.
func Plan(t model.Thread) []Result {
	var results []Result
	linked := t.Remote != nil
	for _, m := range t.Messages {
		if m.Unposted() {
			results = append(results, Result{Thread: t.ID, Message: m.ID, Action: action(t, linked), State: "planned"})
			linked = true
		}
	}
	return results
}

// Settle reports how posting send msgID of a thread went, given the error of
// the attempt, if any. A send the attempt did not reach because of err is kept
// as failed with the reason, for `revai post` to retry.
func Settle(r store.Review, threadID, msgID string, err error) (model.Message, error) {
	t, terr := r.Update(threadID, func(t *model.Thread) error {
		for i := range t.Messages {
			m := &t.Messages[i]
			if m.ID == msgID && err != nil && m.Send.State == "queued" {
				msg := err.Error()
				m.Send.State, m.Send.Error = "failed", &msg
			}
		}
		return nil
	})
	if terr != nil {
		return model.Message{}, terr
	}
	for _, m := range t.Messages {
		if m.ID != msgID {
			continue
		}
		switch m.Send.State {
		case "posted":
			return m, nil
		case "failed":
			return m, errorf("not posted: %s; `revai post` retries", *m.Send.Error)
		}
		return m, errorf("not posted: an earlier send in this thread failed; `revai post` retries")
	}
	return model.Message{}, errorf("message %s not found", msgID)
}

func action(t model.Thread, linked bool) string {
	switch {
	case linked:
		return "reply"
	case t.Anchor != nil:
		return "inline"
	}
	return "general"
}

// send puts m, a send of t, on the pull request. found is true when an
// earlier request turns out to have put it there already.
func (p *Poster) send(r store.Review, t *model.Thread, m *model.Message) (c *bitbucket.Comment, found bool, err error) {
	if m.Send.Unconfirmed {
		if c, err = p.findPosted(r, *t, *m); err != nil || c != nil {
			return c, c != nil, err
		}
	}
	nc := bitbucket.NewComment{Text: m.Body}
	switch {
	case t.Remote != nil:
		nc.Parent = &bitbucket.ParentRef{ID: t.Remote.CommentID}
	case t.Status == "orphaned":
		return nil, false, errorf("the thread's lines are gone; re-anchor it before posting")
	case t.Anchor != nil:
		if nc.Anchor, err = p.inlineAnchor(*t.Anchor); err != nil {
			return nil, false, err
		}
	}
	m.Send.Unconfirmed = true
	if err := r.Save(*t); err != nil {
		return nil, false, err
	}
	c, err = p.client.PostComment(p.project, p.repo, p.pr.ID, nc)
	if bitbucket.Refused(err) {
		m.Send.Unconfirmed = false
	}
	return c, false, err
}

// clockSkew is how far Bitbucket's clock may be behind the local one.
const clockSkew = time.Minute

// findPosted looks on the pull request for the comment an unconfirmed send
// may have made: the developer's own, with the send's text, in the same
// place, no older than the send and not the copy of another one. It is nil
// when there is none.
func (p *Poster) findPosted(r store.Review, t model.Thread, m model.Message) (*bitbucket.Comment, error) {
	written, err := time.Parse(time.RFC3339, m.CreatedAt)
	if err != nil {
		return nil, err
	}
	threads, err := r.Threads()
	if err != nil {
		return nil, err
	}
	taken := map[int]bool{}
	for _, other := range append(threads, t) {
		for _, om := range other.Messages {
			if om.Send != nil && om.Send.RemoteID != nil {
				taken[*om.Send.RemoteID] = true
			}
		}
	}
	roots, err := p.client.Threads(p.project, p.repo, p.pr.ID)
	if err != nil {
		return nil, err
	}
	matches := func(c bitbucket.Comment) bool {
		return !taken[c.ID] && c.Author.Name == *p.client.User && sameText(c.Text, m.Body) &&
			!time.UnixMilli(c.CreatedDate).Before(written.Add(-clockSkew))
	}
	if t.Remote == nil {
		for i, c := range roots {
			samePlace := (t.Anchor == nil && c.Anchor == nil) ||
				(t.Anchor != nil && c.Anchor != nil && t.Anchor.Path == c.Anchor.Path)
			if samePlace && matches(c) {
				return &roots[i], nil
			}
		}
		return nil, nil
	}
	for _, c := range roots {
		if c.ID == t.Remote.CommentID {
			return findReply(c.Comments, matches), nil
		}
	}
	return nil, nil
}

func findReply(replies []bitbucket.Comment, matches func(bitbucket.Comment) bool) *bitbucket.Comment {
	for i, c := range replies {
		if matches(c) {
			return &replies[i]
		}
		if hit := findReply(c.Comments, matches); hit != nil {
			return hit
		}
	}
	return nil
}

// sameText compares comment bodies apart from line endings and surrounding
// whitespace, which a server may normalize.
func sameText(a, b string) bool {
	norm := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	return norm(a) == norm(b)
}

// inlineAnchor places a local anchor on the pull request's diff. New-side
// line numbers come from the working tree, so the file there must match the
// PR's latest commit for them to point at the same lines on Bitbucket.
func (p *Poster) inlineAnchor(a model.Anchor) (*bitbucket.NewAnchor, error) {
	fileType := "TO"
	if a.Side == "old" {
		fileType = "FROM"
	} else if _, err := gitx.Git(p.root, "diff", "--quiet", p.pr.FromRef.LatestCommit, "--", a.Path); err != nil {
		return nil, errorf("%s differs from the PR's latest commit %.10s; push or fetch, then post", a.Path, p.pr.FromRef.LatestCommit)
	}
	lineType, err := p.client.LineType(p.project, p.repo, p.pr.ID, a.Path, fileType, a.End)
	if err != nil {
		return nil, err
	}
	return &bitbucket.NewAnchor{Path: a.Path, Line: a.End, LineType: lineType, FileType: fileType, DiffType: "EFFECTIVE"}, nil
}
