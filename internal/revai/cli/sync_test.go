package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// numbered is "l1\n...\ln\n", one distinct line each.
func numbered(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "l" + strconv.Itoa(i+1)
	}
	return out
}

func (f *fixture) writeLines(rel string, lines []string) {
	f.write(rel, strings.Join(lines, "\n")+"\n")
}

func (f *fixture) commitAll(msg string) {
	f.git("add", "-A")
	f.git("commit", "-qm", msg)
}

func (f *fixture) sync() map[string]any {
	f.t.Helper()
	return f.obj(nil, "sync")["local"].(map[string]any)
}

func (f *fixture) anchorOf(id string) (string, int, int, string) {
	f.t.Helper()
	th := f.obj(nil, "show", id)
	a := th["anchor"].(map[string]any)
	return a["path"].(string), int(a["start"].(float64)), int(a["end"].(float64)), th["status"].(string)
}

func insert(lines []string, at int, add ...string) []string {
	out := append([]string{}, lines[:at]...)
	out = append(out, add...)
	return append(out, lines[at:]...)
}

func TestSyncFollowsSnippet(t *testing.T) {
	f := newFixture(t, testRemote)
	f.writeLines("m.go", numbered(20))
	f.commitAll("m")
	id := f.newThread("here", "--path", "m.go", "--lines", "5-6")

	f.writeLines("m.go", insert(numbered(20), 1, "new a", "new b", "new c"))
	rep := f.sync()
	eq(t, rep["moved"], []any{map[string]any{"id": id, "from": "m.go:5-6", "to": "m.go:8-9", "how": "snippet"}})
	p, s, e, st := f.anchorOf(id)
	eq(t, []any{p, s, e, st}, []any{"m.go", 8, 9, "open"})

	rep = f.sync()
	eq(t, []any{rep["moved"], rep["unchanged"]}, []any{[]any{}, 1})
}

func TestSyncUsesDiffForRepeatedSnippet(t *testing.T) {
	f := newFixture(t, testRemote)
	lines := numbered(12)
	lines[2], lines[8] = "return nil", "return nil"
	f.writeLines("m.go", lines)
	f.commitAll("m")
	id := f.newThread("which one", "--path", "m.go", "--lines", "9")

	f.writeLines("m.go", insert(lines, 0, "header"))
	rep := f.sync()
	eq(t, rep["moved"].([]any)[0].(map[string]any)["how"], "diff")
	_, s, _, _ := f.anchorOf(id)
	eq(t, s, 10)
}

func TestSyncKeepsEditedRangeByDiff(t *testing.T) {
	f := newFixture(t, testRemote)
	f.writeLines("m.go", numbered(10))
	f.commitAll("m")
	id := f.newThread("block", "--path", "m.go", "--lines", "4-6")

	lines := numbered(10)
	lines[4] = "l5 edited"
	f.writeLines("m.go", insert(lines, 0, "top"))
	f.sync()
	p, s, e, st := f.anchorOf(id)
	eq(t, []any{p, s, e, st}, []any{"m.go", 5, 7, "open"})
	snippet := f.obj(nil, "show", id)["anchor"].(map[string]any)["snippet"]
	eq(t, snippet, "l4\nl5 edited\nl6")
}

func TestSyncOrphansAndRestores(t *testing.T) {
	f := newFixture(t, testRemote)
	f.writeLines("m.go", numbered(10))
	f.commitAll("m")
	id := f.newThread("doomed", "--path", "m.go", "--lines", "4")

	f.writeLines("m.go", append(numbered(3), numbered(10)[4:]...))
	rep := f.sync()
	eq(t, rep["orphaned"], []any{map[string]any{"id": id, "at": "m.go:4"}})
	_, _, _, st := f.anchorOf(id)
	eq(t, st, "orphaned")
	eq(t, f.obj(nil, "status")["counts"].(map[string]any)["orphaned"], 1)
	eq(t, f.sync()["orphaned"], []any{})

	f.git("checkout", "--", "m.go")
	rep = f.sync()
	eq(t, rep["restored"], []any{id})
	_, s, _, st := f.anchorOf(id)
	eq(t, []any{s, st}, []any{4, "open"})
}

