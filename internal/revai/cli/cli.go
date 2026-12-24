// Package cli implements the revai command line.
package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/ooshka/tooling/internal/revai/agent"
	"github.com/ooshka/tooling/internal/revai/bitbucket"
	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/reanchor"
	"github.com/ooshka/tooling/internal/revai/store"
	"github.com/ooshka/tooling/internal/revai/threads"
)

// Env is everything a command reads from or writes to its surroundings.
type Env struct {
	Stdin    io.Reader
	StdinTTY bool
	Stdout   io.Writer
	Stderr   io.Writer
	Cwd      string
	DataHome string
	// Agent is set when running inside the review agent, which may not act
	// as the developer.
	Agent bool
	// Review is the default review key when --review is not given.
	Review string
	// Claude, Model and Effort configure the agent process; Environ is its
	// base environment.
	Claude  string
	Model   string
	Effort  string
	Environ []string
	// BitbucketURL overrides the repository's revai.bitbucketUrl git config;
	// BitbucketToken is the HTTP access token.
	BitbucketURL   string
	BitbucketToken string
}

func OSEnv() Env {
	cwd, _ := os.Getwd()
	tty := false
	if fi, err := os.Stdin.Stat(); err == nil {
		tty = fi.Mode()&os.ModeCharDevice != 0
	}
	return Env{
		Stdin: os.Stdin, StdinTTY: tty, Stdout: os.Stdout, Stderr: os.Stderr,
		Cwd: cwd, DataHome: os.Getenv("XDG_DATA_HOME"),
		Agent:  os.Getenv(agent.EnvAgent) != "",
		Review: os.Getenv(agent.EnvReview),
		Claude: os.Getenv("REVAI_CLAUDE"), Model: os.Getenv("REVAI_AGENT_MODEL"), Effort: os.Getenv("REVAI_AGENT_EFFORT"),
		Environ:        os.Environ(),
		BitbucketURL:   os.Getenv("BITBUCKET_URL"),
		BitbucketToken: os.Getenv(bitbucket.EnvToken),
	}
}

type cliError struct{ msg string }

func (e cliError) Error() string { return e.msg }

func errorf(format string, a ...any) error { return cliError{fmt.Sprintf(format, a...)} }

type command struct {
	name  string
	help  string
	flags []flagSpec
	run   func(*ctx) error
	// devOnly commands are refused inside the review agent.
	devOnly bool
}

type ctx struct {
	env  Env
	args parsed
	json bool
}

var common = []flagSpec{{name: "json"}, {name: "review", value: true}}

