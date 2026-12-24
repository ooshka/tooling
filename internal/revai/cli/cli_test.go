package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const testRemote = "ssh://git@bitbucket.example.com:7999/PROJ/widget.git"

// fixture is a fresh git repository and data directory.
type fixture struct {
	t    *testing.T
	tmp  string
	repo string
	data string
	cwd  string
	// Fields copied into the Env of every run.
	agent   bool
	review  string
	claude  string
	environ []string
	// Bitbucket server and token for sync.
	bitbucketURL, bitbucketToken string
}

func newFixture(t *testing.T, remote string) *fixture {
	t.Helper()
	tmp := t.TempDir()
	f := &fixture{t: t, tmp: tmp, repo: filepath.Join(tmp, "repo"), data: filepath.Join(tmp, "data")}
	f.cwd = f.repo
	if err := os.MkdirAll(f.repo, 0o755); err != nil {
		t.Fatal(err)
	}
	f.git("init", "-q", "-b", "feature/x")
	f.git("config", "user.email", "t@example.com")
	f.git("config", "user.name", "T")
	if remote != "" {
		f.git("remote", "add", "origin", remote)
	}
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		b.WriteString("line " + strconv.Itoa(i) + "\n")
	}
	f.write("app.py", b.String())
	f.git("add", ".")
	f.git("commit", "-q", "-m", "init")
	return f
}

func (f *fixture) write(rel, content string) {
	p := filepath.Join(f.repo, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) git(args ...string) {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.repo
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// run invokes the CLI; a nil stdin behaves like a terminal.
func (f *fixture) run(stdin *string, argv ...string) (int, string, string) {
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Cwd: f.cwd, DataHome: f.data, StdinTTY: stdin == nil,
		Agent: f.agent, Review: f.review, Claude: f.claude, Environ: f.environ,
		BitbucketURL: f.bitbucketURL, BitbucketToken: f.bitbucketToken}
	if stdin != nil {
		env.Stdin = strings.NewReader(*stdin)
	}
	code := Main(argv, env)
	return code, out.String(), errb.String()
}

func in(s string) *string { return &s }

func (f *fixture) ok(stdin *string, argv ...string) string {
	f.t.Helper()
	code, out, errs := f.run(stdin, argv...)
	if code != 0 {
		f.t.Fatalf("revai %v exited %d: %s", argv, code, errs)
	}
	return out
}

func (f *fixture) okJSON(stdin *string, argv ...string) any {
	f.t.Helper()
	var v any
	out := f.ok(stdin, append(argv, "--json")...)
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		f.t.Fatalf("invalid JSON %q: %v", out, err)
	}
	return v
}

func (f *fixture) obj(stdin *string, argv ...string) map[string]any {
	f.t.Helper()
	return f.okJSON(stdin, argv...).(map[string]any)
}

func (f *fixture) list(argv ...string) []map[string]any {
	f.t.Helper()
	var out []map[string]any
	for _, v := range f.okJSON(nil, append([]string{"list"}, argv...)...).([]any) {
		out = append(out, v.(map[string]any))
	}
	return out
}

func (f *fixture) fails(stdin *string, argv ...string) string {
	f.t.Helper()
	code, out, errs := f.run(stdin, argv...)
	if code == 0 {
		f.t.Fatalf("revai %v succeeded: %s", argv, out)
	}
	return errs
}

// unposted runs a command that saves a send it cannot post, returning its
// JSON output.
func (f *fixture) unposted(stdin *string, argv ...string) map[string]any {
	f.t.Helper()
	code, out, errs := f.run(stdin, append(argv, "--json")...)
	if code != 1 {
		f.t.Fatalf("revai %v exited %d, want 1: %s", argv, code, errs)
	}
	contains(f.t, errs, "not posted")
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		f.t.Fatalf("invalid JSON %q: %v", out, err)
	}
	return v
}

func (f *fixture) newThread(body string, argv ...string) string {
	f.t.Helper()
	return f.obj(in(body), append([]string{"new"}, argv...)...)["id"].(string)
}

func eq(t *testing.T, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Fatalf("got %s, want %s", g, w)
	}
}

func contains(t *testing.T, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Fatalf("%q does not contain %q", s, sub)
	}
}

