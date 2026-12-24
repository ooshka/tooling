// Package agent runs the review agent: one fresh headless `claude -p` session
// per request, given the review's brief, its discussion record and the
// threads to answer, with the running cost kept in review.json.
package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ooshka/tooling/internal/revai/bitbucket"
	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/store"
	"github.com/ooshka/tooling/internal/revai/threads"
)

// EnvAgent is set in the agent's environment; the CLI refuses developer-only
// actions when it is present.
const EnvAgent = "REVAI_AGENT"

// EnvReview carries the review key to the agent's revai commands, so they
// address the same review as the run that started them.
const EnvReview = "REVAI_REVIEW"

// AllowedTools gives the agent read-only code access plus the revai CLI.
var AllowedTools = []string{
	"Read", "Grep", "Glob",
	"Bash(revai:*)",
	"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)", "Bash(git status:*)",
	"Bash(git rev-parse:*)", "Bash(git merge-base:*)", "Bash(git cat-file:*)",
	"Bash(git ls-files:*)", "Bash(git blame:*)", "Bash(git rev-list:*)",
	"Bash(head:*)", "Bash(tail:*)", "Bash(wc:*)",
}

// isolation keeps the developer's own Claude Code setup (settings, MCP
// servers, skills, plugins, extra built-in tools) out of the agent's context,
// which every request of the session pays for again.
var isolation = []string{
	"--tools", "Bash,Read,Grep,Glob",
	"--strict-mcp-config",
	"--disable-slash-commands",
	"--setting-sources", "",
}

// readableDirs lists the directories outside the repository the agent may
// read, so it can consult sibling repositories the developer points it to.
func readableDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	dir := filepath.Join(home, "projects")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil
	}
	return []string{dir}
}

// DisallowedTools backs up the CLI's own refusal of developer-only commands.
var DisallowedTools = []string{
	"Bash(revai agent:*)", "Bash(revai focus:*)", "Bash(revai post:*)", "Bash(revai resolve:*)", "Bash(revai reopen:*)",
}

// answerDisallowed keeps a reply or audit run from writing threads: what it
// has to say comes back in its answer and revai records it.
var answerDisallowed = []string{"Bash(revai new:*)", "Bash(revai reply:*)"}

type Request string

const (
	Review Request = "review"
	Reply  Request = "reply"
	// Audit checks the threads on the PR against its latest commit.
	Audit Request = "audit"
)

type Options struct {
	Claude  string // command to run; "claude" when empty
	Model   string
	Effort  string   // reasoning effort; "low" when empty
	Environ []string // base environment for the agent process
	// Signals delivered to revai while the agent runs, passed on to it.
	Signals <-chan os.Signal
}

type Result struct {
	Request   Request `json:"request"`
	Mode      string  `json:"mode"`
	Session   string  `json:"session"`
	Cost      float64 `json:"cost"`
	TotalCost float64 `json:"total_cost"`
	IsError   bool    `json:"is_error"`
	Result    string  `json:"result"`
	// Replied lists the threads a reply run answered; Unanswered the threads
	// a reply or audit run was given and left as they were.
	Replied    []string `json:"replied,omitempty"`
	Unanswered []string `json:"unanswered,omitempty"`
	// Opened lists the threads a reply run split out of the ones it answered.
	Opened []string `json:"opened,omitempty"`
	// An audit run's verdict on each thread.
	Addressed []string `json:"addressed,omitempty"`
	NeedsWork []string `json:"needs_work,omitempty"`
	Untouched []string `json:"untouched,omitempty"`
	// Discussion: the run rewrote the discussion record.
	Discussion bool `json:"discussion,omitempty"`
}

type Error struct{ Msg string }

func (e Error) Error() string { return e.Msg }

