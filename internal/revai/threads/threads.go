// Package threads opens review threads: it places them on the code under
// review and gives them their ids.
package threads

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/store"
)

type Error struct{ Msg string }

func (e Error) Error() string { return e.Msg }

func errorf(format string, a ...any) error { return Error{fmt.Sprintf(format, a...)} }

// ParseLines reads a line range given as A or A-B.
func ParseLines(spec string) (int, int, error) {
	a, b, ranged := strings.Cut(spec, "-")
	start, err1 := strconv.Atoi(a)
	end := start
	var err2 error
	if ranged {
		end, err2 = strconv.Atoi(b)
	}
	if err1 != nil || err2 != nil {
		return 0, 0, errorf("invalid lines %q: expected A or A-B", spec)
	}
	if start < 1 || end < start {
		return 0, 0, errorf("invalid lines %q", spec)
	}
	return start, end, nil
}

// NormalizePath turns a path given relative to cwd, or to the repository,
// into a repository-relative path.
func NormalizePath(cwd, root, path string) (string, error) {
	candidate := path
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(cwd, path)
	}
	if real, err := filepath.EvalSymlinks(candidate); err == nil {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return "", err
		}
		if rel, err := filepath.Rel(realRoot, real); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel), nil
		}
	}
	return filepath.ToSlash(filepath.Clean(path)), nil
}

// NewAnchor places lines (A or A-B) of path, resolved as NormalizePath does,
// on the given side of the change, with the text they hold now.
func NewAnchor(r store.Review, cwd, path, side, lines string) (*model.Anchor, error) {
	start, end, err := ParseLines(lines)
	if err != nil {
		return nil, err
	}
	if path, err = NormalizePath(cwd, r.RepoRoot, path); err != nil {
		return nil, err
	}
	snippet, err := snippetFor(r, path, side, start, end)
	if err != nil {
		return nil, err
	}
	return &model.Anchor{Path: path, Side: side, Start: start, End: end,
		Snippet: snippet, SHA: gitx.HeadSHA(r.RepoRoot)}, nil
}

func snippetFor(r store.Review, path, side string, start, end int) (*string, error) {
	var content string
	if side == "new" {
		data, err := os.ReadFile(filepath.Join(r.RepoRoot, path))
		if err != nil {
			return nil, errorf("no such file: %s", path)
		}
		content = string(data)
	} else {
		meta, err := r.Meta()
		if err != nil || meta.Base == nil {
			return nil, err
		}
		content, err = gitx.Git(r.RepoRoot, "show", *meta.Base+":"+path)
		if err != nil {
			return nil, nil
		}
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if content == "" {
		lines = nil
	}
	if end > len(lines) {
		return nil, errorf("%s has %d lines; the range ends at %d", path, len(lines), end)
	}
	s := strings.Join(lines[start-1:end], "\n")
	return &s, nil
}

// Open saves t as a new open thread of the review under an unused id.
func Open(r store.Review, t model.Thread) (model.Thread, error) {
	if err := r.Ensure(); err != nil {
		return t, err
	}
	existing, err := r.Threads()
	if err != nil {
		return t, err
	}
	taken := map[string]bool{}
	for _, e := range existing {
		taken[e.ID] = true
	}
	t.ID = model.NewID(3)
	for taken[t.ID] {
		t.ID = model.NewID(3)
	}
	t.Status = "open"
	return t, r.Save(t)
}