func TestSyncPlacesBySnippetWithoutTheCommit(t *testing.T) {
	f := newFixture(t, testRemote)
	f.writeLines("m.go", append(numbered(6), "same", "same"))
	f.commitAll("m")
	unique := f.newThread("a", "--path", "m.go", "--lines", "3")
	repeated := f.newThread("b", "--path", "m.go", "--lines", "7")
	other := f.newThread("c", "--path", "app.py", "--lines", "2")
	dir := f.obj(nil, "status")["path"].(string)
	for _, id := range []string{unique, repeated} {
		f.editThread(dir, id, func(t map[string]any) {
			t["anchor"].(map[string]any)["sha"] = strings.Repeat("12", 20)
		})
	}
	f.writeLines("m.go", append([]string{"new"}, append(numbered(6), "same", "same")...))
	rep := f.sync()
	eq(t, rep["moved"], []any{map[string]any{"id": unique, "from": "m.go:3", "to": "m.go:4", "how": "snippet"}})
	eq(t, rep["orphaned"], []any{map[string]any{"id": repeated, "at": "m.go:7"}})
	_, line, _, status := f.anchorOf(other)
	eq(t, []any{line, status}, []any{2, "open"})
}

func TestSyncFollowsRenamesAndDeletes(t *testing.T) {
	f := newFixture(t, testRemote)
	f.writeLines("old.go", numbered(20))
	f.writeLines("gone.go", numbered(5))
	f.commitAll("files")
	moved := f.newThread("a", "--path", "old.go", "--lines", "7")
	lost := f.newThread("b", "--path", "gone.go", "--lines", "2")

	f.git("mv", "old.go", "new.go")
	f.git("rm", "-q", "gone.go")
	f.commitAll("rename")
	rep := f.sync()
	eq(t, rep["moved"].([]any)[0].(map[string]any)["to"], "new.go:7")
	eq(t, rep["orphaned"].([]any)[0].(map[string]any)["id"], lost)
	p, s, _, _ := f.anchorOf(moved)
	eq(t, []any{p, s}, []any{"new.go", 7})
}

func TestSyncLeavesResolvedStatusAlone(t *testing.T) {
	f := newFixture(t, testRemote)
	f.writeLines("m.go", numbered(10))
	f.commitAll("m")
	moves := f.newThread("a", "--path", "m.go", "--lines", "8")
	stays := f.newThread("b", "--path", "m.go", "--lines", "2")
	f.ok(nil, "resolve", moves)
	f.ok(nil, "resolve", stays)

	lines := insert(numbered(10), 0, "top")
	lines = append(lines[:2], lines[3:]...) // drop l2
	f.writeLines("m.go", lines)
	f.sync()
	_, s, _, st := f.anchorOf(moves)
	eq(t, []any{s, st}, []any{8, "resolved"})
	_, s, _, st = f.anchorOf(stays)
	eq(t, []any{s, st}, []any{2, "resolved"})
}

func TestSyncSkipsRemoteOldSideAndGeneralThreads(t *testing.T) {
	f := newFixture(t, testRemote)
	old := f.newThread("old side", "--path", "app.py", "--lines", "2", "--side", "old")
	general := f.newThread("general")
	path := filepath.Join(f.obj(nil, "status")["path"].(string), "threads", "rem001.json")
	remote := `{"id":"rem001","origin":"remote","status":"open","remote":{"comment_id":1,"version":0,"state":"open"},
		"anchor":{"path":"nowhere.py","side":"new","start":1,"end":1,"snippet":"x","sha":null},
		"messages":[{"id":"m1","author":"remote:sam","kind":"comment","body":"hi","created_at":"2026-01-01T00:00:00Z","send":null}]}`
	os.WriteFile(path, []byte(remote), 0o644)

	f.write("app.py", "replaced\n")
	rep := f.sync()
	eq(t, []any{rep["moved"], rep["orphaned"], rep["unchanged"]}, []any{[]any{}, []any{}, 0})
	for _, id := range []string{old, general, "rem001"} {
		eq(t, f.obj(nil, "show", id)["status"], "open")
	}
}

func TestSyncText(t *testing.T) {
	f := newFixture(t, testRemote)
	f.writeLines("m.go", numbered(10))
	f.commitAll("m")
	id := f.newThread("x", "--path", "m.go", "--lines", "3")
	f.writeLines("m.go", insert(numbered(10), 0, "top"))
	out := f.ok(nil, "sync")
	contains(t, out, "moved     "+id+"  m.go:3 -> m.go:4 (snippet)")
	contains(t, out, "1 moved, 0 restored, 0 orphaned, 0 unchanged")
	var v any
	if json.Unmarshal([]byte(f.ok(nil, "sync", "--json")), &v) != nil {
		t.Fatal("sync --json is not JSON")
	}
	f.agent = true
	contains(t, f.fails(nil, "sync"), "not available to the review agent")
}
