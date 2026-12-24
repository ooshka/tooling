package cli

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/ooshka/tooling/internal/revai/agent"
	"github.com/ooshka/tooling/internal/revai/bitbucket"
	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/pull"
	"github.com/ooshka/tooling/internal/revai/store"
)

type remoteReport struct {
	PR *store.PR `json:"pr"`
	// Skipped says why the remote was not read.
	Skipped string `json:"skipped,omitempty"`
	// Renamed is the review's new key when it moved to its PR.
	Renamed string `json:"renamed,omitempty"`
	*pull.Report
}

func (r remoteReport) text() []string {
	switch {
	case r.Skipped != "":
		return []string{"remote: skipped, " + r.Skipped}
	case r.PR == nil:
		return []string{"remote: no pull request from this branch"}
	}
	out := []string{fmt.Sprintf("remote: PR %d %q (%s)", r.PR.ID, r.PR.Title, strings.ToLower(r.PR.State))}
	if r.Renamed != "" {
		out = append(out, "review renamed to "+r.Renamed)
	}
	return append(out, fmt.Sprintf("remote: %d added, %d updated, %d removed, %d unchanged",
		len(r.Added), len(r.Updated), len(r.Removed), r.Unchanged))
}

// bitbucketBase is the Bitbucket server URL for the repository: $BITBUCKET_URL,
// then the revai.bitbucketUrl git config, then the origin URL itself when it
// is an http(s) clone URL.
func bitbucketBase(c *ctx, root string) string {
	if c.env.BitbucketURL != "" {
		return c.env.BitbucketURL
	}
	if out, err := gitx.Git(root, "config", "--get", "revai.bitbucketUrl"); err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out)
	}
	u, err := url.Parse(gitx.RemoteURL(root))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// syncRemote reads the review's pull request and its comments into the
// store. The PR is the one recorded for the review or, failing that, the
// open PR from the review's branch; a branch review moves to the PR's key.
func syncRemote(c *ctx, r *store.Review) (*remoteReport, error) {
	base := bitbucketBase(c, r.RepoRoot)
	if base == "" {
		return &remoteReport{Skipped: "no Bitbucket server: set `git config revai.bitbucketUrl http://host:port` or $BITBUCKET_URL"}, nil
	}
	if c.env.BitbucketToken == "" {
		return nil, errorf("set $BITBUCKET_READ_TOKEN to read from Bitbucket")
	}
	_, project, repo, err := gitx.ParseRemote(gitx.RemoteURL(r.RepoRoot))
	if err != nil {
		return nil, err
	}
	var user string
	client := bitbucket.Client{Base: base, Token: c.env.BitbucketToken, User: &user}

	meta, err := r.Meta()
	if err != nil {
		return nil, err
	}
	var pr *bitbucket.PR
	switch {
	case meta.PR != nil:
		pr, err = client.PR(project, repo, meta.PR.ID)
	case strings.HasPrefix(r.Key, "pr-"):
		var id int
		if _, scanErr := fmt.Sscanf(r.Key, "pr-%d", &id); scanErr != nil {
			return nil, errorf("invalid review key %s", r.Key)
		}
		pr, err = client.PR(project, repo, id)
	case r.Branch != "":
		pr, err = client.FindPR(project, repo, r.Branch)
	}
	if err != nil {
		return nil, err
	}
	out := &remoteReport{}
	if pr == nil {
		return out, nil
	}

	key := fmt.Sprintf("pr-%d", pr.ID)
	if r.Key != key && strings.HasPrefix(r.Key, "branch-") {
		if run, err := agent.Current(*r); err != nil {
			return nil, err
		} else if run != nil {
			return nil, errorf("the agent is running; sync again when it finishes to move this review to %s", key)
		}
		next, err := r.Rename(key)
		if err != nil {
			return nil, err
		}
		*r, out.Renamed = next, key
		if meta, err = r.Meta(); err != nil {
			return nil, err
		}
	}

	roots, err := client.Threads(project, repo, pr.ID)
	if err != nil {
		return nil, err
	}
	rep, err := pull.Import(*r, roots, user)
	if err != nil {
		return nil, err
	}
	out.Report = &rep

	if meta, err = r.Meta(); err != nil {
		return nil, err
	}
	if meta.Branch == "" {
		meta.Branch = strings.TrimPrefix(pr.FromRef.ID, "refs/heads/")
	}
	meta.PR = &store.PR{ID: pr.ID, Title: pr.Title, State: pr.State, URL: pr.URL(),
		From: pr.FromRef.DisplayID, To: pr.ToRef.DisplayID, Head: pr.FromRef.LatestCommit, Synced: model.Now()}
	if err := r.SaveMeta(meta); err != nil {
		return nil, err
	}
	out.PR = meta.PR
	return out, nil
}

