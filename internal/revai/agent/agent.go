// Package agent runs the review agent: one fresh headless `claude -p` session
// per request, given the review's brief, its discussion record and the
// threads to answer, with the running cost kept in review.json.
package agent

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/store"
)

// EnvAgent is set in the agent's environment; the CLI refuses developer-only
// actions when it is present.
const EnvAgent = "REVAI_AGENT"

// EnvReview carries the review key to the agent's revai commands, so they
// address the same review as the run that started them.
const EnvReview = "REVAI_REVIEW"

type Result struct {
	Request   Request `json:"request"`
	Mode      string  `json:"mode"`
	Session   string  `json:"session"`
	Cost      float64 `json:"cost"`
	TotalCost float64 `json:"total_cost"`
	IsError   bool    `json:"is_error"`
	Result    string  `json:"result"`
	ReplyResult
	// Unanswered lists the threads the run was given and left as they were.
	Unanswered []string `json:"unanswered,omitempty"`
	AuditResult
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

// runOnce makes one request in a new agent session, about the threads in ids
// when k works on threads. The caller holds the run lock.
func runOnce(r store.Review, k kind, ids []string, opts Options) (Result, error) {
	meta, err := r.Meta()
	if err != nil {
		return Result{}, err
	}
	mode, base, err := Mode(r.RepoRoot, meta.PR)
	if err != nil {
		return Result{}, err
	}
	if k.needsChange && mode == "explore" {
		return Result{}, Error{fmt.Sprintf("nothing to review: HEAD has no commits beyond %s; ask about code in threads instead", base)}
	}
	res := Result{Request: k.request, Mode: mode}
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
	in := Input{Mode: mode, Base: base, Repo: r.RepoRoot, Head: head, Brief: brief, Focus: focus, Discussion: discussion,
		BriefStale: brief == "" || meta.Head == nil || head == nil || *meta.Head != *head}
	for _, id := range ids {
		t, err := r.Load(id)
		if err != nil {
			return res, err
		}
		in.Threads = append(in.Threads, t)
	}

	out, runErr := invoke(r, k, prompt(k, in), opts)
	res.Session, res.Cost, res.IsError, res.Result = out.SessionID, out.TotalCostUSD, out.IsError, out.Result
	if out.SessionID != "" {
		// The run is paid for whether or not its answer can be used.
		written, err := r.ContextWritten()
		if err != nil {
			return res, err
		}
		briefHead := meta.Head
		if !written.Equal(briefWritten) {
			briefHead = head
		}
		if res.TotalCost, err = recordRun(r, out, briefHead); err != nil {
			return res, err
		}
	}
	if runErr != nil {
		return res, runErr
	}
	if k.answer != nil && !res.IsError {
		if err := k.answer.apply(r, in, out, &res); err != nil {
			return res, err
		}
	}
	return res, nil
}

// recordRun adds a run to the review's agent spend, with the commit its brief
// describes, and returns the review's total cost.
func recordRun(r store.Review, out claudeOutput, briefHead *string) (float64, error) {
	meta, err := r.Meta()
	if err != nil {
		return 0, err
	}
	spent := store.Session{ID: out.SessionID, Cost: out.TotalCostUSD, Runs: 1}
	if meta.Session != nil {
		spent.Cost += meta.Session.Cost
		spent.Runs += meta.Session.Runs
	}
	meta.Session, meta.Head = &spent, briefHead
	return spent.Cost, r.SaveMeta(meta)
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

// Reset forgets the review's brief and discussion record; the next request
// writes the brief anew.
func Reset(r store.Review) error {
	return r.ForgetNotes()
}
