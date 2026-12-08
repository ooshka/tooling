package todo

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type harness struct {
	t        *testing.T
	file     string
	areasDir string
}

func newHarness(t *testing.T) *harness {
	dir := t.TempDir()
	areas := filepath.Join(dir, "areas")
	os.MkdirAll(areas, 0o755)
	os.WriteFile(filepath.Join(areas, "ci-platform.md"), []byte("---\ntype: area\ntitle: CI Platform\n---\n"), 0o644)
	return &harness{t: t, file: filepath.Join(dir, "todo.json"), areasDir: areas}
}

func (h *harness) run(args ...string) (string, string, int) {
	var out, errOut bytes.Buffer
	env := Env{
		Getenv: func(k string) string {
			switch k {
			case "TODO_FILE":
				return h.file
			case "TODO_AREAS_DIR":
				return h.areasDir
			}
			return ""
		},
		Stdout: &out,
		Stderr: &errOut,
	}
	code := Main(args, env)
	return out.String(), errOut.String(), code
}

func (h *harness) ok(args ...string) string {
	h.t.Helper()
	out, errOut, code := h.run(args...)
	if code != 0 {
		h.t.Fatalf("todo %v: exit %d: %s", args, code, errOut)
	}
	return out
}

// order returns active ids in display order.
func (h *harness) order() []int {
	h.t.Helper()
	var res ListResult
	if err := json.Unmarshal([]byte(h.ok("list", "--all", "--json")), &res); err != nil {
		h.t.Fatal(err)
	}
	var ids []int
	for _, it := range res.Items {
		ids = append(ids, it.ID)
	}
	return ids
}