// Mode is "pr" when HEAD has commits its base does not, otherwise "explore".
// The base is the target branch of pr or, without a PR, origin/HEAD, falling
// back to main.
func Mode(root string, pr *store.PR) (mode, base string, err error) {
	if pr != nil && pr.To != "" {
		if base, err = targetBranch(root, pr.To); err != nil {
			return "", "", err
		}
	} else {
		base = "main"
		if out, err := gitx.Git(root, "rev-parse", "--abbrev-ref", "origin/HEAD"); err == nil {
			base = strings.TrimSpace(out)
		}
	}
	out, err := gitx.Git(root, "rev-list", "--count", base+"..HEAD")
	if n, convErr := strconv.Atoi(strings.TrimSpace(out)); err == nil && convErr == nil && n > 0 {
		return "pr", base, nil
	}
	return "explore", base, nil
}

// targetBranch is the revision of a PR's target branch, preferring the
// remote-tracking branch since a local one may lag behind it.
func targetBranch(root, name string) (string, error) {
	for _, rev := range []string{"origin/" + name, name} {
		if gitx.HasCommit(root, rev) {
			return rev, nil
		}
	}
	return "", Error{fmt.Sprintf("the PR's target branch %s is not in this clone; run `git fetch origin` first", name)}
}

type claudeOutput struct {
	SessionID        string          `json:"session_id"`
	TotalCostUSD     float64         `json:"total_cost_usd"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
}

// runOnce makes one request in a new agent session. A reply or audit run is
// about the threads in ids. The caller holds the run lock.
func runOnce(r store.Review, req Request, ids []string, opts Options) (Result, error) {
	meta, err := r.Meta()
	if err != nil {
		return Result{}, err
	}
	mode, base, err := Mode(r.RepoRoot, meta.PR)
	if err != nil {
		return Result{}, err
	}
	if req == Review && mode == "explore" {
		return Result{}, Error{fmt.Sprintf("nothing to review: HEAD has no commits beyond %s; ask about code in threads instead", base)}
	}
	res := Result{Request: req, Mode: mode}
	if meta.Base == nil || *meta.Base != base {
		// A brief describes the change from one base. The agent reads the
		// base from `revai status`, so it is recorded before the run.
		meta.Base, meta.Head = &base, nil
		if err := r.SaveMeta(meta); err != nil {
			return res, err
		}
	}
	brief, err := r.Context()
	if err != nil {
		return res, err
	}
	briefWritten, err := r.ContextWritten()
	if err != nil {
		return res, err
	}
	discussion, err := r.Discussion()
	if err != nil {
		return res, err
	}
	focus, err := r.Focus()
	if err != nil {
		return res, err
	}
	head := gitx.HeadSHA(r.RepoRoot)
	in := Input{Request: req, Mode: mode, Base: base, Repo: r.RepoRoot, Head: head, Brief: brief, Focus: focus, Discussion: discussion,
		BriefStale: brief == "" || meta.Head == nil || head == nil || *meta.Head != *head}
	for _, id := range ids {
		t, err := r.Load(id)
		if err != nil {
			return res, err
		}
		in.Threads = append(in.Threads, t)
	}

	out, err := invoke(r, req, Prompt(in), opts)
	if err != nil {
		return res, err
	}
	res.Session, res.Cost, res.IsError, res.Result = out.SessionID, out.TotalCostUSD, out.IsError, out.Result
	if !res.IsError {
		switch req {
		case Reply:
			err = apply(r, ids, out, &res)
		case Audit:
			err = applyAudit(r, in.Threads, *head, out, &res)
		}
		if err != nil {
			return res, err
		}
	}

	if meta, err = r.Meta(); err != nil {
		return res, err
	}
	spent := store.Session{ID: out.SessionID, Cost: out.TotalCostUSD, Runs: 1}
	if meta.Session != nil {
		spent.Cost += meta.Session.Cost
		spent.Runs += meta.Session.Runs
	}
	res.TotalCost = spent.Cost
	meta.Session = &spent
	written, err := r.ContextWritten()
	if err != nil {
		return res, err
	}
	if !written.Equal(briefWritten) {
		meta.Head = head
	}
	return res, r.SaveMeta(meta)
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

// apply records a reply run's answer, for threads the run was given and that
// still wait on the agent: the threads split out of each, then the replies,
// then the discussion record. The note listing a thread's splits goes before
// its replies because a bare `!` sends the last message.
func apply(r store.Review, ids []string, out claudeOutput, res *Result) error {
	var ans Answer
	if err := decode(out, &ans); err != nil {
		return err
	}
	res.Result = ans.Summary
	given := map[string]bool{}
	for _, id := range ids {
		given[id] = true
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

// decode reads a run's structured answer into ans.
func decode(out claudeOutput, ans any) error {
	raw := out.StructuredOutput
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(unfence(out.Result))
	}
	if err := json.Unmarshal(raw, ans); err != nil {
		return Error{"agent answer is not valid JSON: " + clip(out.Result)}
	}
	return nil
}

// saveDiscussion replaces the discussion record unless text is nil or blank.
func saveDiscussion(r store.Review, text *string, res *Result) error {
	if text == nil || strings.TrimSpace(*text) == "" {
		return nil
	}
	if err := r.SetDiscussion(strings.TrimRight(*text, "\n") + "\n"); err != nil {
		return err
	}
	res.Discussion = true
	return nil
}

// unfence strips a markdown code fence around a JSON answer.
func unfence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	s = strings.TrimPrefix(s, "```")
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "```"))
}

