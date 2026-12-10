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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/store"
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

// DisallowedTools backs up the CLI's own refusal of developer-only commands.
var DisallowedTools = []string{
	"Bash(revai agent:*)", "Bash(revai focus:*)", "Bash(revai post:*)", "Bash(revai resolve:*)", "Bash(revai reopen:*)",
}

// replyDisallowed keeps a reply run from writing threads: its replies come
// back in its answer and revai records them.
var replyDisallowed = []string{"Bash(revai new:*)", "Bash(revai reply:*)"}

type Request string

const (
	Review Request = "review"
	Reply  Request = "reply"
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
	// it was given and left waiting.
	Replied    []string `json:"replied,omitempty"`
	Unanswered []string `json:"unanswered,omitempty"`
	// Discussion: the run rewrote the discussion record.
	Discussion bool `json:"discussion,omitempty"`
}

type Error struct{ Msg string }

func (e Error) Error() string { return e.Msg }

// Mode is "pr" when HEAD has commits its base does not, otherwise "explore".
// The base is origin/HEAD, falling back to main.
func Mode(root string) (mode, base string) {
	base = "main"
	if out, err := gitx.Git(root, "rev-parse", "--abbrev-ref", "origin/HEAD"); err == nil {
		base = strings.TrimSpace(out)
	}
	out, err := gitx.Git(root, "rev-list", "--count", base+"..HEAD")
	if n, convErr := strconv.Atoi(strings.TrimSpace(out)); err == nil && convErr == nil && n > 0 {
		return "pr", base
	}
	return "explore", base
}

type claudeOutput struct {
	SessionID        string          `json:"session_id"`
	TotalCostUSD     float64         `json:"total_cost_usd"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
}

// runOnce makes one request in a new agent session. A reply run answers the
// threads in ids. The caller holds the run lock.
func runOnce(r store.Review, req Request, ids []string, opts Options) (Result, error) {
	mode, base := Mode(r.RepoRoot)
	if req == Review && mode == "explore" {
		return Result{}, Error{fmt.Sprintf("nothing to review: HEAD has no commits beyond %s; ask about code in threads instead", base)}
	}
	res := Result{Request: req, Mode: mode}
	meta, err := r.Meta()
	if err != nil {
		return res, err
	}
	brief, err := r.Context()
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
	in := Input{Request: req, Mode: mode, Base: base, Repo: r.RepoRoot, Brief: brief, Focus: focus, Discussion: discussion,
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
	if !res.IsError && req == Reply {
		if err := apply(r, ids, out, &res); err != nil {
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
	if in.BriefStale && !res.IsError {
		b := base
		meta.Base, meta.Head = &b, head
	}
	return res, r.SaveMeta(meta)
}

// apply records a reply run's answer: each reply to a thread the run was
// given and that still waits on the agent, then the discussion record.
func apply(r store.Review, ids []string, out claudeOutput, res *Result) error {
	var ans Answer
	raw := out.StructuredOutput
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(unfence(out.Result))
	}
	if err := json.Unmarshal(raw, &ans); err != nil {
		return Error{"agent answer is not valid JSON: " + clip(out.Result)}
	}
	res.Result = ans.Summary
	given := map[string]bool{}
	for _, id := range ids {
		given[id] = true
	}
	replied := map[string]bool{}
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
	if ans.Discussion != nil && strings.TrimSpace(*ans.Discussion) != "" {
		if err := r.SetDiscussion(strings.TrimRight(*ans.Discussion, "\n") + "\n"); err != nil {
			return err
		}
		res.Discussion = true
	}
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
	args = append(args, "--allowedTools")
	args = append(args, AllowedTools...)
	args = append(args, "--disallowedTools")
	args = append(args, DisallowedTools...)
	if req == Reply {
		args = append(args, replyDisallowed...)
		args = append(args, "--json-schema", AnswerSchema)
	}
	args = append(args, "--", prompt)

	cmd := exec.Command(claude, args...)
	cmd.Dir = r.RepoRoot
	cmd.Env = append(append([]string{}, opts.Environ...), EnvAgent+"=1", EnvReview+"="+r.Key)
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