type postResult struct {
	Thread   string `json:"thread"`
	Message  string `json:"message"`
	Action   string `json:"action"` // reply | inline | general
	State    string `json:"state"`  // posted | failed | planned
	RemoteID *int   `json:"remote_id,omitempty"`
	Error    string `json:"error,omitempty"`
}

// poster posts sends to one open pull request.
type poster struct {
	client        bitbucket.Client
	project, repo string
	pr            *bitbucket.PR
	root          string
}

// newPoster finds the review's pull request and the credentials to post to
// it. With open set, a pull request that is no longer open is refused.
func newPoster(c *ctx, r store.Review, open bool) (*poster, error) {
	meta, err := r.Meta()
	if err != nil {
		return nil, err
	}
	if meta.PR == nil {
		return nil, errorf("this review has no pull request; run `revai sync` first")
	}
	base := bitbucketBase(c, r.RepoRoot)
	if base == "" {
		return nil, errorf("no Bitbucket server: set `git config revai.bitbucketUrl http://host:port` or $BITBUCKET_URL")
	}
	if c.env.BitbucketToken == "" {
		return nil, errorf("set $BITBUCKET_READ_TOKEN to post to Bitbucket")
	}
	_, project, repo, err := gitx.ParseRemote(gitx.RemoteURL(r.RepoRoot))
	if err != nil {
		return nil, err
	}
	client := bitbucket.Client{Base: base, Token: c.env.BitbucketToken}
	pr, err := client.PR(project, repo, meta.PR.ID)
	if err != nil {
		return nil, err
	}
	if open && pr.State != "OPEN" {
		return nil, errorf("PR %d is %s", pr.ID, strings.ToLower(pr.State))
	}
	return &poster{client: client, project: project, repo: repo, pr: pr, root: r.RepoRoot}, nil
}

// postThread publishes a thread's queued and failed sends in order: a send on
// a thread linked to a remote comment becomes a reply, the first send of any
// other thread starts a new comment, inline when the thread has an anchor. A
// failed send stops the rest of the thread so replies keep their order.
func (p *poster) postThread(r store.Review, id string) ([]postResult, error) {
	var results []postResult
	_, err := r.Update(id, func(t *model.Thread) error {
		results = nil
		for i := range t.Messages {
			m := &t.Messages[i]
			if !pendingSend(*m) {
				continue
			}
			res := postResult{Thread: t.ID, Message: m.ID, Action: postAction(*t, t.Remote != nil)}
			posted, err := postSend(p.client, p.project, p.repo, p.pr, p.root, *t, m.Body)
			if err != nil {
				msg := err.Error()
				m.Send.State, m.Send.Error = "failed", &msg
				res.State, res.Error = "failed", msg
				results = append(results, res)
				return nil
			}
			m.Send.State, m.Send.RemoteID, m.Send.Error = "posted", &posted.ID, nil
			if t.Remote == nil {
				t.Remote = &model.Remote{CommentID: posted.ID, Version: posted.Version, State: "open"}
				t.Audit = &model.Audit{SHA: p.pr.FromRef.LatestCommit}
				if t.Anchor != nil {
					b := *t.Anchor
					t.Baseline = &b
				}
			}
			res.State, res.RemoteID = "posted", &posted.ID
			results = append(results, res)
		}
		return nil
	})
	return results, err
}

func planThread(t model.Thread) []postResult {
	var results []postResult
	linked := t.Remote != nil
	for _, m := range t.Messages {
		if pendingSend(m) {
			results = append(results, postResult{Thread: t.ID, Message: m.ID, Action: postAction(t, linked), State: "planned"})
			linked = true
		}
	}
	return results
}

