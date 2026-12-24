package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// fakeBitbucket serves PR 7332 of proj/widget from the bitbucket package's
// fixtures; tests edit the returned activities between syncs.
type fakeBitbucket struct {
	// mu is held for each request. An aborted request does not order the
	// handler before the test, so setLose takes it too.
	mu         sync.Mutex
	srv        *httptest.Server
	activities []map[string]any
	noPR       bool
	// head replaces the PR's latest commit when set.
	head string
	// target replaces the PR's target branch when set.
	target string
	// lose makes the server accept a comment without answering; refuse makes
	// it turn comments down.
	lose, refuse bool
	posts        []map[string]any
}

func newFakeBitbucket(t *testing.T, f *fixture) *fakeBitbucket {
	t.Helper()
	fb := &fakeBitbucket{}
	for _, name := range []string{"activities_7332_0.json", "activities_7332_1.json"} {
		var p struct{ Values []map[string]any }
		data, err := os.ReadFile(filepath.Join("..", "bitbucket", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &p); err != nil {
			t.Fatal(err)
		}
		fb.activities = append(fb.activities, p.Values...)
	}
	const repo = "/rest/api/1.0/projects/proj/repos/widget/pull-requests"
	fb.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		defer fb.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"errors":[{"message":"Authentication failed."}]}`))
			return
		}
		w.Header().Set("X-AUSERNAME", "me")
		switch r.URL.Path {
		case repo:
			if fb.noPR || r.URL.Query().Get("at") != "refs/heads/feature/example" {
				w.Write([]byte(`{"values":[],"isLastPage":true}`))
				return
			}
			http.ServeFile(w, r, filepath.Join("..", "bitbucket", "testdata", "find_7332.json"))
		case repo + "/7332":
			data, err := os.ReadFile(filepath.Join("..", "bitbucket", "testdata", "pr_7332.json"))
			if err != nil {
				t.Error(err)
			}
			if fb.head != "" {
				data = bytes.ReplaceAll(data, []byte("32cede47470a04c54eb35f655190cc8c43985a4d"), []byte(fb.head))
			}
			if fb.target != "" {
				var pr map[string]any
				json.Unmarshal(data, &pr)
				pr["toRef"].(map[string]any)["displayId"] = fb.target
				data, _ = json.Marshal(pr)
			}
			w.Write(data)
		case repo + "/7332/diff/m.go":
			w.Write([]byte(`{"diffs":[{"hunks":[{"segments":[{"type":"ADDED","lines":[{"source":0,"destination":3}]}]}]}]}`))
		case repo + "/7332/comments":
			if fb.refuse {
				w.WriteHeader(http.StatusConflict)
				return
			}
			var nc map[string]any
			json.NewDecoder(r.Body).Decode(&nc)
			fb.posts = append(fb.posts, nc)
			c := map[string]any{"id": float64(990000 + len(fb.posts)), "version": 0.0, "text": nc["text"],
				"createdDate": 4102444800000.0, "author": map[string]any{"name": "me"}, "comments": []any{}, "anchor": nc["anchor"]}
			if parent, ok := nc["parent"].(map[string]any); ok {
				p := fb.comment(int(parent["id"].(float64)))
				p["comments"] = append(p["comments"].([]any), c)
			} else {
				fb.activities = append(fb.activities, map[string]any{"action": "COMMENTED", "commentAction": "ADDED", "comment": c})
			}
			if fb.lose {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(c)
		case repo + "/7332/activities":
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			end := min(start+100, len(fb.activities))
			json.NewEncoder(w).Encode(map[string]any{
				"values": fb.activities[start:end], "isLastPage": end == len(fb.activities), "nextPageStart": end,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fb.srv.Close)
	f.bitbucketURL, f.bitbucketToken = fb.srv.URL, "secret"
	f.git("checkout", "-qb", "feature/example")
	return fb
}

func (fb *fakeBitbucket) setLose(lose bool) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.lose = lose
}

// comment finds the root comment with id, or the reply with id under it.
func (fb *fakeBitbucket) comment(id int) map[string]any {
	var find func(c map[string]any) map[string]any
	find = func(c map[string]any) map[string]any {
		if int(c["id"].(float64)) == id {
			return c
		}
		for _, r := range c["comments"].([]any) {
			if hit := find(r.(map[string]any)); hit != nil {
				return hit
			}
		}
		return nil
	}
	for _, a := range fb.activities {
		if c, ok := a["comment"].(map[string]any); ok {
			if hit := find(c); hit != nil {
				return hit
			}
		}
	}
	return nil
}

func (fb *fakeBitbucket) removeRoot(id int) {
	for i, a := range fb.activities {
		if c, ok := a["comment"].(map[string]any); ok && int(c["id"].(float64)) == id {
			fb.activities = append(fb.activities[:i], fb.activities[i+1:]...)
			return
		}
	}
}

func (f *fixture) remoteSync() map[string]any {
	f.t.Helper()
	return f.obj(nil, "sync")["remote"].(map[string]any)
}

func TestSyncImportsPullRequest(t *testing.T) {
	f := newFixture(t, testRemote)
	newFakeBitbucket(t, f)
	out := f.obj(nil, "sync")
	eq(t, out["review"], "pr-7332")
	remote := out["remote"].(map[string]any)
	eq(t, remote["renamed"], "pr-7332")
	pr := remote["pr"].(map[string]any)
	eq(t, []any{pr["id"], pr["title"], pr["state"], pr["from"], pr["to"]},
		[]any{7332, "Example change", "OPEN", "feature/example", "main"})
	eq(t, []any{len(remote["added"].([]any)), remote["unchanged"]}, []any{51, 0})

	// The branch now resolves to its PR review.
	eq(t, f.obj(nil, "status")["review"], "pr-7332")
	threads := f.list("--all")
	eq(t, len(threads), 51)
	counts := map[string]int{}
	for _, th := range threads {
		eq(t, th["origin"], "remote")
		counts[th["status"].(string)]++
		if th["unread"] == true {
			counts["unread"]++
		}
		if a, ok := th["anchor"].(map[string]any); ok {
			counts[a["side"].(string)]++
		}
		if th["remote"].(map[string]any)["outdated"] == true {
			counts["outdated"]++
		}
	}
	eq(t, counts, map[string]int{"open": 49, "resolved": 2, "unread": 51, "new": 16, "old": 2, "outdated": 14})

	th := f.obj(nil, "show", "bb609754")
	eq(t, th["anchor"], map[string]any{"path": "src/file6.kt", "side": "old", "start": 145, "end": 145,
		"snippet": nil, "sha": "2e89885d02b44a405be29fa61b998a61bc72f5d9"})
	msgs := th["messages"].([]any)
	eq(t, len(msgs), 2)
	eq(t, msgs[1].(map[string]any)["id"], "bb610852")
	contains(t, msgs[0].(map[string]any)["author"].(string), "remote:user")

	again := f.remoteSync()
	eq(t, []any{again["added"], again["updated"], again["removed"], again["unchanged"], again["renamed"]},
		[]any{[]any{}, []any{}, []any{}, 51, nil})
}

func TestSyncMergesChangesWithPrivateDiscussion(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	f.ok(nil, "sync")
	f.ok(nil, "read", "bb609754")
	f.ok(in("Do we agree with this?"), "reply", "bb609754", "--as", "dev")
	f.ok(in("Mostly."), "reply", "bb609754", "--as", "agent")

	// On Bitbucket: an edit, a new nested reply, a resolution and a deletion.
	root := fb.comment(609754)
	root["text"], root["version"] = "Edited root.", 1.0
	reply := fb.comment(610852)
	reply["comments"] = []any{map[string]any{
		"id": 999001.0, "version": 0.0, "text": "Late reply.", "createdDate": 4102444800000.0,
		"author": map[string]any{"name": "user9"}, "comments": []any{},
	}}
	root["threadResolved"] = true
	fb.removeRoot(620109)

	remote := f.remoteSync()
	eq(t, []any{remote["added"], remote["updated"], remote["removed"]},
		[]any{[]any{}, []any{"bb609754"}, []any{"bb620109"}})
	if code, _, _ := f.run(nil, "show", "bb620109"); code == 0 {
		t.Fatal("a thread whose comment was deleted, with no private messages, should be gone")
	}

	th := f.obj(nil, "show", "bb609754")
	var bodies []any
	for _, m := range th["messages"].([]any) {
		bodies = append(bodies, m.(map[string]any)["body"])
	}
	eq(t, bodies[0], "Edited root.")
	eq(t, bodies[2:], []any{"Do we agree with this?", "Mostly.", "Late reply."})
	eq(t, th["status"], "resolved")
	eq(t, th["remote"].(map[string]any)["version"], 1)
	for _, row := range f.list("--all") {
		if row["id"] == "bb609754" {
			eq(t, row["unread"], true)
		}
	}
}

func TestSyncKeepsPrivateMessagesOfDeletedComments(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	f.ok(nil, "sync")
	f.ok(in("note to self"), "reply", "bb609754", "--as", "dev")
	fb.removeRoot(609754)
	eq(t, f.remoteSync()["removed"], []any{"bb609754"})
	th := f.obj(nil, "show", "bb609754")
	eq(t, []any{th["status"], th["remote"], len(th["messages"].([]any))}, []any{"orphaned", nil, 1})
}

func TestSyncAttachesRepliesToPostedLocalThread(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	f.ok(nil, "sync")
	id := f.newThread("! Please fix the loop", "--now")
	root := fb.comment(990001)
	root["comments"] = append(root["comments"].([]any), map[string]any{
		"id": 990100.0, "version": 0.0, "text": "Done.", "createdDate": 4102444900000.0,
		"author": map[string]any{"name": "author"}, "comments": []any{},
	})

	remote := f.remoteSync()
	eq(t, remote["updated"], []any{id})
	eq(t, len(f.list("--all")), 52)
	msgs := f.obj(nil, "show", id)["messages"].([]any)
	eq(t, len(msgs), 2)
	eq(t, []any{msgs[1].(map[string]any)["author"], msgs[1].(map[string]any)["body"]}, []any{"remote:author", "Done."})
}

func TestSyncWithoutPullRequestOrServer(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	fb.noPR = true
	out := f.obj(nil, "sync")
	eq(t, []any{out["review"], out["remote"].(map[string]any)["pr"]}, []any{"branch-feature%2Fexample", nil})
	contains(t, f.ok(nil, "sync"), "remote: no pull request from this branch")

	f.bitbucketURL = ""
	contains(t, f.obj(nil, "sync")["remote"].(map[string]any)["skipped"].(string), "revai.bitbucketUrl")
	f.git("config", "revai.bitbucketUrl", fb.srv.URL)
	eq(t, f.obj(nil, "sync")["remote"].(map[string]any)["skipped"], nil)

	eq(t, f.obj(nil, "sync", "--local")["remote"], nil)
	f.bitbucketToken = ""
	contains(t, f.fails(nil, "sync"), "BITBUCKET_READ_TOKEN")
	f.bitbucketToken = "wrong"
	contains(t, f.fails(nil, "sync"), "Authentication failed.")
}

func TestPRReviewByNumber(t *testing.T) {
	f := newFixture(t, testRemote)
	newFakeBitbucket(t, f)
	f.git("checkout", "-q", "feature/x")
	out := f.obj(nil, "sync", "--review", "7332")
	eq(t, []any{out["review"], len(out["remote"].(map[string]any)["added"].([]any))}, []any{"pr-7332", 51})
	eq(t, f.obj(nil, "status")["review"], "branch-feature%2Fx")
	f.git("checkout", "-q", "feature/example")
	eq(t, f.obj(nil, "status")["review"], "pr-7332")
}

func TestSendsQueueUntilPosted(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	f.ok(nil, "sync")

	reply := f.obj(in("! Agreed, fixing."), "reply", "bb609754", "--as", "dev")
	eq(t, reply["send"].(map[string]any)["state"], "queued")
	general := f.obj(in("! A general note."), "new")
	f.ok(in("! And a follow-up."), "reply", general["id"].(string), "--as", "dev")
	eq(t, len(fb.posts), 0)
	eq(t, f.obj(nil, "status")["counts"].(map[string]any)["queued"], 3.0)

	sends := f.obj(nil, "post")["sends"].([]any)
	eq(t, len(sends), 3)
	eq(t, len(fb.posts), 3)
	eq(t, f.obj(nil, "status")["counts"].(map[string]any)["queued"], 0.0)
	parents := map[any]bool{}
	for _, p := range fb.posts {
		parents[fmt.Sprint(p["parent"])] = true
	}
	eq(t, parents[fmt.Sprint(map[string]any{"id": 609754.0})], true)
	general = f.obj(nil, "show", general["id"].(string))
	eq(t, parents[fmt.Sprint(map[string]any{"id": general["remote"].(map[string]any)["comment_id"]})], true)

	again := f.remoteSync()
	eq(t, []any{again["added"], again["removed"]}, []any{[]any{}, []any{}})
	eq(t, len(f.obj(nil, "show", general["id"].(string))["messages"].([]any)), 2)
	eq(t, len(f.obj(nil, "show", "bb609754")["messages"].([]any)), 3)
}

func TestSendNowPostsWhenSaved(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	f.ok(nil, "sync")

	reply := f.obj(in("! Agreed, fixing."), "reply", "bb609754", "--as", "dev", "--now")
	eq(t, []any{reply["send"].(map[string]any)["state"], reply["send"].(map[string]any)["remote_id"]}, []any{"posted", 990001.0})
	eq(t, fb.posts[0]["parent"], map[string]any{"id": 609754.0})

	general := f.obj(in("! A general note."), "new", "--now")
	eq(t, general["remote"].(map[string]any)["comment_id"], 990002.0)
	eq(t, len(fb.posts), 2)

}

func TestFailedSendKeepsThreadOrderUntilRetried(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	f.ok(nil, "sync")
	f.write("a.txt", "one\n")
	f.git("add", "a.txt")
	f.git("commit", "-qm", "a")
	// The fake PR's latest commit is not in the local repository.
	th := f.unposted(in("! On a line."), "new", "--path", "a.txt", "--lines", "1", "--now")
	id := th["id"].(string)
	contains(t, th["messages"].([]any)[0].(map[string]any)["send"].(map[string]any)["error"].(string), "push or fetch")

	m := f.unposted(in("! Second."), "reply", id, "--as", "dev", "--now")
	eq(t, m["send"].(map[string]any)["state"], "queued")
	eq(t, len(fb.posts), 0)

	dry := f.obj(nil, "post", "--dry-run")["sends"].([]any)
	eq(t, len(dry), 2)
	eq(t, []any{dry[0].(map[string]any)["action"], dry[1].(map[string]any)["action"]}, []any{"inline", "reply"})

	f.fails(nil, "post")
	eq(t, len(fb.posts), 0)
	eq(t, f.obj(nil, "status")["counts"].(map[string]any)["failed"], 1.0)
}

func TestPostInline(t *testing.T) {
	f, fb := newAuditFixture(t)
	f.ok(in("! Added."), "new", "--path", "m.go", "--lines", "2-3", "--now")
	f.ok(in("! Context."), "new", "--path", "m.go", "--lines", "5", "--now")
	anchor := func(line int, kind string) map[string]any {
		return map[string]any{"path": "m.go", "line": line, "lineType": kind, "fileType": "TO", "diffType": "EFFECTIVE"}
	}
	eq(t, []any{fb.posts[0]["anchor"], fb.posts[1]["anchor"]}, []any{anchor(3, "ADDED"), anchor(5, "CONTEXT")})
}

func TestPostDoesNotRepeatAnAcceptedComment(t *testing.T) {
	for _, syncBetween := range []bool{false, true} {
		f, fb := newAuditFixture(t)
		id := f.newThread("! Inline.", "--path", "m.go", "--lines", "3")
		f.ok(in("! Reply."), "reply", id, "--as", "dev")
		send := func(i int) map[string]any {
			return f.obj(nil, "show", id)["messages"].([]any)[i].(map[string]any)["send"].(map[string]any)
		}
		retry := func() {
			fb.setLose(true)
			f.fails(nil, "post")
			fb.setLose(false)
			if syncBetween {
				f.ok(nil, "sync")
			}
		}
		retry()
		eq(t, []any{send(0)["state"], send(0)["unconfirmed"], send(1)["state"]}, []any{"failed", true, "queued"})
		retry()
		eq(t, []any{send(0)["state"], send(0)["remote_id"], send(0)["unconfirmed"]}, []any{"posted", 990001.0, nil})
		f.ok(nil, "post")
		eq(t, []any{send(1)["state"], send(1)["remote_id"]}, []any{"posted", 990002.0})
		eq(t, len(fb.posts), 2)

		f.ok(nil, "sync")
		eq(t, len(f.list("--all")), 1)
		eq(t, len(f.obj(nil, "show", id)["messages"].([]any)), 2)
	}
}

func TestUnqueueLeavesWhatMayBeOnThePR(t *testing.T) {
	f, fb := newAuditFixture(t)
	id := f.newThread("! Note.")
	fb.setLose(true)
	f.fails(nil, "post")
	fb.setLose(false)
	contains(t, f.fails(nil, "unqueue", id), "may already be on the PR")
	f.ok(nil, "post")
	contains(t, f.fails(nil, "unqueue", id), "no unposted send")
}

func TestUnqueueTakesBackARefusedSend(t *testing.T) {
	f, fb := newAuditFixture(t)
	id := f.newThread("! Note.")
	fb.refuse = true
	f.fails(nil, "post")
	f.ok(nil, "unqueue", id)
	eq(t, f.obj(nil, "status")["counts"].(map[string]any)["failed"], 0.0)
}

func TestPostRepeatsARefusedComment(t *testing.T) {
	f, fb := newAuditFixture(t)
	id := f.newThread("! Note.")
	fb.refuse = true
	f.fails(nil, "post")
	send := f.obj(nil, "show", id)["messages"].([]any)[0].(map[string]any)["send"].(map[string]any)
	eq(t, []any{send["state"], send["unconfirmed"]}, []any{"failed", nil})
	fb.refuse = false
	f.ok(nil, "post")
	eq(t, len(fb.posts), 1)
}

func TestPostIgnoresOlderAndOtherPeoplesCopies(t *testing.T) {
	f, fb := newAuditFixture(t)
	f.newThread("! Note.")
	fb.setLose(true)
	f.fails(nil, "post")
	fb.setLose(false)
	accepted := fb.comment(990001)
	accepted["createdDate"] = 1.0
	other := map[string]any{"id": 5.0, "version": 0.0, "text": "Note.", "createdDate": 4102444800000.0,
		"author": map[string]any{"name": "sam"}, "comments": []any{}}
	fb.activities = append(fb.activities, map[string]any{"action": "COMMENTED", "commentAction": "ADDED", "comment": other})
	f.ok(nil, "post")
	eq(t, len(fb.posts), 2)
}

func TestSyncOwnCommentsWaitOnNobody(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	comment := func(id int, author string) map[string]any {
		return map[string]any{"id": float64(id), "version": 0.0, "text": "x", "createdDate": 4102444800000.0 + float64(id),
			"author": map[string]any{"name": author}, "comments": []any{}}
	}
	mine := comment(5, "me")
	fb.activities = []map[string]any{
		{"action": "COMMENTED", "commentAction": "ADDED", "comment": mine},
		{"action": "COMMENTED", "commentAction": "ADDED", "comment": comment(6, "sam")},
	}
	state := func() map[string]any {
		f.ok(nil, "sync")
		out := map[string]any{}
		for _, row := range f.list() {
			out[row["id"].(string)] = []any{row["stage"], row["unread"]}
		}
		return out
	}
	eq(t, state(), map[string]any{"bb5": []any{"done", false}, "bb6": []any{"dev", true}})
	mine["comments"] = []any{comment(7, "sam")}
	eq(t, state()["bb5"], []any{"dev", true})
}
