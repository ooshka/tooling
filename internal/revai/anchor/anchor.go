// Package anchor re-places line ranges after the code under them has moved:
// first by finding the range's snippet, then by mapping its lines through a
// diff.
package anchor

import (
	"regexp"
	"strconv"
	"strings"
)

// Hunk is one change in a unified diff with zero context: OldCount lines
// from OldStart replaced by NewCount lines from NewStart. A count of zero
// places the start just before the change.
type Hunk struct {
	OldStart, OldCount int
	NewStart, NewCount int
}

var hunkRE = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// ParseHunks reads the hunks of a single-file `git diff -U0`.
func ParseHunks(diff string) []Hunk {
	var hunks []Hunk
	for _, line := range strings.Split(diff, "\n") {
		m := hunkRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		num := func(s string, fallback int) int {
			if s == "" {
				return fallback
			}
			n, _ := strconv.Atoi(s)
			return n
		}
		hunks = append(hunks, Hunk{
			OldStart: num(m[1], 0), OldCount: num(m[2], 1),
			NewStart: num(m[3], 0), NewCount: num(m[4], 1),
		})
	}
	return hunks
}

// MapLine maps an old line number to the new file, or reports false when the
// line was removed or rewritten.
func MapLine(hunks []Hunk, line int) (int, bool) {
	delta := 0
	for _, h := range hunks {
		if h.OldCount == 0 {
			// Pure insertion after line OldStart.
			if line > h.OldStart {
				delta += h.NewCount
			}
			continue
		}
		if line < h.OldStart {
			break
		}
		if line < h.OldStart+h.OldCount {
			return 0, false
		}
		delta += h.NewCount - h.OldCount
	}
	return line + delta, true
}

// MapRange maps an old range to the new file, shrinking it to the lines that
// survived. It reports false when none did.
func MapRange(hunks []Hunk, start, end int) (int, int, bool) {
	first, last := 0, 0
	for l := start; l <= end; l++ {
		if n, ok := MapLine(hunks, l); ok {
			if first == 0 {
				first = n
			}
			last = n
		}
	}
	return first, last, first != 0
}

// Find returns the 1-based line of every place the snippet's lines appear
// consecutively in lines, comparing with surrounding whitespace ignored. A
// snippet with no text matches nowhere.
func Find(lines []string, snippet string) []int {
	want := strings.Split(snippet, "\n")
	blank := true
	for i := range want {
		want[i] = strings.TrimSpace(want[i])
		if want[i] != "" {
			blank = false
		}
	}
	if blank {
		return nil
	}
	var out []int
	for i := 0; i+len(want) <= len(lines); i++ {
		match := true
		for j, w := range want {
			if strings.TrimSpace(lines[i+j]) != w {
				match = false
				break
			}
		}
		if match {
			out = append(out, i+1)
		}
	}
	return out
}

// Placement is where a range belongs in the new file.
type Placement struct {
	Start, End int
	// How: "snippet" (found once), "diff" (mapped through the diff, choosing
	// among several snippet matches when there are some) or "" when the range
	// could not be placed.
	How string
}

// Place finds the new position of the old range start..end whose text was
// snippet, given the new file's lines and the diff from old to new.
func Place(lines []string, snippet string, hunks []Hunk, start, end int) Placement {
	size := end - start
	matches := Find(lines, snippet)
	if len(matches) == 1 {
		return Placement{matches[0], matches[0] + size, "snippet"}
	}
	first, last, ok := MapRange(hunks, start, end)
	if !ok {
		return Placement{}
	}
	if len(matches) > 1 {
		for _, m := range matches {
			if m == first {
				return Placement{m, m + size, "diff"}
			}
		}
		return Placement{}
	}
	return Placement{first, last, "diff"}
}
