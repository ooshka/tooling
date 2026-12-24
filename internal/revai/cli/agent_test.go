package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// revaiBin is a build of cmd/revai, used by fake agents and by tests that
// need a separate revai process.
var revaiBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "revai-bin")
	if err != nil {
		panic(err)
	}
	revaiBin = filepath.Join(dir, "revai")
	if out, err := exec.Command("go", "build", "-o", revaiBin, "github.com/ooshka/tooling/cmd/revai").CombinedOutput(); err != nil {
		panic(fmt.Sprintf("building revai: %v\n%s", err, out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fakeClaude writes a stand-in for `claude`. It logs its arguments, prompt
// and environment, sleeps $FAKE_SLEEP seconds and saves $FAKE_BRIEF as the
// brief when set. When $FAKE_OUT is set it prints that and exits with
// $FAKE_EXIT, 0 when unset. Otherwise it prints a successful answer replying
// "answer" to every thread waiting on the agent, with $FAKE_DISCUSSION as the
// discussion record (null when unset).
func fakeClaude(t *testing.T, f *fixture) (script, log string) {
	t.Helper()
	log = filepath.Join(f.tmp, "claude.log")
	script = filepath.Join(f.tmp, "claude")
	body := `#!/bin/sh
{
  echo "ARGS"
  for a in "$@"; do echo "$a"; done
  echo "PROMPT"
  cat
  echo "ENV REVAI_AGENT=$REVAI_AGENT REVAI_REVIEW=$REVAI_REVIEW"
  echo "TOKEN=$BITBUCKET_READ_TOKEN"
  echo "CWD $(pwd)"
} >> "$FAKE_LOG"
if [ -n "$FAKE_SLEEP" ]; then sleep "$FAKE_SLEEP"; fi
if [ -n "$FAKE_BRIEF" ]; then echo "$FAKE_BRIEF" | revai context --set; fi
if [ -n "$FAKE_OUT" ]; then printf '%s' "$FAKE_OUT"; exit "${FAKE_EXIT:-0}"; fi
replies=""
for id in $(revai list --waiting-on agent | cut -d' ' -f1); do
  replies="$replies${replies:+,}{\"thread\":\"$id\",\"body\":\"answer\"}"
done
discussion=null
if [ -n "$FAKE_DISCUSSION" ]; then discussion="\"$FAKE_DISCUSSION\""; fi
printf '{"session_id":"s1","total_cost_usd":0.25,"is_error":false,"result":"","structured_output":{"summary":"Answered.","replies":[%s],"discussion":%s}}' "$replies" "$discussion"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, log
}

// agentEnv makes script the agent; out, when not empty, is its whole output.
func (f *fixture) agentEnv(script, log, out string, extra ...string) {
	f.claude = script
	f.environ = append(append(os.Environ(),
		"PATH="+filepath.Dir(revaiBin)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_DATA_HOME="+f.data, "REVAI_CLAUDE="+script,
		"FAKE_LOG="+log, "FAKE_OUT="+out), extra...)
}

func readLog(t *testing.T, log string) string {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func logRuns(t *testing.T, log string) []string {
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(data), "ARGS\n")[1:]
}

func runs(out map[string]any) []map[string]any {
	var rs []map[string]any
	for _, r := range out["runs"].([]any) {
		rs = append(rs, r.(map[string]any))
	}
	return rs
}

func TestAgentReplyAnswersBatch(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "")
	f.write("app.py", "one\ntwo\nthree\n")
	id := f.newThread("why?", "--path", "app.py", "--lines", "2")
	general := f.newThread("and this?")
	out := f.obj(nil, "agent", "reply")
	eq(t, out["cancelled"], false)
	res := runs(out)
	eq(t, len(res), 1)
	eq(t, []any{res[0]["session"], res[0]["cost"], res[0]["total_cost"], res[0]["mode"], res[0]["result"]},
		[]any{"s1", 0.25, 0.25, "explore", "Answered."})
	replied := res[0]["replied"].([]any)
	eq(t, len(replied), 2)
	if !slices.Contains(replied, any(id)) || !slices.Contains(replied, any(general)) {
		t.Fatalf("replied %v, want %s and %s", replied, id, general)
	}
	text := readLog(t, log)
	contains(t, text, "-p\n--output-format\njson\n--effort\nlow\n")
	contains(t, text, "--tools\nBash,Read,Grep,Glob\n--strict-mcp-config\n--disable-slash-commands\n--setting-sources\n\n")
	contains(t, text, "Bash(revai:*)")
	contains(t, text, "Bash(revai post:*)")
	contains(t, text, "Bash(revai new:*)\nBash(revai reply:*)")
	contains(t, text, "--json-schema\n{")
	contains(t, text, "brief is missing")
	contains(t, text, "no change\nunder review")
	contains(t, text, "<instructions>\n# revai reply")
	contains(t, text, "<discussion>\n(empty")
	contains(t, text, "## Thread "+id+" · dev · app.py:2-2 (new side)")
	contains(t, text, ">    2  two\n")
	contains(t, text, "**dev** (comment):\nwhy?")
	contains(t, text, "## Thread "+general+" · dev · general comment")
	contains(t, text, "ENV REVAI_AGENT=1 REVAI_REVIEW=branch-feature%2Fx")
	contains(t, text, "CWD "+f.repo)
	s := f.obj(nil, "status")
	eq(t, s["session"], map[string]any{"id": "s1", "cost": 0.25, "runs": 1})
	eq(t, s["base"], "main")
	eq(t, s["agent"], nil)
	msgs := f.obj(nil, "show", id)["messages"].([]any)
	eq(t, []any{msgs[1].(map[string]any)["author"], msgs[1].(map[string]any)["body"]}, []any{"agent", "answer"})
	eq(t, f.list("--waiting-on", "agent"), []map[string]any(nil))
}

func TestAgentReplySkipsWhenNothingWaits(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "")
	out := f.obj(nil, "agent", "reply")
	eq(t, out["runs"], []any{})
	eq(t, len(logRuns(t, log)), 0)
	contains(t, f.ok(nil, "agent", "reply"), "no threads are waiting")
}

func TestAgentCarriesBriefAndDiscussionBetweenRuns(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "", "FAKE_DISCUSSION=## Decisions", "FAKE_BRIEF=Mode: explore\nThe brief.")
	f.newThread("one")
	eq(t, runs(f.obj(nil, "agent", "reply"))[0]["discussion"], true)
	f.agentEnv(script, log, "")
	f.newThread("two")
	res := runs(f.obj(nil, "agent", "reply"))[0]
	eq(t, []any{res["total_cost"], res["discussion"]}, []any{0.5, nil})
	second := logRuns(t, log)[1]
	if strings.Contains(second, "--resume") {
		t.Fatal("a run resumed a session")
	}
	if strings.Contains(second, "brief is missing") {
		t.Fatal("an up-to-date brief was rewritten")
	}
	contains(t, second, "<brief>\nMode: explore\nThe brief.\n</brief>")
	contains(t, second, "<discussion>\n## Decisions\n</discussion>")
	if strings.Contains(second, "\none\n") {
		t.Fatal("an answered thread was sent again")
	}
	eq(t, f.obj(nil, "status")["session"], map[string]any{"id": "s1", "cost": 0.5, "runs": 2})

	f.write("app.py", "changed\n")
	f.git("commit", "-qam", "move head")
	f.newThread("three")
	f.ok(nil, "agent", "reply")
	contains(t, logRuns(t, log)[2], "brief is missing")
}

func TestAgentAnswerOnlyReachesGivenThreads(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	a := f.newThread("a")
	b := f.newThread("b")
	done := f.newThread("c")
	f.ok(in("done"), "reply", done, "--as", "agent")
	answer := fmt.Sprintf("```json\n{\"summary\":\"s\",\"discussion\":null,\"replies\":["+
		"{\"thread\":%q,\"body\":\"caveat\"},{\"thread\":%q,\"body\":\"polished\"},"+
		"{\"thread\":%q,\"body\":\"stray\"},{\"thread\":\"zzz\",\"body\":\"x\"}]}\n```", a, a, done)
	out, _ := json.Marshal(map[string]any{"session_id": "s1", "total_cost_usd": 0.1, "is_error": false, "result": answer})
	f.agentEnv(script, log, string(out))
	res := runs(f.obj(nil, "agent", "reply"))[0]
	eq(t, []any{res["replied"], res["unanswered"]}, []any{[]any{a}, []any{b}})
	contains(t, f.ok(nil, "agent", "reply"), "unanswered: "+b)
	var bodies []any
	for _, m := range f.obj(nil, "show", a)["messages"].([]any) {
		bodies = append(bodies, m.(map[string]any)["body"])
	}
	eq(t, bodies, []any{"a", "caveat", "polished"})
	eq(t, len(f.obj(nil, "show", done)["messages"].([]any)), 2)
}

func TestAgentSplitsThread(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.write("app.py", "one\ntwo\nthree\n")
	src := f.newThread("split this", "--path", "app.py", "--lines", "1")
	done := f.newThread("c")
	f.ok(in("done"), "reply", done, "--as", "agent")
	out, _ := json.Marshal(map[string]any{"session_id": "s1", "total_cost_usd": 0.1, "is_error": false, "result": "",
		"structured_output": map[string]any{"summary": "Split.", "discussion": nil,
			"new_threads": []map[string]any{
				{"from": src, "path": "app.py", "lines": "2-3", "body": "inline"},
				{"from": src, "path": nil, "lines": nil, "body": "general"},
				{"from": src, "path": "app.py", "lines": "9", "body": "misplaced"},
				{"from": done, "path": "app.py", "lines": "1", "body": "stray"},
			},
			"replies": []map[string]any{{"thread": src, "body": "polished"}}}})
	f.agentEnv(script, log, string(out))
	res := runs(f.obj(nil, "agent", "reply"))[0]
	eq(t, []any{res["replied"], res["unanswered"]}, []any{[]any{src}, nil})
	opened := res["opened"].([]any)
	eq(t, len(opened), 2)
	eq(t, len(f.list()), 4)

	inline := f.obj(nil, "show", opened[0].(string))
	eq(t, []any{inline["origin"], inline["from"], inline["status"]}, []any{"agent", src, "open"})
	anchor := inline["anchor"].(map[string]any)
	eq(t, []any{anchor["path"], anchor["start"], anchor["end"], anchor["snippet"]}, []any{"app.py", 2.0, 3.0, "two\nthree"})
	eq(t, f.obj(nil, "show", opened[1].(string))["anchor"], nil)
	contains(t, f.ok(nil, "show", opened[0].(string)), "split from "+src)
	eq(t, f.obj(in("!"), "reply", opened[0].(string), "--as", "dev")["body"], "inline")

	msgs := f.obj(nil, "show", src)["messages"].([]any)
	eq(t, len(msgs), 3)
	note := msgs[1].(map[string]any)["body"].(string)
	contains(t, note, "- "+opened[0].(string)+" · app.py:2-3\n- "+opened[1].(string)+" · (general)")
	contains(t, note, "at app.py:9 (app.py has 3 lines; the range ends at 9). Its text:\n\nmisplaced")
	eq(t, f.obj(in("!"), "reply", src, "--as", "dev")["body"], "polished")
}

func TestAgentTakesLargePrompts(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "")
	f.newThread(strings.Repeat("x", 300_000) + " the end")
	eq(t, len(runs(f.obj(nil, "agent", "reply"))[0]["replied"].([]any)), 1)
	contains(t, readLog(t, log), "x the end")
}

func TestAgentBriefStaysStaleUntilRewritten(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "")
	f.ok(in("An old brief.\n"), "context", "--set")
	for i := range 2 {
		f.newThread("q")
		f.ok(nil, "agent", "reply")
		contains(t, logRuns(t, log)[i], "brief is missing")
	}
	f.agentEnv(script, log, "", "FAKE_BRIEF=A new brief.")
	f.newThread("q")
	f.ok(nil, "agent", "reply")
	f.newThread("q")
	f.ok(nil, "agent", "reply")
	contains(t, logRuns(t, log)[3], "<brief>\nA new brief.\n</brief>")
}

func TestAgentDoesNotGetBitbucketToken(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "", "BITBUCKET_READ_TOKEN=secret")
	f.newThread("q")
	f.ok(nil, "agent", "reply")
	contains(t, readLog(t, log), "TOKEN=\n")
}