const reviewDir = "revai/bitbucket.example.com/proj/widget/branch-feature%2Fx"

func TestStatusPathFromRemoteAndBranch(t *testing.T) {
	f := newFixture(t, testRemote)
	s := f.obj(nil, "status")
	eq(t, s["review"], "branch-feature%2Fx")
	eq(t, s["path"], filepath.Join(f.data, reviewDir))
	eq(t, s["exists"], false)
}

func TestWorktreeSharesStore(t *testing.T) {
	f := newFixture(t, testRemote)
	f.newThread("hello")
	wt := filepath.Join(f.tmp, "wt")
	f.git("worktree", "add", "-q", wt, "-b", "other")
	f.cwd = wt
	eq(t, f.list("--review", "feature/x")[0]["first_line"], "hello")
	eq(t, len(f.list()), 0)
}

func TestReviewOverrideForms(t *testing.T) {
	f := newFixture(t, testRemote)
	eq(t, f.obj(nil, "status", "--review", "12")["review"], "pr-12")
	eq(t, f.obj(nil, "status", "--review", "pr-3")["review"], "pr-3")
	eq(t, f.obj(nil, "status", "--review", "main")["review"], "branch-main")
}

func TestFilesWritten(t *testing.T) {
	f := newFixture(t, testRemote)
	thread := f.obj(in("x"), "new", "--path", "app.py", "--lines", "2")
	dir := filepath.Join(f.data, reviewDir)
	if _, err := os.Stat(filepath.Join(dir, "review.json")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "threads", thread["id"].(string)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk any
	json.Unmarshal(data, &onDisk)
	eq(t, onDisk, thread)
	entries, _ := os.ReadDir(filepath.Join(dir, "threads"))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestLocalKeyWithoutRemote(t *testing.T) {
	f := newFixture(t, "")
	contains(t, f.obj(nil, "status")["path"].(string), "revai/local/_/repo/")
}

func TestDetachedNeedsReview(t *testing.T) {
	f := newFixture(t, testRemote)
	f.git("checkout", "-q", "--detach")
	contains(t, f.fails(nil, "status"), "--review")
}

func TestNewAnchoredThread(t *testing.T) {
	f := newFixture(t, testRemote)
	th := f.obj(in("Why?\n"), "new", "--path", "app.py", "--lines", "2-3")
	eq(t, th["origin"], "dev")
	eq(t, th["status"], "open")
	a := th["anchor"].(map[string]any)
	eq(t, []any{a["path"], a["side"], a["start"], a["end"]}, []any{"app.py", "new", 2, 3})
	eq(t, a["snippet"], "line 2\nline 3")
	eq(t, len(a["sha"].(string)), 40)
	msgs := th["messages"].([]any)
	m := msgs[0].(map[string]any)
	eq(t, []any{len(msgs), m["author"], m["kind"], m["body"]}, []any{1, "dev", "comment", "Why?"})
}

func TestNewPathRelativeToCwd(t *testing.T) {
	f := newFixture(t, testRemote)
	f.write("sub/m.py", "a\nb\n")
	f.cwd = filepath.Join(f.repo, "sub")
	th := f.obj(in("x"), "new", "--path", "m.py", "--lines", "2")
	eq(t, th["anchor"].(map[string]any)["path"], "sub/m.py")
}

func TestNewAgentThread(t *testing.T) {
	f := newFixture(t, testRemote)
	th := f.obj(in("Bug here"), "new", "--as", "agent")
	eq(t, th["origin"], "agent")
	eq(t, th["anchor"], nil)
}

func TestNewOldSideWithoutBaseHasNoSnippet(t *testing.T) {
	f := newFixture(t, testRemote)
	th := f.obj(in("x"), "new", "--path", "app.py", "--lines", "1", "--side", "old")
	eq(t, th["anchor"].(map[string]any)["snippet"], nil)
}

func TestNewErrors(t *testing.T) {
	f := newFixture(t, testRemote)
	contains(t, f.fails(in("  \n"), "new"), "empty")
	contains(t, f.fails(nil, "new"), "stdin")
	contains(t, f.fails(in("x"), "new", "--path", "app.py"), "--lines")
	contains(t, f.fails(in("x"), "new", "--lines", "1"), "--path")
	contains(t, f.fails(in("x"), "new", "--path", "app.py", "--lines", "9-11"), "ends at")
	contains(t, f.fails(in("x"), "new", "--path", "app.py", "--lines", "3-2"), "invalid")
	contains(t, f.fails(in("x"), "new", "--path", "nope.py", "--lines", "1"), "no such file")
	contains(t, f.fails(in("!"), "new"), "bare !")
	contains(t, f.fails(in("x"), "new", "--as", "bob"), "one of")
}

func TestNewSend(t *testing.T) {
	f := newFixture(t, testRemote)
	th := f.obj(in("! Please rename this"), "new")
	m := th["messages"].([]any)[0].(map[string]any)
	eq(t, m["kind"], "send")
	eq(t, m["body"], "Please rename this")
	send := m["send"].(map[string]any)
	eq(t, []any{send["state"], send["remote_id"]}, []any{"queued", nil})
	eq(t, f.obj(nil, "status")["counts"].(map[string]any)["queued"], 1.0)
}

func TestNewSendNow(t *testing.T) {
	f := newFixture(t, testRemote)
	th := f.unposted(in("! Please rename this"), "new", "--now")
	send := th["messages"].([]any)[0].(map[string]any)["send"].(map[string]any)
	eq(t, []any{send["state"], send["remote_id"]}, []any{"failed", nil})
	contains(t, send["error"].(string), "no pull request")
}

func replyFixture(t *testing.T) (*fixture, string) {
	f := newFixture(t, testRemote)
	return f, f.newThread("question")
}

func TestReplyComment(t *testing.T) {
	f, id := replyFixture(t)
	m := f.obj(in("answer\n"), "reply", id, "--as", "agent")
	eq(t, []any{m["author"], m["kind"], m["body"]}, []any{"agent", "comment", "answer"})
	msgs := f.obj(nil, "show", id)["messages"].([]any)
	eq(t, msgs[len(msgs)-1].(map[string]any)["id"], m["id"])
}

func TestReplyOptionsBeforeThread(t *testing.T) {
	f, id := replyFixture(t)
	m := f.obj(in("answer"), "reply", "--as=agent", id)
	eq(t, m["author"], "agent")
}

func TestReplyBareBangCopiesPrevious(t *testing.T) {
	f, id := replyFixture(t)
	f.ok(in("Polished text."), "reply", id, "--as", "agent")
	m := f.obj(in("!\n"), "reply", id, "--as", "dev")
	eq(t, []any{m["kind"], m["body"]}, []any{"send", "Polished text."})
	eq(t, m["send"].(map[string]any)["state"], "queued")
}

func TestUnqueueRemovesACopy(t *testing.T) {
	f, id := replyFixture(t)
	f.ok(in("Polished text."), "reply", id, "--as", "agent")
	before := f.obj(nil, "show", id)["messages"]
	f.ok(in("!"), "reply", id, "--as", "dev")
	eq(t, f.obj(nil, "unqueue", id)["kept"], false)
	eq(t, f.obj(nil, "show", id)["messages"], before)
	row := f.list()[0]
	eq(t, []any{row["queued"], row["stage"], row["unread"]}, []any{0.0, "dev", false})
	contains(t, f.fails(nil, "unqueue", id), "no unposted send")
}

func TestUnqueueKeepsTypedTextPrivate(t *testing.T) {
	f := newFixture(t, testRemote)
	id := f.newThread("! my words")
	eq(t, f.obj(nil, "unqueue", id)["kept"], true)
	msgs := f.obj(nil, "show", id)["messages"].([]any)
	m := msgs[0].(map[string]any)
	eq(t, []any{len(msgs), m["kind"], m["body"], m["send"]}, []any{1, "comment", "my words", nil})
}

func TestUnqueueFindsASendDiscussedFurther(t *testing.T) {
	f, id := replyFixture(t)
	f.ok(in("!"), "reply", id, "--as", "dev")
	f.ok(in("wait"), "reply", id, "--as", "agent")
	f.ok(nil, "unqueue", id)
	msgs := f.obj(nil, "show", id)["messages"].([]any)
	eq(t, []any{len(msgs), msgs[1].(map[string]any)["body"]}, []any{2, "wait"})
	eq(t, f.list()[0]["unread"], true)
}

func TestUnqueueIsTheDevelopers(t *testing.T) {
	f := newFixture(t, testRemote)
	id := f.newThread("! x")
	f.agent = true
	contains(t, f.fails(nil, "unqueue", id), "not available to the review agent")
}

func TestReplyBangWithText(t *testing.T) {
	f, id := replyFixture(t)
	m := f.obj(in("! my words"), "reply", id, "--as", "dev")
	eq(t, []any{m["kind"], m["body"]}, []any{"send", "my words"})
}

func TestReplyBangInsideWordIsComment(t *testing.T) {
	f, id := replyFixture(t)
	eq(t, f.obj(in("!important"), "reply", id, "--as", "dev")["kind"], "comment")
}

func TestReplyAgentCannotSend(t *testing.T) {
	f, id := replyFixture(t)
	contains(t, f.fails(in("! x"), "reply", id, "--as", "agent"), "only the developer")
}

func TestReplyArgumentErrors(t *testing.T) {
	f, id := replyFixture(t)
	code, _, errs := f.run(in("x"), "reply", id)
	eq(t, code, 2)
	contains(t, errs, "--as")
	contains(t, f.fails(in("x"), "reply", "zzz", "--as", "dev"), "no thread")
	contains(t, f.fails(in("x"), "reply", "../x", "--as", "dev"), "invalid thread id")
}

func TestReplyCommentReopensResolved(t *testing.T) {
	f, id := replyFixture(t)
	f.ok(nil, "resolve", id)
	f.ok(in("wait"), "reply", id, "--as", "dev")
	eq(t, f.obj(nil, "show", id)["status"], "open")
}

func TestJSONErrors(t *testing.T) {
	f := newFixture(t, testRemote)
	_, _, errs := f.run(in("x"), "reply", "zzz", "--as", "dev", "--json")
	var v map[string]string
	if err := json.Unmarshal([]byte(errs), &v); err != nil {
		t.Fatalf("stderr is not JSON: %q", errs)
	}
	eq(t, v["error"], "no thread zzz")
}

type listFixture struct {
	*fixture
	dev, agent, sent, done string
}

func newListFixture(t *testing.T) listFixture {
	f := newFixture(t, testRemote)
	l := listFixture{fixture: f}
	l.dev = f.newThread("dev q", "--path", "app.py", "--lines", "1")
	l.agent = f.newThread("agent finding", "--as", "agent")
	l.sent = f.newThread("note")
	f.unposted(in("!"), "reply", l.sent, "--as", "dev", "--now")
	l.done = f.newThread("old")
	f.ok(nil, "resolve", l.done)
	return l
}

func (l listFixture) ids(argv ...string) []string {
	var ids []string
	for _, row := range l.list(argv...) {
		ids = append(ids, row["id"].(string))
	}
	sort.Strings(ids)
	return ids
}

func sorted(ids ...string) []string {
	sort.Strings(ids)
	return ids
}

func TestListWaitingOn(t *testing.T) {
	l := newListFixture(t)
	eq(t, l.ids("--waiting-on", "agent"), sorted(l.dev))
	eq(t, l.ids("--waiting-on", "dev"), sorted(l.agent))
}

func TestListFilters(t *testing.T) {
	l := newListFixture(t)
	eq(t, l.ids(), sorted(l.dev, l.agent, l.sent))
	eq(t, l.ids("--all"), sorted(l.dev, l.agent, l.sent, l.done))
	eq(t, l.ids("--origin", "agent"), sorted(l.agent))
	eq(t, l.ids("--path", "app.py"), sorted(l.dev))
}

func TestListSummaryFields(t *testing.T) {
	l := newListFixture(t)
	for _, row := range l.list() {
		if row["id"] == l.sent {
			eq(t, []any{row["queued"], row["failed"], row["waiting_on"], row["messages"]}, []any{0, 1, nil, 2})
			return
		}
	}
	t.Fatal("sent thread not listed")
}

func TestListEmptyIsArray(t *testing.T) {
	f := newFixture(t, testRemote)
	eq(t, strings.TrimSpace(f.ok(nil, "list", "--json")), "[]")
}

func TestListText(t *testing.T) {
	l := newListFixture(t)
	contains(t, l.ok(nil, "list"), l.dev+"  dev    app.py:1  [open, waiting on agent]  dev q")
}

func TestStatusCounts(t *testing.T) {
	l := newListFixture(t)
	eq(t, l.obj(nil, "status")["counts"], map[string]any{
		"threads": 4, "open": 3, "resolved": 1, "orphaned": 0,
		"waiting_on_agent": 1, "waiting_on_dev": 1, "queued": 0, "failed": 1,
	})
}

func TestStages(t *testing.T) {
	l := newListFixture(t)
	stage := func(id string) any {
		for _, row := range l.list("--all") {
			if row["id"] == id {
				return row["stage"]
			}
		}
		return nil
	}
	eq(t, []any{stage(l.dev), stage(l.agent), stage(l.sent), stage(l.done)}, []any{"agent", "dev", "dev", "done"})
	eq(t, l.obj(nil, "status")["stages"], map[string]any{"dev": 2, "agent": 1, "ready": 0, "done": 1})

	l.ok(in("!"), "reply", l.agent, "--as", "dev")
	eq(t, stage(l.agent), "ready")
	l.ok(in("one more thing"), "reply", l.agent, "--as", "dev")
	eq(t, stage(l.agent), "agent")
	l.ok(in("answer"), "reply", l.agent, "--as", "agent")
	eq(t, stage(l.agent), "dev")
	contains(t, l.ok(nil, "status"), "stages   2 on dev, 1 on agent, 0 ready to post, 1 done")
}

func TestShowRender(t *testing.T) {
	f := newFixture(t, testRemote)
	id := f.newThread("first\nsecond", "--path", "app.py", "--lines", "4-5")
	f.ok(in("reply"), "reply", id, "--as", "agent")
	out := f.ok(nil, "show", id)
	contains(t, out, "thread "+id+" [dev] app.py:4-5 — open, waiting on dev")
	contains(t, out, "    first\n    second")
	contains(t, out, "agent · ")
}

func TestShowAllAndMissingArg(t *testing.T) {
	f := newFixture(t, testRemote)
	f.newThread("a")
	f.newThread("b")
	eq(t, len(f.okJSON(nil, "show", "--all").([]any)), 2)
	contains(t, f.fails(nil, "show"), "THREAD")
}

func TestResolveReopen(t *testing.T) {
	f := newFixture(t, testRemote)
	id := f.newThread("a")
	eq(t, f.obj(nil, "resolve", id)["status"], "resolved")
	eq(t, f.list("--all")[0]["waiting_on"], nil)
	eq(t, f.obj(nil, "reopen", id)["status"], "open")
}

func TestUsage(t *testing.T) {
	f := newFixture(t, testRemote)
	code, _, errs := f.run(nil, "frobnicate")
	eq(t, code, 2)
	contains(t, errs, "unknown command")
	code, _, errs = f.run(nil, "list", "--bogus")
	eq(t, code, 2)
	contains(t, errs, "unknown option --bogus")
}

func unread(f *fixture) map[string]any {
	out := map[string]any{}
	for _, row := range f.list("--all") {
		out[row["id"].(string)] = row["unread"]
	}
	return out
}

func TestUnread(t *testing.T) {
	f := newFixture(t, testRemote)
	mine := f.newThread("mine")
	found := f.newThread("finding", "--as", "agent")
	eq(t, unread(f), map[string]any{mine: false, found: true})

	f.ok(in("answer"), "reply", mine, "--as", "agent")
	eq(t, unread(f)[mine], true)
	eq(t, f.obj(nil, "read", mine)["unread"], false)
	eq(t, unread(f), map[string]any{mine: false, found: true})

	f.ok(in("thanks"), "reply", found, "--as", "dev")
	eq(t, unread(f)[found], false)
	f.ok(in("more"), "reply", found, "--as", "agent")
	eq(t, unread(f)[found], true)
	eq(t, f.obj(nil, "show", found)["read_through"] != nil, true)

	f.agent = true
	contains(t, f.fails(nil, "read", found), "not available to the review agent")
}