func commands() []command {
	return []command{
		{"status", "current review and counts", nil, cmdStatus, false},
		{"list", "list threads", []flagSpec{
			{name: "waiting-on", value: true, choices: model.LocalAuthors},
			{name: "path", value: true},
			{name: "origin", value: true, choices: model.Origins},
			{name: "verdict", value: true, choices: model.Verdicts},
			{name: "all"},
		}, cmdList, false},
		{"show", "show THREAD or --all", []flagSpec{{name: "all"}}, cmdShow, false},
		{"new", "start a thread; body on stdin", []flagSpec{
			{name: "path", value: true},
			{name: "lines", value: true},
			{name: "side", value: true, choices: []string{"new", "old"}},
			{name: "as", value: true, choices: model.LocalAuthors},
			{name: "now"},
		}, cmdNew, false},
		{"reply", "reply THREAD --as dev|agent; body on stdin", []flagSpec{
			{name: "as", value: true, choices: model.LocalAuthors},
			{name: "now"},
		}, cmdReply, false},
		{"resolve", "resolve THREAD", nil, func(c *ctx) error { return setStatus(c, "resolved") }, true},
		{"reopen", "reopen THREAD", nil, func(c *ctx) error { return setStatus(c, "open") }, true},
		{"read", "mark THREAD read", nil, cmdRead, true},
		{"sync", "pull the PR's comments and re-place local threads", []flagSpec{{name: "local"}}, cmdSync, true},
		{"context", "print the agent's brief; --set replaces it from stdin", []flagSpec{{name: "set"}}, cmdContext, false},
		{"focus", "print the developer's focus for the agent; --set replaces it from stdin, --clear removes it", []flagSpec{{name: "set"}, {name: "clear"}}, cmdFocus, true},
		{"agent", "agent review|reply|audit|cancel|reset: run or stop the review agent, or forget its brief and discussion", []flagSpec{
			{name: "model", value: true},
		}, cmdAgent, true},
		{"clear", "delete the review and all its threads; asks unless --yes", []flagSpec{{name: "yes"}}, cmdClear, true},
		{"post", "post queued and failed sends to Bitbucket", []flagSpec{{name: "dry-run"}}, cmdPost, true},
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: revai <command> [options] [--json] [--review KEY]")
	fmt.Fprintln(w)
	for _, c := range commands() {
		fmt.Fprintf(w, "  %-8s %s\n", c.name, c.help)
	}
}

// Main runs one revai invocation and returns its exit code: 0 on success, 1
// on a failed command, 2 on a usage error.
func Main(argv []string, env Env) int {
	if len(argv) == 0 || argv[0] == "-h" || argv[0] == "--help" || argv[0] == "help" {
		usage(env.Stdout)
		if len(argv) == 0 {
			return 2
		}
		return 0
	}
	var cmd *command
	for _, c := range commands() {
		if c.name == argv[0] {
			cmd = &c
			break
		}
	}
	if cmd == nil {
		fmt.Fprintf(env.Stderr, "revai: unknown command %q\n", argv[0])
		usage(env.Stderr)
		return 2
	}
	args, err := parseArgs(argv[1:], append(append([]flagSpec{}, common...), cmd.flags...))
	if err != nil {
		fmt.Fprintf(env.Stderr, "revai %s: %v\n", cmd.name, err)
		return 2
	}
	c := &ctx{env: env, args: args, json: args.has("json")}
	if cmd.devOnly && env.Agent {
		err = errorf("%s is not available to the review agent", cmd.name)
	} else {
		err = cmd.run(c)
	}
	if err != nil {
		var ue usageError
		code := 1
		if errors.As(err, &ue) {
			code = 2
		}
		if c.json {
			data, _ := json.Marshal(map[string]string{"error": err.Error()})
			fmt.Fprintln(env.Stderr, string(data))
		} else {
			fmt.Fprintf(env.Stderr, "revai: %v\n", err)
		}
		return code
	}
	return 0
}

func (c *ctx) emit(data any, text string) error {
	if c.json {
		out, err := json.MarshalIndent(data, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(c.env.Stdout, string(out))
		return err
	}
	if text != "" {
		_, err := fmt.Fprintln(c.env.Stdout, text)
		return err
	}
	return nil
}

func (c *ctx) review() (store.Review, error) {
	key := c.args.get("review")
	if key == "" {
		key = c.env.Review
	}
	return store.Resolve(c.env.Cwd, c.env.DataHome, key)
}

// author is the --as value, refusing the developer's identity inside the agent.
func (c *ctx) author(fallback string) (string, error) {
	as := c.args.get("as")
	if as == "" {
		as = fallback
	}
	if as == "" {
		return "", usageError{"--as is required"}
	}
	if c.env.Agent && as != "agent" {
		return "", errorf("the review agent can only write --as agent")
	}
	return as, nil
}

func (c *ctx) body() (string, error) {
	if c.env.StdinTTY {
		return "", errorf("message body is read from stdin")
	}
	b, err := io.ReadAll(c.env.Stdin)
	return string(b), err
}

func (c *ctx) onePositional(what string) (string, error) {
	if len(c.args.positional) != 1 {
		return "", usageError{"expected " + what}
	}
	return c.args.positional[0], nil
}

// Rendering

type summary struct {
	ID         string        `json:"id"`
	Origin     string        `json:"origin"`
	Status     string        `json:"status"`
	Anchor     *model.Anchor `json:"anchor"`
	Remote     *model.Remote `json:"remote"`
	WaitingOn  *string       `json:"waiting_on"`
	Stage      string        `json:"stage"`
	Verdict    *string       `json:"verdict"`
	Messages   int           `json:"messages"`
	Queued     int           `json:"queued"`
	Failed     int           `json:"failed"`
	FirstLine  string        `json:"first_line"`
	Pending    bool          `json:"pending"`
	Unread     bool          `json:"unread"`
	LastAuthor *string       `json:"last_author"`
	UpdatedAt  *string       `json:"updated_at"`
}

func summarize(t model.Thread, run *agent.State) summary {
	s := summary{ID: t.ID, Origin: t.Origin, Status: t.Status, Anchor: t.Anchor, Remote: t.Remote,
		Messages: len(t.Messages), Queued: t.Sends("queued"), Failed: t.Sends("failed"), Pending: run.Pending(t),
		Unread: t.Unread(), Stage: t.Stage(run.Pending(t))}
	if w := t.WaitingOn(); w != "" {
		s.WaitingOn = &w
	}
	if v := t.Verdict(); v != "" {
		s.Verdict = &v
	}
	if len(t.Messages) > 0 {
		first, last := t.Messages[0], t.Messages[len(t.Messages)-1]
		s.FirstLine, _, _ = strings.Cut(first.Body, "\n")
		s.LastAuthor, s.UpdatedAt = &last.Author, &last.CreatedAt
	}
	return s
}

func stateLabel(t model.Thread) string {
	parts := []string{t.Status}
	if w := t.WaitingOn(); w != "" {
		parts = append(parts, "waiting on "+w)
	}
	if v := t.Verdict(); v != "" {
		parts = append(parts, strings.ReplaceAll(v, "_", " "))
	}
	if q := t.Sends("queued"); q > 0 {
		parts = append(parts, fmt.Sprintf("%d queued", q))
	}
	if n := t.Sends("failed"); n > 0 {
		parts = append(parts, fmt.Sprintf("%d failed to post", n))
	}
	return strings.Join(parts, ", ")
}

func renderThread(t model.Thread) string {
	lines := []string{fmt.Sprintf("thread %s [%s] %s — %s", t.ID, t.Origin, t.Location(), stateLabel(t))}
	if t.From != "" {
		lines = append(lines, "split from "+t.From)
	}
	if b := t.Baseline; b != nil && b.SHA != nil && (t.Anchor == nil || t.Anchor.SHA == nil || *b.SHA != *t.Anchor.SHA) {
		lines = append(lines, fmt.Sprintf("written about %s at %.10s", b, *b.SHA))
	}
	for _, m := range t.Messages {
		visibility := "private"
		if m.IsRemote() {
			visibility = "public"
		}
		tag := m.Kind
		if m.Send != nil {
			tag = "send:" + m.Send.State
			if m.Send.RemoteID != nil {
				tag += fmt.Sprintf(" #%d", *m.Send.RemoteID)
			}
			if m.Send.Error != nil {
				tag += fmt.Sprintf(" (%s)", *m.Send.Error)
			}
		}
		lines = append(lines, "", fmt.Sprintf("  %s · %s · %s · %s · %s", m.Author, m.CreatedAt, tag, visibility, m.ID))
		for _, l := range strings.Split(m.Body, "\n") {
			lines = append(lines, strings.TrimRight("    "+l, " "))
		}
	}
	return strings.Join(lines, "\n")
}

// Commands

func cmdStatus(c *ctx) error {
	r, err := c.review()
	if err != nil {
		return err
	}
	meta, err := r.Meta()
	if err != nil {
		return err
	}
	threads, err := r.Threads()
	if err != nil {
		return err
	}
	counts := map[string]int{"threads": len(threads), "open": 0, "resolved": 0, "orphaned": 0,
		"waiting_on_agent": 0, "waiting_on_dev": 0, "queued": 0, "failed": 0}
	run, err := agent.Current(r)
	if err != nil {
		return err
	}
	verdicts := map[string]int{}
	for _, v := range model.Verdicts {
		verdicts[v] = 0
	}
	stages := map[string]int{}
	for _, s := range model.Stages {
		stages[s] = 0
	}
	for _, t := range threads {
		counts[t.Status]++
		stages[t.Stage(run.Pending(t))]++
		if v := t.Verdict(); v != "" {
			verdicts[v]++
		}
		if w := t.WaitingOn(); w != "" {
			counts["waiting_on_"+w]++
		}
		counts["queued"] += t.Sends("queued")
		counts["failed"] += t.Sends("failed")
	}
	data := map[string]any{
		"review": r.Key, "path": r.Path, "exists": r.Exists(), "agent": run,
		"base": meta.Base, "head": meta.Head, "pr": meta.PR, "session": meta.Session,
		"counts": counts, "stages": stages, "verdicts": verdicts,
	}
	spend := "-"
	if meta.Session != nil && meta.Session.Runs > 0 {
		spend = fmt.Sprintf("$%.2f over %d runs (last session %s)", meta.Session.Cost, meta.Session.Runs, meta.Session.ID)
	}
	text := strings.Join([]string{
		fmt.Sprintf("review   %s (%s)", store.DescribeReviewKey(r.Key), r.Key),
		"store    " + r.Path,
		fmt.Sprintf("threads  %d (%d open, %d resolved, %d orphaned)",
			counts["threads"], counts["open"], counts["resolved"], counts["orphaned"]),
		fmt.Sprintf("stages   %d on dev, %d on agent, %d ready to post, %d done",
			stages[model.StageDev], stages[model.StageAgent], stages[model.StageReady], stages[model.StageDone]),
		fmt.Sprintf("audited  %d addressed, %d need work", verdicts[model.VerdictAddressed], verdicts[model.VerdictNeedsWork]),
		fmt.Sprintf("sends    %d queued, %d failed", counts["queued"], counts["failed"]),
		"spend    " + spend,
		"agent    " + describeRun(run),
	}, "\n")
	return c.emit(data, text)
}

func cmdList(c *ctx) error {
	r, err := c.review()
	if err != nil {
		return err
	}
	all, err := r.Threads()
	if err != nil {
		return err
	}
	run, err := agent.Current(r)
	if err != nil {
		return err
	}
	path := ""
	if c.args.has("path") {
		if path, err = threads.NormalizePath(c.env.Cwd, r.RepoRoot, c.args.get("path")); err != nil {
			return err
		}
	}
	rows := []summary{}
	var text []string
	for _, t := range all {
		switch {
		case !c.args.has("all") && t.Status == "resolved":
		case c.args.has("waiting-on") && t.WaitingOn() != c.args.get("waiting-on"):
		case c.args.has("verdict") && t.Verdict() != c.args.get("verdict"):
		case c.args.has("origin") && t.Origin != c.args.get("origin"):
		case path != "" && (t.Anchor == nil || t.Anchor.Path != path):
		default:
			s := summarize(t, run)
			rows = append(rows, s)
			text = append(text, fmt.Sprintf("%s  %-6s %s  [%s]  %s", t.ID, t.Origin, t.Location(), stateLabel(t), s.FirstLine))
		}
	}
	return c.emit(rows, strings.Join(text, "\n"))
}

func cmdShow(c *ctx) error {
	r, err := c.review()
	if err != nil {
		return err
	}
	var threads []model.Thread
	switch {
	case c.args.has("all"):
		if threads, err = r.Threads(); err != nil {
			return err
		}
	case len(c.args.positional) == 1:
		t, err := r.Load(c.args.positional[0])
		if err != nil {
			return err
		}
		threads = []model.Thread{t}
	default:
		return errorf("show needs a THREAD or --all")
	}
	rendered := make([]string, len(threads))
	for i, t := range threads {
		rendered[i] = renderThread(t)
	}
	var data any = threads
	if !c.args.has("all") {
		data = threads[0]
	}
	return c.emit(data, strings.Join(rendered, "\n\n"))
}

func cmdNew(c *ctx) error {
	r, err := c.review()
	if err != nil {
		return err
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	fallback := "dev"
	if c.env.Agent {
		fallback = "agent"
	}
	as, err := c.author(fallback)
	if err != nil {
		return err
	}
	msg, err := model.MakeMessage(as, body, nil)
	if err != nil {
		return err
	}
	var anchor *model.Anchor
	switch {
	case c.args.has("path"):
		if !c.args.has("lines") {
			return errorf("--path needs --lines")
		}
		side := c.args.get("side")
		if side == "" {
			side = "new"
		}
		if anchor, err = threads.NewAnchor(r, c.env.Cwd, c.args.get("path"), side, c.args.get("lines")); err != nil {
			return err
		}
	case c.args.has("lines"):
		return errorf("--lines needs --path")
	}
	t, err := threads.Open(r, model.Thread{Origin: as, Anchor: anchor, Messages: []model.Message{msg}})
	if err != nil {
		return err
	}
	if msg.Kind != "send" || !c.args.has("now") {
		return c.emit(t, t.ID)
	}
	_, perr := postNew(c, r, t.ID, msg.ID)
	if t, err = r.Load(t.ID); err != nil {
		return err
	}
	if err := c.emit(t, t.ID); err != nil {
		return err
	}
	return perr
}

func cmdReply(c *ctx) error {
	id, err := c.onePositional("THREAD")
	if err != nil {
		return err
	}
	as, err := c.author("")
	if err != nil {
		return err
	}
	r, err := c.review()
	if err != nil {
		return err
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	var msg model.Message
	_, err = r.Update(id, func(t *model.Thread) error {
		var previous *model.Message
		if n := len(t.Messages); n > 0 {
			previous = &t.Messages[n-1]
		}
		m, err := model.MakeMessage(as, body, previous)
		if err != nil {
			return err
		}
		msg = m
		t.Messages = append(t.Messages, m)
		if as == "dev" {
			t.MarkRead()
		}
		if t.Status == "resolved" && m.Kind == "comment" {
			t.Status = "open"
		}
		return nil
	})
	if err != nil {
		return err
	}
	if msg.Kind != "send" {
		return c.emit(msg, msg.ID)
	}
	if !c.args.has("now") {
		return c.emit(msg, msg.ID+" "+msg.Send.State)
	}
	msg, perr := postNew(c, r, id, msg.ID)
	if msg.ID == "" {
		return perr
	}
	if err := c.emit(msg, msg.ID+" "+msg.Send.State); err != nil {
		return err
	}
	return perr
}

func setStatus(c *ctx, status string) error {
	id, err := c.onePositional("THREAD")
	if err != nil {
		return err
	}
	r, err := c.review()
	if err != nil {
		return err
	}
	t, err := r.Update(id, func(t *model.Thread) error {
		t.Status = status
		return nil
	})
	if err != nil {
		return err
	}
	return c.emit(summarize(t, nil), t.ID+" "+status)
}

func cmdClear(c *ctx) error {
	if len(c.args.positional) != 0 {
		return usageError{"clear takes no arguments"}
	}
	r, err := c.review()
	if err != nil {
		return err
	}
	if _, err := os.Stat(r.Path); errors.Is(err, fs.ErrNotExist) {
		return errorf("no review %s", r.Key)
	}
	if running, err := agent.Running(r); err != nil {
		return err
	} else if running {
		return errorf("the agent is running; revai agent cancel first")
	}
	if !c.args.has("yes") {
		if !c.env.StdinTTY {
			return errorf("pass --yes to clear without a terminal")
		}
		fmt.Fprintf(c.env.Stderr, "Delete review %s and all its threads? [y/N] ", r.Key)
		line, _ := bufio.NewReader(c.env.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			return errorf("not cleared")
		}
	}
	if err := r.Remove(); err != nil {
		return err
	}
	return c.emit(map[string]any{"cleared": r.Key}, "cleared "+r.Key)
}

func cmdContext(c *ctx) error {
	r, err := c.review()
	if err != nil {
		return err
	}
	if c.args.has("set") {
		body, err := c.body()
		if err != nil {
			return err
		}
		if strings.TrimSpace(body) == "" {
			return errorf("empty context")
		}
		if err := r.SetContext(strings.TrimRight(body, "\n") + "\n"); err != nil {
			return err
		}
		return c.emit(map[string]any{"path": r.ContextPath()}, "")
	}
	text, err := r.Context()
	if err != nil {
		return err
	}
	var data any
	if text != "" {
		data = text
	}
	return c.emit(map[string]any{"context": data}, strings.TrimRight(text, "\n"))
}

func cmdFocus(c *ctx) error {
	r, err := c.review()
	if err != nil {
		return err
	}
	switch {
	case c.args.has("set") && c.args.has("clear"):
		return usageError{"--set and --clear are exclusive"}
	case c.args.has("clear"):
		if err := r.SetFocus(""); err != nil {
			return err
		}
		return c.emit(map[string]any{"focus": nil}, "cleared the focus")
	case c.args.has("set"):
		body, err := c.body()
		if err != nil {
			return err
		}
		if strings.TrimSpace(body) == "" {
			return errorf("empty focus; use --clear to remove it")
		}
		if err := r.SetFocus(strings.TrimRight(body, "\n") + "\n"); err != nil {
			return err
		}
		return c.emit(map[string]any{"path": r.FocusPath()}, "")
	}
	text, err := r.Focus()
	if err != nil {
		return err
	}
	var data any
	if text != "" {
		data = text
	}
	return c.emit(map[string]any{"focus": data}, strings.TrimRight(text, "\n"))
}

func cmdAgent(c *ctx) error {
	what, err := c.onePositional("review, reply, audit, cancel or reset")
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
	case "review", "reply", "audit":
	default:
		return usageError{"expected review, reply, audit, cancel or reset"}
	}
	model := c.args.get("model")
	if model == "" {
		model = c.env.Model
	}
	out, err := agent.Run(r, agent.Request(what), agent.Options{Claude: c.env.Claude, Model: model, Effort: c.env.Effort, Environ: c.env.Environ})
	if err != nil {
		return err
	}
	var text []string
	switch {
	case out.Cancelled:
		text = append(text, "cancelled")
	case len(out.Runs) == 0 && what == "audit":
		text = append(text, "no threads to audit")
	case len(out.Runs) == 0:
		text = append(text, "no threads are waiting on the agent")
	}
	for _, res := range out.Runs {
		text = append(text, fmt.Sprintf("%s: %s ($%.2f, review total $%.2f)", res.Request, strings.TrimSpace(res.Result), res.Cost, res.TotalCost))
		if len(res.Opened) > 0 {
			text = append(text, "opened: "+strings.Join(res.Opened, " "))
		}
		for _, l := range []struct {
			name string
			ids  []string
		}{{"addressed", res.Addressed}, {"needs work", res.NeedsWork}, {"untouched", res.Untouched}} {
			if len(l.ids) > 0 {
				text = append(text, l.name+": "+strings.Join(l.ids, " "))
			}
		}
		if len(res.Unanswered) > 0 {
			text = append(text, "unanswered: "+strings.Join(res.Unanswered, " "))
		}
	}
	if len(out.Held) > 0 {
		text = append(text, "left to you, waiting on the agent or with unposted sends: "+strings.Join(out.Held, " "))
	}
	if err := c.emit(out, strings.Join(text, "\n")); err != nil {
		return err
	}
	for _, res := range out.Runs {
		if res.IsError {
			return errorf("agent reported an error: %s", res.Result)
		}
	}
	return nil
}

func describeRun(run *agent.State) string {
	if run == nil {
		return "idle"
	}
	return fmt.Sprintf("running %s since %s", run.Request, run.StartedAt)
}

func cmdRead(c *ctx) error {
	id, err := c.onePositional("THREAD")
	if err != nil {
		return err
	}
	r, err := c.review()
	if err != nil {
		return err
	}
	t, err := r.Update(id, func(t *model.Thread) error {
		t.MarkRead()
		return nil
	})
	if err != nil {
		return err
	}
	return c.emit(summarize(t, nil), t.ID+" read")
}

func cmdSync(c *ctx) error {
	r, err := c.review()
	if err != nil {
		return err
	}
	var remote *remoteReport
	if !c.args.has("local") {
		if remote, err = syncRemote(c, &r); err != nil {
			return err
		}
	}
	rep, err := reanchor.Local(r)
	if err != nil {
		return err
	}
	var text []string
	if remote != nil {
		text = append(text, remote.text()...)
	}
	for _, m := range rep.Moved {
		text = append(text, fmt.Sprintf("moved     %s  %s -> %s (%s)", m.ID, m.From, m.To, m.How))
	}
	for _, id := range rep.Restored {
		text = append(text, fmt.Sprintf("restored  %s", id))
	}
	for _, o := range rep.Orphaned {
		text = append(text, fmt.Sprintf("orphaned  %s  %s", o.ID, o.At))
	}
	text = append(text, fmt.Sprintf("local: %d moved, %d restored, %d orphaned, %d unchanged",
		len(rep.Moved), len(rep.Restored), len(rep.Orphaned), rep.Unchanged))
	audit, err := unaudited(r)
	if err != nil {
		return err
	}
	if audit != nil {
		text = append(text, audit.text()...)
	}
	return c.emit(map[string]any{"review": r.Key, "remote": remote, "local": rep, "audit": audit}, strings.Join(text, "\n"))
}

// auditReport says what `revai agent audit` has to do at the checked out
// commit.
type auditReport struct {
	Head string `json:"head"`
	// PRHead is the PR's latest commit; an audit needs it checked out.
	PRHead string `json:"pr_head"`
	// Threads are the ones on the PR not yet checked against Head.
	Threads []string `json:"threads"`
}

func (a auditReport) text() []string {
	switch {
	case a.Head != a.PRHead:
		return []string{fmt.Sprintf("warning: the checkout is at %.10s but the PR's latest commit is %.10s; "+
			"threads are placed on the checkout. Pull or push, then sync again", a.Head, a.PRHead)}
	case len(a.Threads) > 0:
		return []string{fmt.Sprintf("audit: %d threads on the PR not checked against %.10s; run `revai agent audit`",
			len(a.Threads), a.Head)}
	}
	return nil
}

// unaudited is nil when the review has no PR whose latest commit is known.
func unaudited(r store.Review) (*auditReport, error) {
	meta, err := r.Meta()
	if err != nil {
		return nil, err
	}
	head := gitx.HeadSHA(r.RepoRoot)
	if meta.PR == nil || meta.PR.Head == "" || head == nil {
		return nil, nil
	}
	all, err := r.Threads()
	if err != nil {
		return nil, err
	}
	rep := &auditReport{Head: *head, PRHead: meta.PR.Head, Threads: []string{}}
	for _, t := range all {
		if t.NeedsAudit(*head) {
			rep.Threads = append(rep.Threads, t.ID)
		}
	}
	return rep, nil
}