// postNew publishes the send just added to a thread, after any earlier sends
// of that thread still waiting. When it cannot be posted the send is kept as
// failed with the reason, for `revai post` to retry.
func postNew(c *ctx, r store.Review, threadID, msgID string) (model.Message, error) {
	p, err := newPoster(c, r, true)
	if err == nil {
		_, err = p.postThread(r, threadID)
	}
	t, terr := r.Update(threadID, func(t *model.Thread) error {
		for i := range t.Messages {
			m := &t.Messages[i]
			if m.ID == msgID && err != nil && m.Send.State == "queued" {
				msg := err.Error()
				m.Send.State, m.Send.Error = "failed", &msg
			}
		}
		return nil
	})
	if terr != nil {
		return model.Message{}, terr
	}
	for _, m := range t.Messages {
		if m.ID != msgID {
			continue
		}
		switch m.Send.State {
		case "posted":
			return m, nil
		case "failed":
			return m, errorf("not posted: %s; `revai post` retries", *m.Send.Error)
		}
		return m, errorf("not posted: an earlier send in this thread failed; `revai post` retries")
	}
	return model.Message{}, errorf("message %s not found", msgID)
}

// cmdPost publishes every queued and failed send of the review.
func cmdPost(c *ctx) error {
	r, err := c.review()
	if err != nil {
		return err
	}
	dry := c.args.has("dry-run")
	p, err := newPoster(c, r, !dry)
	if err != nil {
		return err
	}
	threads, err := r.Threads()
	if err != nil {
		return err
	}
	results := []postResult{}
	for _, t := range threads {
		if !hasPendingSend(t) {
			continue
		}
		if dry {
			results = append(results, planThread(t)...)
			continue
		}
		res, err := p.postThread(r, t.ID)
		if err != nil {
			return err
		}
		results = append(results, res...)
	}

	var text []string
	failed := 0
	for _, res := range results {
		line := fmt.Sprintf("%-7s %s/%s  %s", res.State, res.Thread, res.Message, res.Action)
		if res.RemoteID != nil {
			line += fmt.Sprintf(" #%d", *res.RemoteID)
		}
		if res.Error != "" {
			line += "  " + res.Error
			failed++
		}
		text = append(text, line)
	}
	if len(results) == 0 {
		text = append(text, "nothing to post")
	}
	if err := c.emit(map[string]any{"pr": p.pr.ID, "dry_run": dry, "sends": results}, strings.Join(text, "\n")); err != nil {
		return err
	}
	if failed > 0 {
		return errorf("%d of %d sends failed", failed, len(results))
	}
	return nil
}

func pendingSend(m model.Message) bool {
	return m.Send != nil && (m.Send.State == "queued" || m.Send.State == "failed")
}

func hasPendingSend(t model.Thread) bool {
	for _, m := range t.Messages {
		if pendingSend(m) {
			return true
		}
	}
	return false
}

func postAction(t model.Thread, linked bool) string {
	switch {
	case linked:
		return "reply"
	case t.Anchor != nil:
		return "inline"
	}
	return "general"
}

func postSend(client bitbucket.Client, project, repo string, pr *bitbucket.PR, root string, t model.Thread, text string) (*bitbucket.Comment, error) {
	nc := bitbucket.NewComment{Text: text}
	switch {
	case t.Remote != nil:
		nc.Parent = &bitbucket.ParentRef{ID: t.Remote.CommentID}
	case t.Status == "orphaned":
		return nil, errorf("the thread's lines are gone; re-anchor it before posting")
	case t.Anchor != nil:
		a, err := inlineAnchor(client, project, repo, pr, root, *t.Anchor)
		if err != nil {
			return nil, err
		}
		nc.Anchor = a
	}
	return client.PostComment(project, repo, pr.ID, nc)
}

// inlineAnchor places a local anchor on the pull request's diff. New-side
// line numbers come from the working tree, so the file there must match the
// PR's latest commit for them to point at the same lines on Bitbucket.
func inlineAnchor(client bitbucket.Client, project, repo string, pr *bitbucket.PR, root string, a model.Anchor) (*bitbucket.NewAnchor, error) {
	fileType := "TO"
	if a.Side == "old" {
		fileType = "FROM"
	} else if _, err := gitx.Git(root, "diff", "--quiet", pr.FromRef.LatestCommit, "--", a.Path); err != nil {
		return nil, errorf("%s differs from the PR's latest commit %.10s; push or fetch, then post", a.Path, pr.FromRef.LatestCommit)
	}
	lineType, err := client.LineType(project, repo, pr.ID, a.Path, fileType, a.End)
	if err != nil {
		return nil, err
	}
	return &bitbucket.NewAnchor{Path: a.Path, Line: a.End, LineType: lineType, FileType: fileType, DiffType: "EFFECTIVE"}, nil
}
