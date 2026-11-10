// Package agent runs the review agent: one headless `claude -p` session per
// review, resumed across requests, with its id and running cost kept in
// review.json.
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

	"revai/internal/gitx"
	"revai/internal/store"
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
	"Bash(revai agent:*)", "Bash(revai post:*)", "Bash(revai resolve:*)", "Bash(revai reopen:*)",
}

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
	Request    Request `json:"request"`
	Mode       string  `json:"mode"`
	Session    string  `json:"session"`
	NewSession bool    `json:"new_session"`
	Cost       float64 `json:"cost"`
	TotalCost  float64 `json:"total_cost"`
	IsError    bool    `json:"is_error"`
	Result     string  `json:"result"`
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
	SessionID    string  `json:"session_id"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	IsError      bool    `json:"is_error"`
	Result       string  `json:"result"`
}

// runOnce makes one request of the review's agent session, starting a
// session when there is none (or when the stored one no longer exists). The
// caller holds the run lock.
func runOnce(r store.Review, req Request, opts Options) (Result, error) {
	mode, base := Mode(r.RepoRoot)
	if req == Review && mode == "explore" {
		return Result{}, Error{fmt.Sprintf("nothing to review: HEAD has no commits beyond %s; ask about code in threads instead", base)}
	}
	res := Result{Request: req, Mode: mode}
	for attempt := 0; ; attempt++ {
		meta, err := r.Meta()
		if err != nil {
			return res, err
		}
		var session *store.Session
		if meta.Session != nil && meta.Session.ID != "" {
			session = meta.Session
		}
		prompt := RequestPrompt(req)
		if session == nil {
			prompt = BootstrapPrompt(mode, base) + "\n" + prompt
			b, h := base, gitx.HeadSHA(r.RepoRoot)
			meta.Base, meta.Head = &b, h
			if err := r.SaveMeta(meta); err != nil {
				return res, err
			}
		}
		out, stderr, err := invoke(r, session, prompt, opts)
		if err != nil && session != nil && attempt == 0 && strings.Contains(stderr, "No conversation found") {
			meta.Session = nil
			if err := r.SaveMeta(meta); err != nil {
				return res, err
			}
			continue
		}
		if err != nil {
			return res, err
		}

		res.Session, res.Cost, res.IsError, res.Result = out.SessionID, out.TotalCostUSD, out.IsError, out.Result
		res.NewSession = session == nil || session.ID != out.SessionID
		next := store.Session{ID: out.SessionID, Cost: out.TotalCostUSD, Runs: 1}
		if !res.NewSession {
			next.Cost += session.Cost
			next.Runs += session.Runs
		}
		if next.ID == "" && session != nil {
			next = *session
		}
		res.TotalCost = next.Cost
		meta.Session = &next
		return res, r.SaveMeta(meta)
	}
}

func invoke(r store.Review, session *store.Session, prompt string, opts Options) (claudeOutput, string, error) {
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
	if session != nil {
		args = append(args, "--resume", session.ID)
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
		if len(msg) > 2000 {
			msg = msg[:2000]
		}
		return out, stderr.String() + stdout.String(), Error{"agent failed: " + msg}
	}
	return out, "", nil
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

// ResetSession forgets the review's session; the next request starts anew.
func ResetSession(r store.Review) error {
	meta, err := r.Meta()
	if err != nil {
		return err
	}
	meta.Session = nil
	if !r.Exists() {
		return nil
	}
	return r.SaveMeta(meta)
}
