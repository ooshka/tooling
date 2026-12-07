package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func (f *fixture) reviewDir() string {
	f.t.Helper()
	return f.obj(nil, "status")["path"].(string)
}

func TestClearWithYes(t *testing.T) {
	f := newFixture(t, "")
	f.ok(in("hello"), "new", "--path", "app.py", "--lines", "2-2")
	f.ok(in("brief"), "context", "--set")
	dir := f.reviewDir()
	f.ok(nil, "clear", "--yes")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("review dir still exists: %v", err)
	}
	if got := f.list(); len(got) != 0 {
		t.Fatalf("threads after clear: %v", got)
	}
	contains(t, f.fails(nil, "clear", "--yes"), "no review")
}

func TestClearPrompts(t *testing.T) {
	f := newFixture(t, "")
	f.ok(in("hello"), "new", "--path", "app.py", "--lines", "2-2")
	dir := f.reviewDir()
	ask := func(answer string) (int, string) {
		var out, errb bytes.Buffer
		code := Main([]string{"clear"}, Env{Stdin: strings.NewReader(answer), StdinTTY: true,
			Stdout: &out, Stderr: &errb, Cwd: f.cwd, DataHome: f.data})
		return code, errb.String()
	}
	code, errs := ask("n\n")
	if code != 1 || !strings.Contains(errs, "[y/N]") {
		t.Fatalf("declined clear: code %d, %q", code, errs)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("declined clear removed the review: %v", err)
	}
	if code, errs = ask("y\n"); code != 0 {
		t.Fatalf("confirmed clear: code %d, %q", code, errs)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("review dir still exists: %v", err)
	}
}

func TestClearNeedsYesWithoutTerminal(t *testing.T) {
	f := newFixture(t, "")
	f.ok(in("hello"), "new", "--path", "app.py", "--lines", "2-2")
	contains(t, f.fails(in(""), "clear"), "--yes")
	f.agent = true
	contains(t, f.fails(nil, "clear", "--yes"), "not available to the review agent")
}
