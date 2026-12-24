package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ooshka/tooling/internal/revai/bitbucket"
	"github.com/ooshka/tooling/internal/revai/store"
)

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

// answerDisallowed keeps a run that ends in a structured answer from writing
// threads: what it has to say comes back in the answer and revai records it.
var answerDisallowed = []string{"Bash(revai new:*)", "Bash(revai reply:*)"}

type Options struct {
	Claude  string // command to run; "claude" when empty
	Model   string
	Effort  string   // reasoning effort; "low" when empty
	Environ []string // base environment for the agent process
	// Signals delivered to revai while the agent runs, passed on to it.
	Signals <-chan os.Signal
}

type claudeOutput struct {
	SessionID        string          `json:"session_id"`
	TotalCostUSD     float64         `json:"total_cost_usd"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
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

// invoke runs one agent session for a request of kind k. A session that fails
// after reporting what it cost returns that report with the error.
func invoke(r store.Review, k kind, prompt string, opts Options) (claudeOutput, error) {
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
	if k.answer != nil {
		args = append(args, answerDisallowed...)
		args = append(args, "--json-schema", k.answer.schema)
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
