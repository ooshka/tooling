// Package bitbucket reads pull requests and their comments from Bitbucket
// Data Center's REST API.
package bitbucket

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// EnvToken is the environment variable that holds the HTTP access token.
const EnvToken = "BITBUCKET_READ_TOKEN"

type Client struct {
	// Base is the server URL, e.g. http://bitbucket.example.com:7990.
	Base  string
	Token string
	HTTP  *http.Client
	// User, when set, receives the name of the user the token belongs to
	// with each response.
	User *string
}

type Error struct {
	Msg string
	// Status is the HTTP status of an error response, 0 for other failures.
	Status int
}

func (e Error) Error() string { return e.Msg }

// Refused reports whether err is the server turning a request down, so that
// the request had no effect. After any other failure it may have had one.
func Refused(err error) bool {
	var e Error
	return errors.As(err, &e) && e.Status >= 400 && e.Status < 500
}

type Ref struct {
	ID           string `json:"id"`
	DisplayID    string `json:"displayId"`
	LatestCommit string `json:"latestCommit"`
}

type PR struct {
	ID      int    `json:"id"`
	Version int    `json:"version"`
	Title   string `json:"title"`
	State   string `json:"state"`
	FromRef Ref    `json:"fromRef"`
	ToRef   Ref    `json:"toRef"`
	Links   struct {
		Self []struct {
			Href string `json:"href"`
		} `json:"self"`
	} `json:"links"`
}

func (p PR) URL() string {
	if len(p.Links.Self) > 0 {
		return p.Links.Self[0].Href
	}
	return ""
}

type User struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
}

// Anchor places an inline comment. FileType TO is the new side of the diff,
// FROM the old side. Orphaned means Bitbucket considers the comment outdated.
type Anchor struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	LineType string `json:"lineType"`
	FileType string `json:"fileType"`
	FromHash string `json:"fromHash"`
	ToHash   string `json:"toHash"`
	Orphaned bool   `json:"orphaned"`
}

type Comment struct {
	ID             int       `json:"id"`
	Version        int       `json:"version"`
	Text           string    `json:"text"`
	Author         User      `json:"author"`
	CreatedDate    int64     `json:"createdDate"`
	UpdatedDate    int64     `json:"updatedDate"`
	State          string    `json:"state"`
	Severity       string    `json:"severity"`
	ThreadResolved bool      `json:"threadResolved"`
	Anchor         *Anchor   `json:"anchor"`
	Comments       []Comment `json:"comments"`
}

// Created is the comment's creation time in UTC, RFC 3339.
func (c Comment) Created() string {
	return time.UnixMilli(c.CreatedDate).UTC().Format(time.RFC3339)
}

type page[T any] struct {
	Values        []T  `json:"values"`
	IsLastPage    bool `json:"isLastPage"`
	NextPageStart int  `json:"nextPageStart"`
}

func (c Client) do(method, path string, query url.Values, body []byte, out any) error {
	u := strings.TrimRight(c.Base, "/") + "/rest/api/1.0" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	httpc := c.HTTP
	if httpc == nil {
		httpc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return Error{Msg: "bitbucket: " + err.Error()}
	}
	defer resp.Body.Close()
	if name := resp.Header.Get("X-AUSERNAME"); name != "" && c.User != nil {
		// The header is URL-encoded.
		if *c.User, err = url.QueryUnescape(name); err != nil {
			*c.User = name
		}
	}
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		msg := strings.TrimSpace(string(respBody))
		if json.Unmarshal(respBody, &e) == nil && len(e.Errors) > 0 {
			msg = e.Errors[0].Message
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return Error{Msg: fmt.Sprintf("bitbucket: %s %s: %s", resp.Status, path, msg), Status: resp.StatusCode}
	}
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return Error{Msg: fmt.Sprintf("bitbucket: %s: %v", path, err)}
		}
	}
	return nil
}

func (c Client) get(path string, query url.Values, out any) error {
	return c.do(http.MethodGet, path, query, nil, out)
}

func repoPath(project, repo string) string {
	return "/projects/" + url.PathEscape(project) + "/repos/" + url.PathEscape(repo)
}

func getAll[T any](c Client, path string, query url.Values) ([]T, error) {
	var all []T
	start := 0
	for {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		q.Set("start", strconv.Itoa(start))
		q.Set("limit", "100")
		var p page[T]
		if err := c.get(path, q, &p); err != nil {
			return nil, err
		}
		all = append(all, p.Values...)
		if p.IsLastPage || len(p.Values) == 0 {
			return all, nil
		}
		start = p.NextPageStart
	}
}

