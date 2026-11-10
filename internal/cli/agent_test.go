package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	if out, err := exec.Command("go", "build", "-o", revaiBin, "../../cmd/revai").CombinedOutput(); err != nil {
		panic(fmt.Sprintf("building revai: %v\n%s", err, out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fakeClaude writes a stand-in for `claude`. It logs its arguments and
// environment, sleeps $FAKE_SLEEP seconds, answers every thread waiting on
// the agent through revai, and prints the JSON in $FAKE_OUT. With $FAKE_LOST
// set, a --resume fails the way a missing session does. With $FAKE_LATE set,
// its first run also adds a developer comment and requests another reply, as
// Neovim would while the run is active.
func fakeClaude(t *testing.T, f *fixture) (script, log string) {
	t.Helper()
	log = filepath.Join(f.tmp, "claude.log")
	script = filepath.Join(f.tmp, "claude")
	body := `#!/bin/sh
{
  echo "ARGS"
  for a in "$@"; do echo "$a"; done
  echo "ENV REVAI_AGENT=$REVAI_AGENT REVAI_REVIEW=$REVAI_REVIEW"
  echo "CWD $(pwd)"
} >> "$FAKE_LOG"
case " $* " in
  *" --resume "*) if [ -n "$FAKE_LOST" ]; then echo "No conversation found with session ID: x" >&2; exit 1; fi ;;
esac
ids=$(revai list --waiting-on agent | cut -d' ' -f1)
if [ -n "$FAKE_SLEEP" ]; then sleep "$FAKE_SLEEP"; fi
for id in $ids; do echo "answer" | revai reply "$id" --as agent > /dev/null; done
if [ -n "$FAKE_LATE" ] && [ ! -e "$FAKE_LOG.late" ]; then
  touch "$FAKE_LOG.late"
  echo late | env -u REVAI_AGENT revai new > /dev/null
  env -u REVAI_AGENT revai agent reply --json > "$FAKE_LOG.queued"
fi
printf '%s' "$FAKE_OUT"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, log
}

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

const okOut = `{"session_id":"s1","total_cost_usd":0.25,"is_error":false,"result":"Answered 1 thread."}`

func TestAgentStartsSessionWithBrief(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut)
	id := f.newThread("why?")
	out := f.obj(nil, "agent", "reply")
	eq(t, []any{out["queued"], out["cancelled"]}, []any{false, false})
	res := runs(out)
	eq(t, len(res), 1)
	eq(t, []any{res[0]["session"], res[0]["new_session"], res[0]["cost"], res[0]["total_cost"], res[0]["mode"]},
		[]any{"s1", true, 0.25, 0.25, "explore"})
	text := readLog(t, log)
	contains(t, text, "-p\n--output-format\njson\n--effort\nlow\n")
	contains(t, text, "--tools\nBash,Read,Grep,Glob\n--strict-mcp-config\n--disable-slash-commands\n--setting-sources\n\n")
	contains(t, text, "Bash(revai:*)")
	contains(t, text, "Bash(revai post:*)")
	contains(t, text, "no change under review")
	contains(t, text, "<instructions>\n# revai reply")
	contains(t, text, "ENV REVAI_AGENT=1 REVAI_REVIEW=branch-feature%2Fx")
	contains(t, text, "CWD "+f.repo)
	if strings.Contains(text, "--resume") {
		t.Fatal("first request resumed a session")
	}
	s := f.obj(nil, "status")
	eq(t, s["session"], map[string]any{"id": "s1", "cost": 0.25, "runs": 1})
	eq(t, s["base"], "main")
	eq(t, s["agent"], nil)
	eq(t, f.obj(nil, "show", id)["messages"].([]any)[1].(map[string]any)["author"], "agent")
}

func TestAgentReplySkipsWhenNothingWaits(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut)
	out := f.obj(nil, "agent", "reply")
	eq(t, out["runs"], []any{})
	eq(t, len(logRuns(t, log)), 0)
	contains(t, f.ok(nil, "agent", "reply"), "no threads are waiting")
}

func TestAgentResumesAndAccumulatesCost(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut)
	f.newThread("one")
	f.ok(nil, "agent", "reply")
	f.newThread("two")
	res := runs(f.obj(nil, "agent", "reply"))[0]
	eq(t, []any{res["new_session"], res["total_cost"]}, []any{false, 0.5})
	all := logRuns(t, log)
	second := all[len(all)-1]
	contains(t, second, "--resume\ns1\n")
	if strings.Contains(second, "no change under review") {
		t.Fatal("resumed request repeated the bootstrap brief")
	}
	eq(t, f.obj(nil, "status")["session"], map[string]any{"id": "s1", "cost": 0.5, "runs": 2})
}

func TestAgentPRMode(t *testing.T) {
	f := newFixture(t, testRemote)
	f.git("branch", "main")
	f.write("app.py", "changed\n")
	f.git("commit", "-qam", "change")
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut)
	eq(t, runs(f.obj(nil, "agent", "review"))[0]["mode"], "pr")
	text := readLog(t, log)
	contains(t, text, "git diff main...HEAD")
	contains(t, text, "<instructions>\n# revai review")
}

func TestAgentStartsOverWhenSessionIsGone(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut)
	f.newThread("one")
	f.ok(nil, "agent", "reply")
	f.newThread("two")
	f.agentEnv(script, log, `{"session_id":"s2","total_cost_usd":0.1,"is_error":false,"result":"ok"}`, "FAKE_LOST=1")
	res := runs(f.obj(nil, "agent", "reply"))[0]
	eq(t, []any{res["session"], res["new_session"], res["total_cost"]}, []any{"s2", true, 0.1})
	eq(t, f.obj(nil, "status")["session"], map[string]any{"id": "s2", "cost": 0.1, "runs": 1})
}

func TestAgentFailures(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.newThread("q")
	f.agentEnv(script, log, "not json")
	contains(t, f.fails(nil, "agent", "reply"), "agent failed:")
	eq(t, f.obj(nil, "status")["session"], nil)
	eq(t, f.obj(nil, "status")["agent"], nil)

	f.newThread("q2")
	f.agentEnv(script, log, `{"session_id":"s1","total_cost_usd":0.1,"is_error":true,"result":"limit reached"}`)
	contains(t, f.fails(nil, "agent", "reply"), "limit reached")
	eq(t, f.obj(nil, "status")["session"].(map[string]any)["id"], "s1")

	f.newThread("q3")
	f.claude = filepath.Join(f.tmp, "missing")
	contains(t, f.fails(nil, "agent", "reply"), "could not run")
	contains(t, f.fails(nil, "agent", "frob"), "review, reply, cancel or reset")
	contains(t, f.fails(nil, "agent", "review"), "nothing to review")
	contains(t, f.fails(nil, "agent", "cancel"), "not running")
}

func TestAgentReset(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut)
	f.newThread("one")
	f.ok(nil, "agent", "reply")
	f.ok(nil, "agent", "reset")
	eq(t, f.obj(nil, "status")["session"], nil)
	f.newThread("two")
	f.ok(nil, "agent", "reply")
	all := logRuns(t, log)
	if strings.Contains(all[len(all)-1], "--resume") {
		t.Fatal("request after reset resumed the old session")
	}
}

func TestAgentRequestDuringRunBecomesOneFollowUp(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut, "FAKE_LATE=1")
	f.newThread("first")
	out := f.obj(nil, "agent", "reply")
	eq(t, len(runs(out)), 2)
	eq(t, len(logRuns(t, log)), 2)
	var queued map[string]any
	if err := json.Unmarshal([]byte(readLog(t, log+".queued")), &queued); err != nil {
		t.Fatal(err)
	}
	eq(t, []any{queued["queued"], queued["runs"]}, []any{true, []any{}})
	eq(t, f.list("--waiting-on", "agent"), []map[string]any(nil))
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

func TestAgentRunStateWhileActive(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut, "FAKE_SLEEP=2")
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

	out := f.obj(nil, "agent", "reply")
	eq(t, out["queued"], true)
	eq(t, f.obj(nil, "status")["agent"].(map[string]any)["next"], "reply")
	for _, row := range f.list() {
		eq(t, row["pending"], true)
	}
	f.obj(nil, "agent", "review")
	f.obj(nil, "agent", "reply")
	eq(t, f.obj(nil, "status")["agent"].(map[string]any)["next"], "review")
}

func TestAgentCancel(t *testing.T) {
	f := newFixture(t, testRemote)
	script, log := fakeClaude(t, f)
	f.agentEnv(script, log, okOut, "FAKE_SLEEP=30")
	f.newThread("first")
	cmd := startRun(t, f)
	f.obj(nil, "agent", "reply")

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
	f.agentEnv(script, log, okOut)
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
	f.agentEnv(script, log, okOut)
	f.newThread("q")
	f.ok(nil, "agent", "reply")
	text := readLog(t, log)
	if strings.Contains(text, "\nSkill\n") {
		t.Fatal("the agent is allowed the Skill tool")
	}
}
