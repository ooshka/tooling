// Package store reads and writes reviews under $XDG_DATA_HOME/revai.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"revai/internal/gitx"
	"revai/internal/model"
)

type Error struct{ Msg string }

func (e Error) Error() string { return e.Msg }

// DataRoot is the revai directory under dataHome, or under
// ~/.local/share when dataHome is empty.
func DataRoot(dataHome string) string {
	if dataHome == "" {
		home, _ := os.UserHomeDir()
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "revai")
}

// WriteJSON writes atomically: a temporary file in the same directory, then
// a rename.
func WriteJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(data, '\n'))
}

// writeFile writes atomically through a temporary file and a rename.
func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// RepoKey is the store key of the repository at dir, derived from its origin
// URL so clones and worktrees share it. A repository without an origin is
// keyed by its top-level directory name under `local/`.
func RepoKey(dir string) (string, error) {
	if u := gitx.RemoteURL(dir); u != "" {
		host, project, repo, err := gitx.ParseRemote(u)
		if err != nil {
			return "", err
		}
		return filepath.Join(host, project, repo), nil
	}
	top, err := gitx.Toplevel(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join("local", "_", filepath.Base(top)), nil
}

func BranchReviewKey(branch string) string {
	return "branch-" + url.PathEscape(branch)
}

func DescribeReviewKey(key string) string {
	switch {
	case strings.HasPrefix(key, "branch-"):
		name, err := url.PathUnescape(strings.TrimPrefix(key, "branch-"))
		if err != nil {
			name = strings.TrimPrefix(key, "branch-")
		}
		return "branch " + name
	case strings.HasPrefix(key, "pr-"):
		return "PR " + strings.TrimPrefix(key, "pr-")
	}
	return key
}

type Meta struct {
	Base    *string  `json:"base"`
	Head    *string  `json:"head"`
	PRID    *int     `json:"pr_id"`
	Session *Session `json:"session"`
}

// Session is the review's agent session and the running cost of every
// request made in it.
type Session struct {
	ID   string  `json:"id"`
	Cost float64 `json:"cost"`
	Runs int     `json:"runs"`
}

type Review struct {
	Key      string
	Path     string
	RepoRoot string
}

func (r Review) ThreadsDir() string { return filepath.Join(r.Path, "threads") }
func (r Review) MetaPath() string   { return filepath.Join(r.Path, "review.json") }

func (r Review) Exists() bool {
	_, err := os.Stat(r.MetaPath())
	return err == nil
}

func (r Review) Meta() (Meta, error) {
	var m Meta
	err := ReadJSON(r.MetaPath(), &m)
	if errors.Is(err, fs.ErrNotExist) {
		return Meta{}, nil
	}
	return m, err
}

func (r Review) SaveMeta(m Meta) error {
	return WriteJSON(r.MetaPath(), m)
}

func (r Review) ContextPath() string { return filepath.Join(r.Path, "context.md") }

// Context is the agent's brief of the change, or "" when there is none.
func (r Review) Context() (string, error) {
	data, err := os.ReadFile(r.ContextPath())
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

func (r Review) SetContext(text string) error {
	if err := r.Ensure(); err != nil {
		return err
	}
	return writeFile(r.ContextPath(), []byte(text))
}

// Ensure creates review.json on first write.
func (r Review) Ensure() error {
	if r.Exists() {
		return nil
	}
	return WriteJSON(r.MetaPath(), Meta{})
}

func (r Review) ThreadPath(id string) (string, error) {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.HasPrefix(id, ".") {
		return "", Error{fmt.Sprintf("invalid thread id: %q", id)}
	}
	return filepath.Join(r.ThreadsDir(), id+".json"), nil
}

func (r Review) Threads() ([]model.Thread, error) {
	paths, err := filepath.Glob(filepath.Join(r.ThreadsDir(), "*.json"))
	if err != nil {
		return nil, err
	}
	out := make([]model.Thread, 0, len(paths))
	for _, p := range paths {
		var t model.Thread
		if err := ReadJSON(p, &t); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, t)
	}
	created := func(t model.Thread) string {
		if len(t.Messages) == 0 {
			return ""
		}
		return t.Messages[0].CreatedAt
	}
	sort.SliceStable(out, func(i, j int) bool {
		ci, cj := created(out[i]), created(out[j])
		if ci != cj {
			return ci < cj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (r Review) Load(id string) (model.Thread, error) {
	var t model.Thread
	p, err := r.ThreadPath(id)
	if err != nil {
		return t, err
	}
	if err := ReadJSON(p, &t); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return t, Error{"no thread " + id}
		}
		return t, err
	}
	return t, nil
}

func (r Review) Save(t model.Thread) error {
	p, err := r.ThreadPath(t.ID)
	if err != nil {
		return err
	}
	if t.Messages == nil {
		t.Messages = []model.Message{}
	}
	return WriteJSON(p, t)
}

// Update loads a thread under an exclusive lock, applies fn and saves the
// result unless fn fails.
func (r Review) Update(id string, fn func(*model.Thread) error) (model.Thread, error) {
	p, err := r.ThreadPath(id)
	if err != nil {
		return model.Thread{}, err
	}
	if _, err := os.Stat(p); err != nil {
		return model.Thread{}, Error{"no thread " + id}
	}
	lock, err := os.OpenFile(filepath.Join(r.ThreadsDir(), "."+id+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return model.Thread{}, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return model.Thread{}, err
	}
	t, err := r.Load(id)
	if err != nil {
		return t, err
	}
	if err := fn(&t); err != nil {
		return t, err
	}
	return t, r.Save(t)
}

// Resolve finds the review for dir. override is a review key (`pr-12`,
// `branch-<name>`), a bare PR number or a branch name; without it the
// current branch is used.
func Resolve(dir, dataHome, override string) (Review, error) {
	root, err := gitx.Toplevel(dir)
	if err != nil {
		return Review{}, Error{"not in a git repository: " + err.Error()}
	}
	repoKey, err := RepoKey(root)
	if err != nil {
		return Review{}, err
	}
	var key string
	switch {
	case override == "":
		branch := gitx.CurrentBranch(root)
		if branch == "" {
			return Review{}, Error{"detached HEAD: pass --review"}
		}
		key = BranchReviewKey(branch)
	case strings.HasPrefix(override, "pr-"), strings.HasPrefix(override, "branch-"):
		key = override
	case isDigits(override):
		key = "pr-" + override
	default:
		key = BranchReviewKey(override)
	}
	return Review{Key: key, Path: filepath.Join(DataRoot(dataHome), repoKey, key), RepoRoot: root}, nil
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}