// FindPR returns the pull request from branch, preferring an open one, then
// the most recently created; nil when there is none.
func (c Client) FindPR(project, repo, branch string) (*PR, error) {
	prs, err := getAll[PR](c, repoPath(project, repo)+"/pull-requests", url.Values{
		"at": {"refs/heads/" + branch}, "direction": {"OUTGOING"}, "state": {"ALL"}, "order": {"NEWEST"},
	})
	if err != nil || len(prs) == 0 {
		return nil, err
	}
	for _, p := range prs {
		if p.State == "OPEN" {
			return &p, nil
		}
	}
	return &prs[0], nil
}

func (c Client) PR(project, repo string, id int) (*PR, error) {
	var p PR
	if err := c.get(repoPath(project, repo)+"/pull-requests/"+strconv.Itoa(id), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Threads returns the root comments of a pull request, each with its replies
// nested, in the order they were made.
func (c Client) Threads(project, repo string, id int) ([]Comment, error) {
	type activity struct {
		Action        string   `json:"action"`
		CommentAction string   `json:"commentAction"`
		Comment       *Comment `json:"comment"`
		CommentAnchor *Anchor  `json:"commentAnchor"`
	}
	acts, err := getAll[activity](c, repoPath(project, repo)+"/pull-requests/"+strconv.Itoa(id)+"/activities", nil)
	if err != nil {
		return nil, err
	}
	var out []Comment
	for _, a := range acts {
		if a.Action != "COMMENTED" || a.CommentAction != "ADDED" || a.Comment == nil {
			continue
		}
		cm := *a.Comment
		if cm.Anchor == nil {
			cm.Anchor = a.CommentAnchor
		}
		out = append(out, cm)
	}
	// Activities come newest first, but not strictly.
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedDate < out[j].CreatedDate })
	return out, nil
}

// NewComment is a comment to post: a reply when Parent is set, otherwise a
// root comment, inline when Anchor is set.
type NewComment struct {
	Text   string     `json:"text"`
	Parent *ParentRef `json:"parent,omitempty"`
	Anchor *NewAnchor `json:"anchor,omitempty"`
}

type ParentRef struct {
	ID int `json:"id"`
}

// NewAnchor places a new inline comment. LineType is ADDED, REMOVED or
// CONTEXT and must match the line's role in the pull request's diff.
type NewAnchor struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	LineType string `json:"lineType"`
	FileType string `json:"fileType"`
	DiffType string `json:"diffType"`
}

// PostComment adds a comment to a pull request and returns it as created.
func (c Client) PostComment(project, repo string, prID int, nc NewComment) (*Comment, error) {
	body, err := json.Marshal(nc)
	if err != nil {
		return nil, err
	}
	var result Comment
	if err := c.do(http.MethodPost, repoPath(project, repo)+"/pull-requests/"+strconv.Itoa(prID)+"/comments", nil, body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// LineType reports how a line appears in the pull request's diff of path:
// ADDED or REMOVED when the change touches it, otherwise CONTEXT. Line is on
// the new side of the diff when fileType is TO and the old side when FROM.
func (c Client) LineType(project, repo string, prID int, path, fileType string, line int) (string, error) {
	var d struct {
		Diffs []struct {
			Hunks []struct {
				Segments []struct {
					Type  string `json:"type"`
					Lines []struct {
						Source      int `json:"source"`
						Destination int `json:"destination"`
					} `json:"lines"`
				} `json:"segments"`
			} `json:"hunks"`
		} `json:"diffs"`
	}
	p := repoPath(project, repo) + "/pull-requests/" + strconv.Itoa(prID) + "/diff/" + escapePath(path)
	if err := c.get(p, url.Values{"contextLines": {"0"}}, &d); err != nil {
		return "", err
	}
	for _, df := range d.Diffs {
		for _, h := range df.Hunks {
			for _, s := range h.Segments {
				for _, l := range s.Lines {
					switch {
					case fileType == "TO" && s.Type == "ADDED" && l.Destination == line,
						fileType == "FROM" && s.Type == "REMOVED" && l.Source == line:
						return s.Type, nil
					}
				}
			}
		}
	}
	return "CONTEXT", nil
}

func escapePath(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}