func clip(s string) string {
	if len(s) > 2000 {
		return s[:2000]
	}
	return s
}

func invoke(r store.Review, req Request, prompt string, opts Options) (claudeOutput, error) {
	claude := opts.Claude
	if claude == "" {
		claude = "claude"
	}
	effort := opts.Effort
	if effort == "" {
		effort = "low"
	}
	args := []string{"-p", "--output-format", "json", "--effort", effort}
	args = append(args, isolation...)
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	for _, dir := range readableDirs() {
		args = append(args, "--add-dir", dir)
	}
	args = append(args, "--allowedTools")
	args = append(args, AllowedTools...)
	args = append(args, "--disallowedTools")
	args = append(args, DisallowedTools...)
	if schema := answerSchema(req); schema != "" {
		args = append(args, answerDisallowed...)
		args = append(args, "--json-schema", schema)
	}

	cmd := exec.Command(claude, args...)
	cmd.Dir = r.RepoRoot
	// Linux limits the size of a single argument, so the prompt goes on stdin.
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Env = append(agentEnviron(opts.Environ), EnvAgent+"=1", EnvReview+"="+r.Key)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := runForwardingSignals(cmd, opts.Signals)

	var out claudeOutput
	if jsonErr := json.Unmarshal(stdout.Bytes(), &out); jsonErr != nil || runErr != nil {
		msg := strings.TrimSpace(stderr.String() + "\n" + stdout.String())
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		var exitErr *exec.ExitError
		if runErr != nil && !errors.As(runErr, &exitErr) {
			msg = fmt.Sprintf("could not run %s: %v", claude, runErr)
		}
		return out, Error{"agent failed: " + clip(msg)}
	}
	return out, nil
}

// agentEnviron is environ without the Bitbucket token: the agent reads text
// written by others and never talks to Bitbucket.
func agentEnviron(environ []string) []string {
	out := make([]string, 0, len(environ)+2)
	for _, kv := range environ {
		if !strings.HasPrefix(kv, bitbucket.EnvToken+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// runForwardingSignals runs cmd in its own process group, passing any signal
// received from sigs on to the whole group so that stopping revai also stops
// the agent and the commands it started.
func runForwardingSignals(cmd *exec.Cmd, sigs <-chan os.Signal) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case sig := <-sigs:
			if s, ok := sig.(syscall.Signal); ok {
				_ = syscall.Kill(-cmd.Process.Pid, s)
			}
		case err := <-done:
			return err
		}
	}
}

// Reset forgets the review's brief and discussion record; the next request
// writes the brief anew.
func Reset(r store.Review) error {
	return r.ForgetNotes()
}