func TestAgentUsesPullRequestTarget(t *testing.T) {
	f, fb := newAuditFixture(t)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "", "FAKE_BRIEF=The brief.")
	f.newThread("q")
	f.ok(nil, "agent", "reply")
	contains(t, logRuns(t, log)[0], "git diff main...HEAD")

	fb.target = "release/1.2"
	f.ok(nil, "sync")
	f.newThread("q")
	contains(t, f.fails(nil, "agent", "reply"), "target branch release/1.2 is not in this clone")

	f.git("update-ref", "refs/remotes/origin/release/1.2", "main")
	f.ok(nil, "agent", "reply")
	contains(t, logRuns(t, log)[1], "git diff origin/release/1.2...HEAD")
	eq(t, f.obj(nil, "status")["base"], "origin/release/1.2")
}

func TestAgentPRMode(t *testing.T) {
	f := newFixture(t, testRemote)
	f.git("branch", "main")
	f.write("app.py", "changed\n")
	f.git("commit", "-qam", "change")
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, `{"session_id":"s1","total_cost_usd":0.25,"is_error":false,"result":"Opened 0 threads."}`)
	res := runs(f.obj(nil, "agent", "review"))[0]
	eq(t, []any{res["mode"], res["result"]}, []any{"pr", "Opened 0 threads."})
	text := readLog(t, log)
	contains(t, text, "git diff main...HEAD")
	contains(t, text, "<instructions>\n# revai review")
	if strings.Contains(text, "--json-schema") || strings.Contains(text, "Bash(revai new:*)") {
		t.Fatal("a review run is held to the reply answer")
	}
}

