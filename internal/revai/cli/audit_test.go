package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ooshka/tooling/internal/revai/gitx"
)

// pushed commits the working tree as the PR's latest commit.
func (fb *fakeBitbucket) pushed(f *fixture, msg string) string {
	f.t.Helper()
	f.commitAll(msg)
	fb.head = *gitx.HeadSHA(f.repo)
	return fb.head
}

// remoteThread links a local thread to a comment on the PR, as posting does,
// without needing the server to know the diff.
func (f *fixture) remoteThread(comment int, body string, lines string) string {
	f.t.Helper()
	id := f.newThread(body, "--path", "m.go", "--lines", lines)
	r := f.obj(nil, "status")["path"].(string)
	f.editThread(r, id, func(t map[string]any) {
		t["remote"] = map[string]any{"comment_id": comment, "version": 0, "state": "open"}
		m := t["messages"].([]any)[0].(map[string]any)
		m["kind"], m["send"] = "send", map[string]any{"state": "posted", "remote_id": comment, "error": nil}
	})
	return id
}

func auditOut(discussion any, audits ...map[string]any) string {
	out, _ := json.Marshal(map[string]any{"session_id": "s1", "total_cost_usd": 0.1, "is_error": false, "result": "",
		"structured_output": map[string]any{"summary": "Audited.", "discussion": discussion, "audits": audits}})
	return string(out)
}

func verdict(thread, verdict string, fields ...string) map[string]any {
	v := map[string]any{"thread": thread, "verdict": verdict, "note": nil, "followup": nil, "path": nil, "lines": nil}
	for i := 0; i < len(fields); i += 2 {
		v[fields[i]] = fields[i+1]
	}
	return v
}

// newAuditFixture has a PR whose only comments are the local threads made by
// remoteThread, with m.go holding l1 to l12 at its latest commit.
func newAuditFixture(t *testing.T) (*fixture, *fakeBitbucket) {
	f := newFixture(t, testRemote)
	f.git("branch", "main")
	fb := newFakeBitbucket(t, f)
	fb.activities = nil
	f.writeLines("m.go", numbered(12))
	fb.pushed(f, "m")
	f.ok(nil, "sync")
	return f, fb
}

// onPR makes the server return a comment for each id.
func (fb *fakeBitbucket) onPR(ids ...int) {
	for _, id := range ids {
		fb.activities = append(fb.activities, map[string]any{"action": "COMMENTED", "commentAction": "ADDED",
			"comment": map[string]any{"id": float64(id), "version": 0.0, "text": "x", "createdDate": 1.0,
				"author": map[string]any{"name": "me"}, "comments": []any{}}})
	}
}

func rowOf(f *fixture, id string) map[string]any {
	for _, row := range f.list("--all") {
		if row["id"] == id {
			return row
		}
	}
	f.t.Fatalf("thread %s not listed", id)
	return nil
}

func TestSyncKeepsBaseline(t *testing.T) {
	f := newFixture(t, testRemote)
	f.writeLines("m.go", numbered(10))
	f.commitAll("m")
	first := *gitx.HeadSHA(f.repo)
	id := f.newThread("block", "--path", "m.go", "--lines", "4-6")
	eq(t, f.obj(nil, "show", id)["baseline"], nil)

	for _, edit := range []string{"l5 edited", "l5 edited again"} {
		lines := numbered(10)
		lines[4] = edit
		f.writeLines("m.go", insert(lines, 0, "top"))
		f.commitAll(edit)
		f.sync()
		th := f.obj(nil, "show", id)
		eq(t, th["anchor"].(map[string]any)["snippet"], "l4\n"+edit+"\nl6")
		eq(t, th["baseline"], map[string]any{"path": "m.go", "side": "new", "start": 4, "end": 6,
			"snippet": "l4\nl5\nl6", "sha": first})
	}
	contains(t, f.ok(nil, "show", id), "written about m.go:4-6 at "+first[:10])
}

func TestRemoteThreadKeepsBaseline(t *testing.T) {
	f := newFixture(t, testRemote)
	fb := newFakeBitbucket(t, f)
	f.ok(nil, "sync")
	before := f.obj(nil, "show", "bb609754")["anchor"]
	fb.comment(609754)["anchor"].(map[string]any)["line"] = 200.0
	f.ok(nil, "sync")
	th := f.obj(nil, "show", "bb609754")
	eq(t, th["baseline"], before)
	eq(t, th["anchor"].(map[string]any)["start"], 200)
}

func TestSyncReportsUnaudited(t *testing.T) {
	f, fb := newAuditFixture(t)
	fb.onPR(1)
	id := f.remoteThread(1, "on the PR", "5")
	f.newThread("private", "--path", "m.go", "--lines", "6")
	f.write("m.go", "changed\n")
	head := fb.pushed(f, "fix")
	audit := f.obj(nil, "sync")["audit"].(map[string]any)
	eq(t, audit, map[string]any{"head": head, "pr_head": head, "threads": []any{id}})
	contains(t, f.ok(nil, "sync"), "audit: 1 threads on the PR not checked against "+head[:10])

	f.write("m.go", "local only\n")
	f.commitAll("unpushed")
	contains(t, f.ok(nil, "sync"), "warning: the checkout is at ")
	contains(t, f.fails(nil, "agent", "audit"), "pull or push, run `revai sync`")
}

