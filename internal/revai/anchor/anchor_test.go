package anchor

import (
	"reflect"
	"testing"
)

const diff = `diff --git a/f b/f
--- a/f
+++ b/f
@@ -2,0 +3,2 @@ ctx
+inserted one
+inserted two
@@ -5,2 +7 @@
-old five
-old six
+new
@@ -10 +11,0 @@
-gone
`

func TestParseHunks(t *testing.T) {
	want := []Hunk{{2, 0, 3, 2}, {5, 2, 7, 1}, {10, 1, 11, 0}}
	if got := ParseHunks(diff); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestMapLine(t *testing.T) {
	hunks := ParseHunks(diff)
	cases := map[int]any{
		1: 1, 2: 2, // before any change
		3: 5, 4: 6, // after two inserted lines
		5: false, 6: false, // rewritten
		7: 8, 9: 10, // +2 -2 +1
		10: false,      // removed
		11: 11, 20: 20, // +2 -2 +1 -1
	}
	for old, want := range cases {
		got, ok := MapLine(hunks, old)
		if want == false {
			if ok {
				t.Errorf("line %d: mapped to %d, want removed", old, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("line %d: got %d %v, want %v", old, got, ok, want)
		}
	}
}

func TestMapRange(t *testing.T) {
	hunks := ParseHunks(diff)
	check := func(start, end, wantStart, wantEnd int, wantOK bool) {
		t.Helper()
		s, e, ok := MapRange(hunks, start, end)
		if s != wantStart || e != wantEnd || ok != wantOK {
			t.Errorf("%d-%d: got %d-%d %v", start, end, s, e, ok)
		}
	}
	check(3, 4, 5, 6, true)
	check(4, 7, 6, 8, true)  // middle rewritten: keep the ends that survived
	check(5, 6, 0, 0, false) // all rewritten
}

func TestFind(t *testing.T) {
	lines := []string{"a", "  b", "c", "a", "b ", "x"}
	if got := Find(lines, "a\nb"); !reflect.DeepEqual(got, []int{1, 4}) {
		t.Errorf("got %v", got)
	}
	if got := Find(lines, "c"); !reflect.DeepEqual(got, []int{3}) {
		t.Errorf("got %v", got)
	}
	if got := Find(lines, "  \n"); got != nil {
		t.Errorf("blank snippet matched %v", got)
	}
	if got := Find(lines, "x\ny"); got != nil {
		t.Errorf("snippet past the end matched %v", got)
	}
}

func TestPlace(t *testing.T) {
	hunks := ParseHunks(diff)
	lines := []string{"1", "2", "ins", "ins", "target", "other", "new", "dup", "9", "dup", "11"}

	if p := Place(lines, "target\nother", nil, 1, 2); p != (Placement{5, 6, "snippet"}) {
		t.Errorf("unique snippet: %+v", p)
	}
	// Two matches: the diff picks the one the old line maps to (7 -> 8).
	if p := Place(lines, "dup", hunks, 7, 7); p != (Placement{8, 8, "diff"}) {
		t.Errorf("ambiguous snippet: %+v", p)
	}
	// Two matches, neither where the diff says: unplaceable.
	if p := Place(lines, "dup", hunks, 1, 1); p != (Placement{}) {
		t.Errorf("ambiguous snippet off the mapped line: %+v", p)
	}
	// Snippet gone, lines survived: follow the diff.
	if p := Place(lines, "changed text", hunks, 3, 4); p != (Placement{5, 6, "diff"}) {
		t.Errorf("snippet gone: %+v", p)
	}
	// Snippet gone, lines removed.
	if p := Place(lines, "changed text", hunks, 10, 10); p != (Placement{}) {
		t.Errorf("removed: %+v", p)
	}
}