func TestAgentFailures(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.newThread("q")
	f.agentEnv(script, log, "not json")
	contains(t, f.fails(nil, "agent", "reply"), "agent failed:")
	eq(t, f.obj(nil, "status")["session"], nil)
	eq(t, f.obj(nil, "status")["agent"], nil)

	f.agentEnv(script, log, `{"session_id":"s1","total_cost_usd":0.1,"is_error":true,"result":"limit reached"}`)
	contains(t, f.fails(nil, "agent", "reply"), "limit reached")
	eq(t, f.obj(nil, "status")["session"].(map[string]any)["id"], "s1")

	f.agentEnv(script, log, `{"session_id":"s2","total_cost_usd":0.1,"is_error":false,"result":"I replied."}`)
	contains(t, f.fails(nil, "agent", "reply"), "not valid JSON: I replied.")
	eq(t, len(f.list("--waiting-on", "agent")), 1)
	eq(t, f.obj(nil, "status")["session"], map[string]any{"id": "s2", "cost": 0.2, "runs": 2})

	f.agentEnv(script, log, `{"session_id":"s3","total_cost_usd":0.1,"is_error":true,"result":"overloaded"}`, "FAKE_EXIT=1")
	contains(t, f.fails(nil, "agent", "reply"), "overloaded")
	eq(t, f.obj(nil, "status")["session"].(map[string]any)["runs"], 3)

	f.claude = filepath.Join(f.tmp, "missing")
	contains(t, f.fails(nil, "agent", "reply"), "could not run")
	contains(t, f.fails(nil, "agent", "frob"), "review, reply, audit, cancel or reset")
	contains(t, f.fails(nil, "agent", "review"), "nothing to review")
	contains(t, f.fails(nil, "agent", "cancel"), "not running")
}

