// Package pull brings a pull request's Bitbucket comments into the review:
// each root comment and its replies become a remote thread, merged with any
// private messages already in it.
package pull

import (
	"encoding/json"
	"sort"
	"strconv"

	"github.com/ooshka/tooling/internal/revai/bitbucket"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/store"
)

type Report struct {
	Added     []string `json:"added"`
	Updated   []string `json:"updated"`
	Removed   []string `json:"removed"`
	Unchanged int      `json:"unchanged"`
}

func messageID(commentID int) string { return "bb" + strconv.Itoa(commentID) }

// messages flattens a comment and its replies, leaving out comments that are
// the published copies of posted sends. Those by user are marked as the
// developer's own.
func messages(c bitbucket.Comment, posted map[int]bool, user string) []model.Message {
	var out []model.Message
	if !posted[c.ID] {
		out = append(out, model.Message{
			ID: messageID(c.ID), Author: "remote:" + c.Author.Name, Kind: "comment",
			Body: c.Text, CreatedAt: c.Created(), Mine: user != "" && c.Author.Name == user,
		})
	}
	for _, r := range c.Comments {
		out = append(out, messages(r, posted, user)...)
	}
	return out
}

func anchorOf(c bitbucket.Comment) *model.Anchor {
	a := c.Anchor
	if a == nil || a.Line == 0 {
		return nil
	}
	side, sha := "new", a.ToHash
	if a.FileType == "FROM" {
		side, sha = "old", a.FromHash
	}
	return &model.Anchor{Path: a.Path, Side: side, Start: a.Line, End: a.Line, SHA: &sha}
}

func remoteOf(c bitbucket.Comment) *model.Remote {
	state := "open"
	if c.ThreadResolved {
		state = "resolved"
	}
	return &model.Remote{CommentID: c.ID, Version: c.Version, State: state,
		Outdated: c.Anchor != nil && c.Anchor.Orphaned}
}

// merge replaces the remote messages of msgs with remote, keeping every
// local message, and orders them by time.
func merge(msgs, remote []model.Message) []model.Message {
	out := append([]model.Message{}, remote...)
	for _, m := range msgs {
		if !m.IsRemote() {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

func encode(t model.Thread) string {
	b, _ := json.Marshal(t)
	return string(b)
}

// Import brings roots (root comments with their replies) into the review.
//
// A thread already linked to a root comment, whether imported earlier or a
// local thread whose send was posted, gets that comment's replies; other
// roots become new remote threads. Remote threads follow Bitbucket's anchor
// and resolved state. Threads whose remote comment is gone lose its
// messages, and are deleted when nothing is left. user is the developer's
// Bitbucket name, or "" when it is not known.
func Import(r store.Review, roots []bitbucket.Comment, user string) (Report, error) {
	rep := Report{Added: []string{}, Updated: []string{}, Removed: []string{}}
	if err := r.Ensure(); err != nil {
		return rep, err
	}
	threads, err := r.Threads()
	if err != nil {
		return rep, err
	}
	posted := map[int]bool{}
	linked := map[int]string{}
	for _, t := range threads {
		for _, m := range t.Messages {
			if m.Send != nil && m.Send.RemoteID != nil {
				posted[*m.Send.RemoteID] = true
			}
		}
		if t.Remote == nil {
			continue
		}
		// A comment can be imported before the local send that posted it is
		// confirmed; the local thread is the one that keeps it.
		if _, ok := linked[t.Remote.CommentID]; !ok || t.Origin != "remote" {
			linked[t.Remote.CommentID] = t.ID
		}
	}

	seen := map[string]bool{}
	for _, c := range roots {
		remote := messages(c, posted, user)
		id, ok := linked[c.ID]
		if !ok {
			t := model.Thread{ID: messageID(c.ID), Origin: "remote", Anchor: anchorOf(c),
				Baseline: anchorOf(c), Status: "open", Remote: remoteOf(c), Messages: remote}
			if c.ThreadResolved {
				t.Status = "resolved"
			}
			if err := r.Save(t); err != nil {
				return rep, err
			}
			rep.Added = append(rep.Added, t.ID)
			seen[t.ID] = true
			continue
		}
		seen[id] = true
		var before string
		_, err := r.Update(id, func(t *model.Thread) error {
			before = encode(*t)
			next := remoteOf(c)
			if t.Remote == nil || t.Remote.State != next.State {
				t.Status = next.State
			}
			t.Remote = next
			if t.Origin == "remote" {
				t.MoveTo(anchorOf(c))
			}
			t.Messages = merge(t.Messages, remote)
			if encode(*t) != before {
				rep.Updated = append(rep.Updated, t.ID)
			} else {
				rep.Unchanged++
			}
			return nil
		})
		if err != nil {
			return rep, err
		}
	}

	for _, t := range threads {
		if t.Remote == nil || seen[t.ID] {
			continue
		}
		rep.Removed = append(rep.Removed, t.ID)
		local := merge(t.Messages, nil)
		if len(local) == 0 {
			if err := r.Delete(t.ID); err != nil {
				return rep, err
			}
			continue
		}
		_, err := r.Update(t.ID, func(t *model.Thread) error {
			t.Messages, t.Remote = local, nil
			if t.Origin == "remote" && t.Status == "open" {
				t.Status = "orphaned"
			}
			return nil
		})
		if err != nil {
			return rep, err
		}
	}
	return rep, nil
}
