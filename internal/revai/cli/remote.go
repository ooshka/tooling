package cli

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/ooshka/tooling/internal/revai/agent"
	"github.com/ooshka/tooling/internal/revai/bitbucket"
	"github.com/ooshka/tooling/internal/revai/gitx"
	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/post"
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

// newPoster connects to the review's pull request to post to it. With open
// set, a pull request that is no longer open is refused.
func newPoster(c *ctx, r store.Review, open bool) (*post.Poster, error) {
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
	return post.New(r, *meta.PR, bitbucket.Client{Base: base, Token: c.env.BitbucketToken}, project, repo, open)
}

// postNew publishes the send just added to a thread, after any earlier sends
// of that thread still waiting. When it cannot be posted the send is kept as
// failed with the reason, for `revai post` to retry.
func postNew(c *ctx, r store.Review, threadID, msgID string) (model.Message, error) {
	p, err := newPoster(c, r, true)
	if err == nil {
		_, err = p.Thread(r, threadID)
	}
	return post.Settle(r, threadID, msgID, err)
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
	results := []post.Result{}
	for _, t := range threads {
		if !t.Unposted() {
			continue
		}
		if dry {
			results = append(results, post.Plan(t)...)
			continue
		}
		res, err := p.Thread(r, t.ID)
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
	if err := c.emit(map[string]any{"pr": p.PR(), "dry_run": dry, "sends": results}, strings.Join(text, "\n")); err != nil {
		return err
	}
	if failed > 0 {
		return errorf("%d of %d sends failed", failed, len(results))
	}
	return nil
}