func TestAgentReset(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "", "FAKE_DISCUSSION=## Decisions")
	f.ok(in("Mode: explore\nThe brief.\n"), "context", "--set")
	f.newThread("one")
	f.ok(nil, "agent", "reply")
	f.ok(nil, "agent", "reset")
	eq(t, f.obj(nil, "context")["context"], nil)
	f.newThread("two")
	f.ok(nil, "agent", "reply")
	last := logRuns(t, log)[1]
	contains(t, last, "brief is missing")
	contains(t, last, "<discussion>\n(empty")
}

// startRun runs `revai agent reply` as a separate process with a sleeping
// fake agent and waits until it is active.
func startRun(t *testing.T, f *fixture) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(revaiBin, "agent", "reply", "--json")
	cmd.Dir = f.repo
	cmd.Env = f.environ
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if agent := f.obj(nil, "status")["agent"]; agent != nil {
			return cmd
		}
	}
	t.Fatal("the run never became active")
	return nil
}

func TestAgentRefusesBatchWhileRunning(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "", "FAKE_SLEEP=2")
	first := f.newThread("first")
	startRun(t, f)

	run := f.obj(nil, "status")["agent"].(map[string]any)
	eq(t, []any{run["request"], run["threads"]}, []any{"reply", []any{first}})
	contains(t, f.ok(nil, "status"), "agent    running reply since")

	second := f.newThread("second")
	pending := map[string]any{}
	for _, row := range f.list() {
		pending[row["id"].(string)] = row["pending"]
	}
	eq(t, pending, map[string]any{first: true, second: false})

	contains(t, f.fails(nil, "agent", "reply"), "already running")
	contains(t, f.fails(nil, "agent", "review"), "already running")
	contains(t, f.fails(nil, "agent", "reset"), "agent is running")
}

