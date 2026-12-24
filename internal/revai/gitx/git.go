// Package gitx wraps the git command line.
package gitx

import (
	"bytes"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type Error struct{ Msg string }

func (e Error) Error() string { return e.Msg }

func Git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = fmt.Sprintf("git %s failed: %v", strings.Join(args, " "), err)
		}
		return "", Error{msg}
	}
	return out.String(), nil
}

func Toplevel(dir string) (string, error) {
	out, err := Git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return filepath.Clean(strings.TrimSpace(out)), nil
}

func HeadSHA(dir string) *string {
	out, err := Git(dir, "rev-parse", "HEAD")
	if err != nil {
		return nil
	}
	s := strings.TrimSpace(out)
	return &s
}

// HasCommit reports whether rev names a commit in the local repository.
func HasCommit(dir, rev string) bool {
	_, err := Git(dir, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	return err == nil
}

func CurrentBranch(dir string) string {
	out, err := Git(dir, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func RemoteURL(dir string) string {
	out, err := Git(dir, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

var (
	urlRE = regexp.MustCompile(`^[a-z+]+://(?:[^@/]+@)?([^/:]+)(?::\d+)?/(.+)$`)
	scpRE = regexp.MustCompile(`^(?:[^@/]+@)?([^/:]+):(.+)$`)
)

// ParseRemote splits a remote URL into host, project and repo, accepting
// Bitbucket Data Center ssh and http forms including the `/scm/` prefix of
// http clone URLs.
func ParseRemote(url string) (host, project, repo string, err error) {
	url = strings.TrimSpace(url)
	m := urlRE.FindStringSubmatch(url)
	if m == nil {
		m = scpRE.FindStringSubmatch(url)
	}
	if m == nil {
		return "", "", "", Error{"unrecognised remote URL: " + url}
	}
	var parts []string
	for _, p := range strings.Split(strings.Trim(m[2], "/"), "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) > 0 && parts[0] == "scm" {
		parts = parts[1:]
	}
	if len(parts) < 2 {
		return "", "", "", Error{"remote URL has no project/repo: " + url}
	}
	project, repo = parts[len(parts)-2], strings.TrimSuffix(parts[len(parts)-1], ".git")
	return strings.ToLower(m[1]), strings.ToLower(project), strings.ToLower(repo), nil
}
