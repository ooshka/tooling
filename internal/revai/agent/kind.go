package agent

import (
	"strings"

	"github.com/ooshka/tooling/internal/revai/store"
)

// Request names a kind of request. Its instructions are in
// instructions/<name>.md.
type Request string

const (
	Review Request = "review"
	Reply  Request = "reply"
	// Audit checks the threads on the PR against its latest commit.
	Audit Request = "audit"
)

// kind is everything that sets one kind of request apart from the others.
type kind struct {
	request Request
	// needsChange: the request is refused when HEAD has no commits beyond
	// its base.
	needsChange bool
	// threads selects the threads a run is about, and those it leaves to the
	// developer though they may need attention. A run with none selected does
	// nothing. It is nil when the request is not about particular threads.
	threads func(store.Review) (ids, held []string, err error)
	// idle says that there was no thread to work on.
	idle string
	// writeTask ends the prompt with what the run has to do.
	writeTask func(*strings.Builder, Input)
	// answer is nil when the final answer is free text.
	answer *answer
}

// answer is how a run's structured final answer is held to a JSON Schema and
// recorded in the review.
type answer struct {
	schema string
	apply  func(store.Review, Input, claudeOutput, *Result) error
}

var kinds = []kind{review, reply, audit}

// Requests lists the kinds of request the agent takes.
func Requests() []Request {
	var out []Request
	for _, k := range kinds {
		out = append(out, k.request)
	}
	return out
}

func kindOf(req Request) (kind, error) {
	for _, k := range kinds {
		if k.request == req {
			return k, nil
		}
	}
	return kind{}, Error{"unknown request " + string(req)}
}
