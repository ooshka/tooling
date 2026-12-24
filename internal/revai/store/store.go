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
	"time"

	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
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
	// Branch is the branch under review, when the review has one.
	Branch  string   `json:"branch,omitempty"`
	Base    *string  `json:"base"`
	Head    *string  `json:"head"`
	PR      *PR      `json:"pr"`
	Session *Session `json:"session"`
}

// PR is the pull request a review belongs to, as last seen on the remote.
type PR struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	State string `json:"state"`
	URL   string `json:"url"`
	From  string `json:"from"`
	To    string `json:"to"`
	// Head is the PR's latest commit.
	Head   string `json:"head,omitempty"`
	Synced string `json:"synced"`
}

// Session is the review's agent spend: the session id of the latest run, and
// the cost and count of every run. Each run is a new session; continuity
// between runs comes from the brief and the discussion record.
type Session struct {
	ID   string  `json:"id"`
	Cost float64 `json:"cost"`
	Runs int     `json:"runs"`
}

type Review struct {
	Key      string
	Path     string
	RepoRoot string
	// Branch is the branch the review was resolved from, if any.
	Branch string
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

// ContextWritten is when the brief was last written, or the zero time when
// there is none.
func (r Review) ContextWritten() (time.Time, error) {
	info, err := os.Stat(r.ContextPath())
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

func (r Review) SetContext(text string) error {
	if err := r.Ensure(); err != nil {
		return err
	}
	return writeFile(r.ContextPath(), []byte(text))
}

func (r Review) FocusPath() string { return filepath.Join(r.Path, "focus.md") }

// Focus is the developer's direction for the agent: what to concentrate on
// or leave out. It is "" when there is none.
func (r Review) Focus() (string, error) {
	data, err := os.ReadFile(r.FocusPath())
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

// SetFocus replaces the focus; an empty text removes it.
func (r Review) SetFocus(text string) error {
	if strings.TrimSpace(text) == "" {
		if err := os.Remove(r.FocusPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := r.Ensure(); err != nil {
		return err
	}
	return writeFile(r.FocusPath(), []byte(text))
}

func (r Review) DiscussionPath() string { return filepath.Join(r.Path, "discussion.md") }

// Discussion is the agent's running record of what the review has
// established across threads, or "" when there is none.
func (r Review) Discussion() (string, error) {
	data, err := os.ReadFile(r.DiscussionPath())
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

func (r Review) SetDiscussion(text string) error {
	if err := r.Ensure(); err != nil {
		return err
	}
	return writeFile(r.DiscussionPath(), []byte(text))
}

// ForgetNotes removes the agent's brief and discussion record, so the next
// run writes the brief anew.
func (r Review) ForgetNotes() error {
	for _, p := range []string{r.ContextPath(), r.DiscussionPath()} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Ensure creates review.json on first write.
func (r Review) Ensure() error {
	if r.Exists() {
		return nil
	}
	return WriteJSON(r.MetaPath(), Meta{Branch: r.Branch})
}

// Remove deletes the review: its threads, context, metadata and agent state.
func (r Review) Remove() error {
	return os.RemoveAll(r.Path)
}

// Delete removes a thread.
func (r Review) Delete(id string) error {
	p, err := r.ThreadPath(id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Rename moves the review to key, so a branch review becomes its PR's
// review. It refuses when a review already exists under key.
func (r Review) Rename(key string) (Review, error) {
	next := r
	next.Key, next.Path = key, filepath.Join(filepath.Dir(r.Path), key)
	if _, err := os.Stat(next.Path); err == nil {
		return r, Error{fmt.Sprintf("cannot rename review %s: %s already exists", r.Key, key)}
	}
	if !r.Exists() {
		return next, nil
	}
	return next, os.Rename(r.Path, next.Path)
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
	base := filepath.Join(DataRoot(dataHome), repoKey)
	var key, branch string
	switch {
	case override == "":
		if branch = gitx.CurrentBranch(root); branch == "" {
			return Review{}, Error{"detached HEAD: pass --review"}
		}
	case strings.HasPrefix(override, "pr-"):
		key = override
	case strings.HasPrefix(override, "branch-"):
		key = override
		if b, err := url.PathUnescape(strings.TrimPrefix(override, "branch-")); err == nil {
			branch = b
		}
	case isDigits(override):
		key = "pr-" + override
	default:
		branch = override
	}
	if key == "" {
		key = reviewForBranch(base, branch)
	}
	return Review{Key: key, Path: filepath.Join(base, key), RepoRoot: root, Branch: branch}, nil
}

// reviewForBranch is the key of the branch's review: its PR review once it
// has one, otherwise the branch review.
func reviewForBranch(base, branch string) string {
	key := BranchReviewKey(branch)
	if _, err := os.Stat(filepath.Join(base, key)); err == nil {
		return key
	}
	metas, _ := filepath.Glob(filepath.Join(base, "pr-*", "review.json"))
	best := ""
	for _, p := range metas {
		var m Meta
		if ReadJSON(p, &m) != nil || m.Branch != branch {
			continue
		}
		k := filepath.Base(filepath.Dir(p))
		if best == "" || (m.PR != nil && m.PR.State == "OPEN") {
			best = k
		}
	}
	if best != "" {
		return best
	}
	return key
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}