func equal(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (h *harness) wantOrder(want ...int) {
	h.t.Helper()
	if got := h.order(); !equal(got, want) {
		h.t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestAddPlacesByPriority(t *testing.T) {
	h := newHarness(t)
	h.ok("add", "a")                              // 1 p2
	h.ok("add", "b", "--priority", "p1")          // 2 p1
	h.ok("add", "--priority=p3", "c")             // 3 p3, flag before positional
	h.ok("add", "d", "--priority", "p1", "--top") // 4 p1 first
	h.wantOrder(4, 2, 1, 3)
}

func TestMove(t *testing.T) {
	h := newHarness(t)
	for _, t := range []string{"a", "b", "c", "d"} {
		h.ok("add", t)
	}
	h.ok("move", "4", "--before", "2")
	h.wantOrder(1, 4, 2, 3)
	h.ok("move", "1", "--bottom")
	h.wantOrder(4, 2, 3, 1)
	h.ok("move", "1", "--to", "2")
	h.wantOrder(4, 1, 2, 3)
	h.ok("move", "4", "--after", "3")
	h.wantOrder(1, 2, 3, 4)
	h.ok("move", "3", "--priority", "p1", "--top")
	h.wantOrder(3, 1, 2, 4)
	h.ok("move", "2", "--after", "3") // joins p1
	h.wantOrder(3, 2, 1, 4)
	if _, _, code := h.run("move", "2", "--top", "--bottom"); code != 2 {
		t.Fatalf("two modes: exit %d, want 2", code)
	}
	if _, _, code := h.run("move", "2", "--before", "2"); code != 1 {
		t.Fatalf("self-relative: exit %d, want 1", code)
	}
}

func TestEditPriorityMovesToBottom(t *testing.T) {
	h := newHarness(t)
	h.ok("add", "a", "--priority", "p1")
	h.ok("add", "b", "--priority", "p1")
	h.ok("add", "c")
	h.ok("edit", "3", "--priority", "p1", "--title", "c2")
	h.wantOrder(1, 2, 3)
	if out := h.ok("show", "3"); !strings.Contains(out, "p1 |") || !strings.Contains(out, "c2") {
		t.Fatalf("show = %q", out)
	}
}

func TestArchiveAndReopen(t *testing.T) {
	h := newHarness(t)
	h.ok("add", "a")
	h.ok("add", "b")
	h.ok("done", "1")
	h.ok("drop", "2", "--reason", "dup")
	if out := h.ok("list"); !strings.Contains(out, "No active items.") {
		t.Fatalf("list = %q", out)
	}
	out := h.ok("archive", "--status", "dropped")
	if !strings.Contains(out, "✗ dropped") || !strings.Contains(out, ": dup") || strings.Contains(out, "  1  a") {
		t.Fatalf("archive = %q", out)
	}
	h.ok("reopen", "1")
	h.wantOrder(1)
	var it Item
	json.Unmarshal([]byte(h.ok("show", "1", "--json")), &it)
	if it.Status != "" || it.Closed != "" {
		t.Fatalf("reopened item keeps status: %+v", it)
	}
}

func TestListLimitSnoozeAndArea(t *testing.T) {
	h := newHarness(t)
	h.ok("add", "a", "--area", "ci-platform")
	h.ok("add", "b")
	h.ok("add", "c")
	h.ok("snooze", "2", "2999-01-01")
	out := h.ok("list", "--limit", "1")
	if !strings.Contains(out, "── P2 (2) ") || !strings.Contains(out, "(1 more not shown; 1 snoozed; use list --all)") {
		t.Fatalf("list = %q", out)
	}
	if out := h.ok("list", "--area", "ci-platform"); !strings.Contains(out, "a  [ci-platform]") || strings.Contains(out, "  3  c") {
		t.Fatalf("area list = %q", out)
	}
	if out := h.ok("list", "--all"); !strings.Contains(out, "⏸ snoozed until 2999-01-01") {
		t.Fatalf("list --all = %q", out)
	}
	h.ok("snooze", "2", "none")
	h.wantOrder(1, 2, 3)
	if _, errOut, code := h.run("add", "x", "--area", "nope"); code != 1 || !strings.Contains(errOut, "ci-platform") {
		t.Fatalf("unknown area: exit %d, %q", code, errOut)
	}
}

func TestNoteAndFormat(t *testing.T) {
	h := newHarness(t)
	h.ok("add", "a", "--link", "https://x", "--link", "https://y")
	h.ok("note", "#1", "hello")
	out := h.ok()
	want := "       ↗ https://x\n       ↗ https://y\n       • hello  ("
	if !strings.Contains(out, "    1  a\n"+want) {
		t.Fatalf("list = %q", out)
	}
}

func TestReadsExistingFileFormat(t *testing.T) {
	h := newHarness(t)
	data := `{"next_id": 3, "items": [{"id": 2, "title": "kept", "priority": "p1", "area": null,
	  "links": [], "notes": [{"date": "2026-12-04", "text": "n"}], "created": "2026-12-04T14:15:24"}],
	  "archive": [{"id": 1, "title": "old", "priority": "p2", "area": "ci-platform", "links": [], "notes": [],
	  "created": "2026-12-01T00:00:00", "status": "done", "closed": "2026-12-02"}]}`
	os.WriteFile(h.file, []byte(data), 0o644)
	h.ok("add", "new")
	h.wantOrder(2, 3)
	if out := h.ok("archive", "--since", "2026-12-01"); !strings.Contains(out, "✓ done 2026-12-02") {
		t.Fatalf("archive = %q", out)
	}
}

func TestUsageErrors(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{
		{"bogus"}, {"add"}, {"add", "x", "--priority", "high"}, {"add", "x", "--wat"},
		{"done", "abc"}, {"snooze", "1", "tomorrow"}, {"list", "--limit"},
	} {
		if _, _, code := h.run(args...); code != 2 {
			t.Errorf("todo %v: exit %d, want 2", args, code)
		}
	}
	if _, _, code := h.run("done", "99"); code != 1 {
		t.Errorf("missing id: exit %d, want 1", code)
	}
}