func TestPostedThreadIsCheckedAtItsCommit(t *testing.T) {
	f, _ := newAuditFixture(t)
	th := f.obj(in("! A general note."), "new", "--now")
	eq(t, th["audit"], map[string]any{"sha": *gitx.HeadSHA(f.repo)})
	eq(t, f.obj(nil, "sync")["audit"].(map[string]any)["threads"], []any{})
	contains(t, f.ok(nil, "agent", "audit"), "no threads to audit")
}

func TestAudit(t *testing.T) {
	f, fb := newAuditFixture(t)
	fb.onPR(1, 2, 3, 4, 5)
	fixed := f.remoteThread(1, "fix five", "5")
	short := f.remoteThread(2, "fix nine", "9")
	same := f.remoteThread(3, "fix one", "1")
	silent := f.remoteThread(4, "no explanation", "1")
	asked := f.remoteThread(5, "asked", "1")
	f.ok(in("agent, what about this?"), "reply", asked, "--as", "dev")
	private := f.newThread("private", "--path", "m.go", "--lines", "5")
	old := *gitx.HeadSHA(f.repo)

	lines := numbered(12)
	lines[4], lines[8] = "five fixed", "nine half fixed"
	f.writeLines("m.go", lines)
	head := fb.pushed(f, "address review")
	f.ok(nil, "sync")
	eq(t, rowOf(f, fixed)["status"], "orphaned")

	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, auditOut("## Decisions",
		verdict(fixed, "addressed", "note", "Before, l5. Now, five fixed.", "path", "m.go", "lines", "5"),
		verdict(short, "needs_work", "note", "Only half.", "followup", "Could you finish this?"),
		verdict(same, "untouched"),
		verdict(silent, "addressed"),
		verdict(private, "addressed", "note", "stray")))
	out := f.obj(nil, "agent", "audit")
	res := runs(out)[0]
	eq(t, []any{res["addressed"], res["needs_work"], res["untouched"], res["unanswered"], res["result"], res["discussion"]},
		[]any{[]any{fixed}, []any{short}, []any{same}, []any{silent}, "Audited.", true})
	eq(t, out["held"], []any{asked})

	text := readLog(t, log)
	contains(t, text, "<instructions>\n# revai audit")
	contains(t, text, "Bash(revai new:*)\nBash(revai reply:*)")
	contains(t, text, "## "+old[:10]+" to HEAD")
	contains(t, text, "address review")
	contains(t, text, "Written about m.go:5 at "+old[:10]+":\n\n```\nl5\n```")
	contains(t, text, "those lines are gone or rewritten")
	contains(t, text, "+five fixed")
	contains(t, text, "The file's diff since is under thread ")
	if strings.Contains(text, "## Thread "+private) || strings.Contains(text, "## Thread "+asked) {
		t.Fatal("audited a thread that is private or waiting on the agent")
	}

	row := rowOf(f, fixed)
	eq(t, []any{row["status"], row["stage"], row["verdict"], row["unread"]}, []any{"open", "dev", "addressed", true})
	th := f.obj(nil, "show", fixed)
	eq(t, []any{th["anchor"].(map[string]any)["snippet"], th["baseline"].(map[string]any)["snippet"]}, []any{"five fixed", "l5"})
	eq(t, th["audit"].(map[string]any)["sha"], head)
	eq(t, rowOf(f, same)["verdict"], nil)
	eq(t, rowOf(f, same)["messages"], 1)
	eq(t, len(f.list("--verdict", "addressed")), 1)
	eq(t, f.obj(nil, "status")["verdicts"], map[string]any{"addressed": 1, "needs_work": 1})
	contains(t, f.ok(nil, "list", "--verdict", "needs_work"), "waiting on dev, needs work]")

	// The follow-up is what a bare ! sends, and answering ends the verdict.
	eq(t, f.obj(in("!"), "reply", short, "--as", "dev")["body"], "Could you finish this?")
	eq(t, rowOf(f, short)["verdict"], nil)

	// Only the thread left unanswered is audited again at this commit.
	f.agentEnv(script, log, auditOut(nil, verdict(silent, "untouched")))
	eq(t, runs(f.obj(nil, "agent", "audit"))[0]["untouched"], []any{silent})
	contains(t, f.ok(nil, "agent", "audit"), "no threads to audit")

	// A verdict stands through a push that does not bear on it.
	f.write("other.go", "x\n")
	fb.pushed(f, "unrelated")
	f.ok(nil, "sync")
	f.agentEnv(script, log, auditOut(nil, verdict(fixed, "untouched")))
	out = f.obj(nil, "agent", "audit")
	eq(t, runs(out)[0]["untouched"], []any{fixed})
	contains(t, strings.Join(logRuns(t, log)[2:], ""), "Last checked against "+head[:10]+": addressed.")
	eq(t, rowOf(f, fixed)["verdict"], "addressed")
	f.ok(nil, "resolve", fixed)
	eq(t, rowOf(f, fixed)["verdict"], nil)
}

func TestAuditNeedsPullRequest(t *testing.T) {
	f := newFixture(t, testRemote)
	contains(t, f.fails(nil, "agent", "audit"), "run `revai sync` first")
}

// editThread changes a stored thread of the review at path.
func (f *fixture) editThread(path, id string, fn func(map[string]any)) {
	f.t.Helper()
	p := filepath.Join(path, "threads", id+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	var th map[string]any
	if err := json.Unmarshal(data, &th); err != nil {
		f.t.Fatal(err)
	}
	fn(th)
	if data, err = json.Marshal(th); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		f.t.Fatal(err)
	}
}