func TestAgentCancel(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "", "FAKE_SLEEP=30")
	f.newThread("first")
	cmd := startRun(t, f)

	start := time.Now()
	eq(t, f.obj(nil, "agent", "cancel")["cancelled"].(map[string]any)["request"], "reply")
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not stop")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancel waited for the agent")
	}
	eq(t, f.obj(nil, "status")["agent"], nil)
	eq(t, len(logRuns(t, log)), 1)
}

func TestAgentIgnoresStateOfDeadRun(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "")
	path := f.obj(nil, "status")["path"].(string)
	os.MkdirAll(path, 0o755)
	os.WriteFile(filepath.Join(path, "agent.json"), []byte(`{"pid":1,"request":"reply","threads":["x"],"next":"review"}`), 0o644)
	eq(t, f.obj(nil, "status")["agent"], nil)
	f.newThread("q")
	eq(t, len(runs(f.obj(nil, "agent", "reply"))), 1)
}

func TestInsideAgent(t *testing.T) {
	f := newFixture(t, testRemote)
	id := f.newThread("question")
	f.agent = true
	contains(t, f.fails(in("x"), "reply", id, "--as", "dev"), "only write --as agent")
	contains(t, f.fails(in("! x"), "reply", id, "--as", "agent"), "only the developer")
	contains(t, f.fails(nil, "resolve", id), "not available to the review agent")
	contains(t, f.fails(nil, "agent", "reply"), "not available to the review agent")
	eq(t, f.obj(in("answer"), "reply", id, "--as", "agent")["author"], "agent")
	eq(t, f.obj(in("finding"), "new")["origin"], "agent")
}

func TestReviewFromEnvironment(t *testing.T) {
	f := newFixture(t, testRemote)
	f.review = "pr-7"
	eq(t, f.obj(nil, "status")["review"], "pr-7")
	eq(t, f.obj(nil, "status", "--review", "pr-8")["review"], "pr-8")
}

func TestContext(t *testing.T) {
	f := newFixture(t, testRemote)
	eq(t, f.obj(nil, "context")["context"], nil)
	f.ok(in("Mode: explore\nBrief.\n\n"), "context", "--set")
	eq(t, f.obj(nil, "context")["context"], "Mode: explore\nBrief.\n")
	eq(t, f.ok(nil, "context"), "Mode: explore\nBrief.\n")
	contains(t, f.fails(in(" "), "context", "--set"), "empty context")
}

func TestAgentHasNoSkillTool(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "")
	f.newThread("q")
	f.ok(nil, "agent", "reply")
	text := readLog(t, log)
	if strings.Contains(text, "\nSkill\n") {
		t.Fatal("the agent is allowed the Skill tool")
	}
}

func TestFocus(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, "")
	eq(t, f.obj(nil, "focus")["focus"], nil)
	f.ok(in("The Gradle build changes.\n\n"), "focus", "--set")
	eq(t, f.ok(nil, "focus"), "The Gradle build changes.\n")
	contains(t, f.fails(in(" "), "focus", "--set"), "empty focus")

	f.newThread("one")
	f.ok(nil, "agent", "reply")
	contains(t, logRuns(t, log)[0], "<focus>\nThe Gradle build changes.\n</focus>")

	f.ok(nil, "agent", "reset")
	eq(t, f.ok(nil, "focus"), "The Gradle build changes.\n")
	f.ok(nil, "focus", "--clear")
	eq(t, f.obj(nil, "focus")["focus"], nil)

	f.agent = true
	contains(t, f.fails(nil, "focus"), "not available to the review agent")
}
