package bitbucket

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
)

// fixtureServer serves the recorded PR 7332 of PROJ/widget, paging the
// activities as Bitbucket does.
func fixtureServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var values []json.RawMessage
	for _, f := range []string{"testdata/activities_7332_0.json", "testdata/activities_7332_1.json"} {
		var p struct{ Values []json.RawMessage }
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		json.Unmarshal(data, &p)
		values = append(values, p.Values...)
	}
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path+"?"+r.URL.RawQuery)
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"errors":[{"message":"Authentication failed."}]}`))
			return
		}
		const repo = "/rest/api/1.0/projects/proj/repos/widget/pull-requests"
		switch {
		case r.URL.Path == repo && r.URL.Query().Get("at") == "refs/heads/feature/example":
			http.ServeFile(w, r, "testdata/find_7332.json")
		case r.URL.Path == repo:
			w.Write([]byte(`{"values":[],"isLastPage":true}`))
		case r.URL.Path == repo+"/7332":
			http.ServeFile(w, r, "testdata/pr_7332.json")
		case r.URL.Path == repo+"/7332/activities":
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			end := min(start+limit, len(values))
			json.NewEncoder(w).Encode(map[string]any{
				"values": values[start:end], "isLastPage": end == len(values), "nextPageStart": end, "start": start,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"errors":[{"message":"Repository proj/nope does not exist."}]}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func TestFindPR(t *testing.T) {
	srv, _ := fixtureServer(t)
	c := Client{Base: srv.URL, Token: "secret"}
	pr, err := c.FindPR("proj", "widget", "feature/example")
	if err != nil || pr == nil || pr.ID != 7332 || pr.State != "OPEN" || pr.ToRef.DisplayID != "main" {
		t.Fatalf("got %+v, %v", pr, err)
	}
	if !strings.HasSuffix(pr.URL(), "/pull-requests/7332") {
		t.Fatalf("url %q", pr.URL())
	}
	if pr, err := c.FindPR("proj", "widget", "other"); pr != nil || err != nil {
		t.Fatalf("got %+v, %v", pr, err)
	}
}

func TestThreads(t *testing.T) {
	srv, requests := fixtureServer(t)
	c := Client{Base: srv.URL, Token: "secret"}
	roots, err := c.Threads("proj", "widget", 7332)
	if err != nil {
		t.Fatal(err)
	}
	if len(*requests) != 2 {
		t.Fatalf("expected two pages, got %v", *requests)
	}
	inline, replies := 0, 0
	for i, r := range roots {
		if r.Anchor != nil {
			inline++
		}
		replies += len(r.Comments)
		if i > 0 && r.CreatedDate < roots[i-1].CreatedDate {
			t.Fatal("threads are not oldest first")
		}
	}
	if len(roots) != 51 || inline != 18 || replies != 3 {
		t.Fatalf("got %d threads, %d inline, %d replies", len(roots), inline, replies)
	}
	if roots[0].Created() == "" || !strings.HasSuffix(roots[0].Created(), "Z") {
		t.Fatalf("created %q", roots[0].Created())
	}
}

func TestErrors(t *testing.T) {
	srv, _ := fixtureServer(t)
	_, err := Client{Base: srv.URL, Token: "wrong"}.PR("proj", "widget", 7332)
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "Authentication failed.") {
		t.Fatalf("got %v", err)
	}
	_, err = Client{Base: srv.URL, Token: "secret"}.PR("proj", "nope", 1)
	if err == nil || !strings.Contains(err.Error(), "Repository proj/nope does not exist.") {
		t.Fatalf("got %v", err)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	_, err = Client{Base: closed.URL, Token: "secret"}.PR("proj", "widget", 1)
	if err == nil || !strings.HasPrefix(err.Error(), "bitbucket: ") {
		t.Fatalf("got %v", err)
	}
}
