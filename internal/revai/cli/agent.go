package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ooshka/tooling/internal/revai/agent"
)

// agentActions lists what `revai agent` takes: the agent's requests, then the
// ones that manage it.
func agentActions(sep, last string) string {
	var names []string
	for _, r := range agent.Requests() {
		names = append(names, string(r))
	}
	names = append(names, "cancel")
	return strings.Join(names, sep) + last + "reset"
}

func cmdAgent(c *ctx) error {
	what, err := c.onePositional(agentActions(", ", " or "))
	if err != nil {
		return err
	}
	r, err := c.review()
	if err != nil {
		return err
	}
	switch what {
	case "reset":
		if running, err := agent.Running(r); err != nil {
			return err
		} else if running {
			return errorf("the agent is running; revai agent cancel first")
		}
		if err := agent.Reset(r); err != nil {
			return err
		}
		return c.emit(map[string]any{"reset": true}, "forgot the agent's brief and discussion; the next request writes the brief anew")
	case "cancel":
		st, err := agent.Cancel(r)
		if err != nil {
			return err
		}
		if st == nil {
			return errorf("the agent is not running")
		}
		return c.emit(map[string]any{"cancelled": st}, "cancelled the agent's "+string(st.Request)+" run")
	}
	if !slices.Contains(agent.Requests(), agent.Request(what)) {
		return usageError{"expected " + agentActions(", ", " or ")}
	}
	model := c.args.get("model")
	if model == "" {
		model = c.env.Model
	}
	out, err := agent.Run(r, agent.Request(what), agent.Options{Claude: c.env.Claude, Model: model, Effort: c.env.Effort, Environ: c.env.Environ})
	if err != nil {
		return err
	}
	if err := c.emit(out, renderOutcome(out)); err != nil {
		return err
	}
	for _, res := range out.Runs {
		if res.IsError {
			return errorf("agent reported an error: %s", res.Result)
		}
	}
	return nil
}

// renderOutcome is an agent invocation's outcome for people to read.
func renderOutcome(out agent.Outcome) string {
	var text []string
	switch {
	case out.Cancelled:
		text = append(text, "cancelled")
	case out.Idle != "":
		text = append(text, out.Idle)
	}
	for _, res := range out.Runs {
		text = append(text, fmt.Sprintf("%s: %s ($%.2f, review total $%.2f)", res.Request, strings.TrimSpace(res.Result), res.Cost, res.TotalCost))
		for _, l := range []struct {
			name string
			ids  []string
		}{{"opened", res.Opened}, {"addressed", res.Addressed}, {"needs work", res.NeedsWork},
			{"untouched", res.Untouched}, {"unanswered", res.Unanswered}} {
			if len(l.ids) > 0 {
				text = append(text, l.name+": "+strings.Join(l.ids, " "))
			}
		}
	}
	if len(out.Held) > 0 {
		text = append(text, "left to you, waiting on the agent or with unposted sends: "+strings.Join(out.Held, " "))
	}
	return strings.Join(text, "\n")
}

func describeRun(run *agent.State) string {
	if run == nil {
		return "idle"
	}
	return fmt.Sprintf("running %s since %s", run.Request, run.StartedAt)
}
