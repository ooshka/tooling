// Package reanchor moves local threads to where their code is now, in the
// working tree, and marks the ones whose code is gone as orphaned.
package reanchor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ooshka/tooling/internal/revai/anchor"
	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/store"
)

type Move struct {
	ID   string `json:"id"`
	From string `json:"from"`
	To   string `json:"to"`
	How  string `json:"how"`
}

type Orphan struct {
	ID string `json:"id"`
	At string `json:"at"`
}

type Report struct {
	Moved     []Move   `json:"moved"`
	Orphaned  []Orphan `json:"orphaned"`
	Restored  []string `json:"restored"`
	Unchanged int      `json:"unchanged"`
}

func where(a model.Anchor) string {
	if a.Start == a.End {
		return fmt.Sprintf("%s:%d", a.Path, a.Start)
	}
	return fmt.Sprintf("%s:%d-%d", a.Path, a.Start, a.End)
}

// differ answers diff questions from one recorded sha to the working tree,
// caching per sha.
type differ struct {
	root    string
	renames map[string]map[string]string // sha -> old path -> new path ("" when deleted)
	known   map[string]bool              // sha -> the commit is in the local repository
}

func (d *differ) has(sha string) bool {
	known, ok := d.known[sha]
	if !ok {
		known = gitx.HasCommit(d.root, sha)
		d.known[sha] = known
	}
	return known
}

func (d *differ) renamed(sha, path string) (string, error) {
	if d.renames[sha] == nil {
		out, err := gitx.Git(d.root, "diff", "-M", "--name-status", sha, "--")
		if err != nil {
			return "", err
		}
		m := map[string]string{}
		for _, line := range strings.Split(out, "\n") {
			f := strings.Split(line, "\t")
			switch {
			case len(f) == 3 && strings.HasPrefix(f[0], "R"):
				m[f[1]] = f[2]
			case len(f) == 2 && f[0] == "D":
				m[f[1]] = ""
			}
		}
		d.renames[sha] = m
	}
	if to, ok := d.renames[sha][path]; ok {
		return to, nil
	}
	return path, nil
}

func (d *differ) hunks(sha, from, to string) ([]anchor.Hunk, error) {
	args := []string{"diff", "-U0", "-M", sha, "--", from}
	if to != from {
		args = append(args, to)
	}
	out, err := gitx.Git(d.root, args...)
	if err != nil {
		return nil, err
	}
	return anchor.ParseHunks(out), nil
}

func readLines(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil, nil
	}
	return strings.Split(text, "\n"), nil
}

// place finds where a's code is now; ok is false when it cannot be placed.
// Clones share a review, so a's commit may be missing from this one; only a
// snippet found exactly once then says where the code is.
func place(d *differ, a model.Anchor) (model.Anchor, string, bool, error) {
	path, hunks := a.Path, []anchor.Hunk(nil)
	diffable := a.SHA == nil || d.has(*a.SHA)
	if a.SHA != nil && diffable {
		to, err := d.renamed(*a.SHA, a.Path)
		if err != nil {
			return a, "", false, err
		}
		if to == "" {
			return a, "", false, nil
		}
		if hunks, err = d.hunks(*a.SHA, a.Path, to); err != nil {
			return a, "", false, err
		}
		path = to
	}
	lines, err := readLines(filepath.Join(d.root, path))
	if errors.Is(err, fs.ErrNotExist) {
		return a, "", false, nil
	}
	if err != nil {
		return a, "", false, err
	}
	snippet := ""
	if a.Snippet != nil {
		snippet = *a.Snippet
	}
	p := anchor.Place(lines, snippet, hunks, a.Start, a.End)
	if p.How == "" || (!diffable && p.How != "snippet") || p.End > len(lines) {
		return a, "", false, nil
	}
	text := strings.Join(lines[p.Start-1:p.End], "\n")
	next := model.Anchor{Path: path, Side: a.Side, Start: p.Start, End: p.End, Snippet: &text, SHA: gitx.HeadSHA(d.root)}
	return next, p.How, true, nil
}

func same(a, b model.Anchor) bool {
	str := func(p *string) string {
		if p == nil {
			return "\x00"
		}
		return *p
	}
	return a.Path == b.Path && a.Start == b.Start && a.End == b.End && str(a.Snippet) == str(b.Snippet)
}

// Local re-places every local thread anchored on the new side. Open threads
// that cannot be placed become orphaned, and orphaned threads that can be
// placed again reopen; resolved threads move but keep their status. Remote
// threads keep Bitbucket's anchors.
func Local(r store.Review) (Report, error) {
	rep := Report{Moved: []Move{}, Orphaned: []Orphan{}, Restored: []string{}}
	threads, err := r.Threads()
	if err != nil {
		return rep, err
	}
	d := &differ{root: r.RepoRoot, renames: map[string]map[string]string{}, known: map[string]bool{}}
	for _, t := range threads {
		if t.Origin == "remote" || t.Anchor == nil || t.Anchor.Side != "new" {
			continue
		}
		next, how, ok, err := place(d, *t.Anchor)
		if err != nil {
			return rep, fmt.Errorf("thread %s: %w", t.ID, err)
		}
		_, err = r.Update(t.ID, func(t *model.Thread) error {
			switch {
			case !ok:
				if t.Status == "open" {
					t.Status = "orphaned"
					rep.Orphaned = append(rep.Orphaned, Orphan{t.ID, where(*t.Anchor)})
				} else {
					rep.Unchanged++
				}
				return nil
			case t.Status == "orphaned":
				t.Status = "open"
				rep.Restored = append(rep.Restored, t.ID)
			}
			if same(*t.Anchor, next) {
				rep.Unchanged++
			} else {
				rep.Moved = append(rep.Moved, Move{t.ID, where(*t.Anchor), where(next), how})
			}
			t.MoveTo(&next)
			return nil
		})
		if err != nil {
			return rep, err
		}
	}
	return rep, nil
}
