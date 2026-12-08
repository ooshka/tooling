package todo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const usage = `usage: todo [command] [args]

  list [--limit N] [--all] [--area SLUG] [--json]   summary by bucket (default command)
  add TITLE [--priority p1|p2|p3] [--top] [--area SLUG] [--link URL]...
  edit ID [--title T] [--priority P] [--area SLUG|none] [--add-link URL]...
  move ID (--top|--bottom|--to N|--before ID|--after ID) [--priority P]
  note ID TEXT
  snooze ID YYYY-MM-DD|none
  done ID
  drop ID [--reason R]
  reopen ID
  archive [--since YYYY-MM-DD] [--status done|dropped] [--area SLUG] [--json]
  show ID [--json]
  areas [--json]

Data: $TODO_FILE, default ~/.local/share/todo/todo.json.
Areas: *.md nodes in $TODO_AREAS_DIR, default ~/projects/org/graph/areas.
`

// Env is what the CLI reads from its process.
type Env struct {
	Getenv func(string) string
	Stdout io.Writer
	Stderr io.Writer
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

// Main runs one command and returns the process exit code.
func Main(args []string, env Env) int {
	err := run(args, env)
	var ue usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		fmt.Fprintf(env.Stderr, "todo: %s\n\n%s", ue.msg, usage)
		return 2
	default:
		fmt.Fprintf(env.Stderr, "todo: %s\n", err)
		return 1
	}
}

type app struct {
	store    Store
	areasDir string
	out      io.Writer
}

func run(args []string, env Env) error {
	areasDir := env.Getenv("TODO_AREAS_DIR")
	if areasDir == "" {
		areasDir = filepath.Join(env.Getenv("HOME"), "projects", "org", "graph", "areas")
	}
	a := app{store: Store{Path: DefaultPath(env.Getenv)}, areasDir: areasDir, out: env.Stdout}
	cmd := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	handlers := map[string]func([]string) error{
		"list": a.list, "add": a.add, "edit": a.edit, "move": a.move,
		"note": a.note, "snooze": a.snooze, "done": a.done, "drop": a.drop,
		"reopen": a.reopen, "archive": a.archive, "show": a.show, "areas": a.areas,
	}
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Fprint(env.Stdout, usage)
		return nil
	}
	h, ok := handlers[cmd]
	if !ok {
		return usageError{fmt.Sprintf("unknown command %q", cmd)}
	}
	return h(args)
}

// flagSpec names a command's flags: bool flags take no value, multi flags may repeat.
type flagSpec struct {
	bools  []string
	values []string
	multi  []string
}

type parsed struct {
	pos   []string
	bools map[string]bool
	vals  map[string][]string
}

func (p parsed) val(name string) (string, bool) {
	v, ok := p.vals[name]
	if !ok {
		return "", false
	}
	return v[len(v)-1], true
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// parse accepts flags anywhere among positionals, as --name value or --name=value.
func parse(args []string, spec flagSpec) (parsed, error) {
	p := parsed{bools: map[string]bool{}, vals: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			p.pos = append(p.pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "--") {
			p.pos = append(p.pos, arg)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		switch {
		case contains(spec.bools, name):
			if hasValue {
				return p, usageError{fmt.Sprintf("--%s takes no value", name)}
			}
			p.bools[name] = true
		case contains(spec.values, name), contains(spec.multi, name):
			if !hasValue {
				if i+1 >= len(args) {
					return p, usageError{fmt.Sprintf("--%s needs a value", name)}
				}
				i++
				value = args[i]
			}
			if contains(spec.values, name) && len(p.vals[name]) > 0 {
				return p, usageError{fmt.Sprintf("--%s given twice", name)}
			}
			p.vals[name] = append(p.vals[name], value)
		default:
			return p, usageError{fmt.Sprintf("unknown flag --%s", name)}
		}
	}
	return p, nil
}

func parseWith(args []string, spec flagSpec, npos int, names string) (parsed, error) {
	p, err := parse(args, spec)
	if err == nil && len(p.pos) != npos {
		err = usageError{fmt.Sprintf("expected %s", names)}
	}
	return p, err
}

func parseID(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
	if err != nil {
		return 0, usageError{fmt.Sprintf("expected an item id, got %q", s)}
	}
	return n, nil
}

func parsePriority(s string) (string, error) {
	if !validPriority(s) {
		return "", usageError{fmt.Sprintf("priority must be one of %s, got %q", strings.Join(Priorities, ", "), s)}
	}
	return s, nil
}

func parseDate(s string) (*string, error) {
	if s == "" || s == "none" {
		return nil, nil
	}
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return nil, usageError{fmt.Sprintf("expected YYYY-MM-DD or 'none', got %q", s)}
	}
	return &s, nil
}

func (a app) checkArea(s string) (*string, error) {
	if s == "" || s == "none" {
		return nil, nil
	}
	known := LoadAreas(a.areasDir)
	if len(known) == 0 {
		return &s, nil
	}
	var slugs []string
	for _, k := range known {
		if k.Slug == s {
			return &s, nil
		}
		slugs = append(slugs, k.Slug)
	}
	return nil, fmt.Errorf("unknown area %q; known areas: %s", s, strings.Join(slugs, ", "))
}

func (a app) writeJSON(v any) error {
	enc := json.NewEncoder(a.out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ListResult is the JSON form of list: visible items in display order.
type ListResult struct {
	Items   []*Item `json:"items"`
	Hidden  int     `json:"hidden"`
	Snoozed int     `json:"snoozed"`
}

type bucketView struct {
	priority string
	total    int
	visible  []*Item
}

func (a app) list(args []string) error {
	p, err := parseWith(args, flagSpec{bools: []string{"all", "json"}, values: []string{"limit", "area"}}, 0, "no arguments")
	if err != nil {
		return err
	}
	limit := 10
	if s, ok := p.val("limit"); ok {
		if limit, err = strconv.Atoi(s); err != nil || limit < 0 {
			return usageError{fmt.Sprintf("--limit must be a non-negative number, got %q", s)}
		}
	}
	all := p.bools["all"]
	area, _ := p.val("area")
	return a.store.With(func(db *DB) (bool, error) {
		var views []bucketView
		res := ListResult{Items: []*Item{}}
		for _, prio := range Priorities {
			var items []*Item
			for _, it := range db.Bucket(prio) {
				if (all || !it.Snoozed()) && (area == "" || (it.Area != nil && *it.Area == area)) {
					items = append(items, it)
				}
			}
			room := len(items)
			if !all {
				room = max(min(limit-len(res.Items), len(items)), 0)
			}
			res.Hidden += len(items) - room
			views = append(views, bucketView{prio, len(items), items[:room]})
			res.Items = append(res.Items, items[:room]...)
		}
		if !all {
			for _, it := range db.Items {
				if it.Snoozed() {
					res.Snoozed++
				}
			}
		}
		if p.bools["json"] {
			return false, a.writeJSON(res)
		}
		var blocks []string
		for _, v := range views {
			if len(v.visible) == 0 {
				continue
			}
			rows := []string{heading(strings.ToUpper(v.priority), v.total)}
			for _, it := range v.visible {
				rows = append(rows, Format(it))
			}
			blocks = append(blocks, strings.Join(rows, "\n"))
		}
		if len(blocks) == 0 {
			fmt.Fprintln(a.out, "No active items.")
		} else {
			fmt.Fprintln(a.out, strings.Join(blocks, "\n\n"))
		}
		var extra []string
		if res.Hidden > 0 {
			extra = append(extra, fmt.Sprintf("%d more not shown", res.Hidden))
		}
		if res.Snoozed > 0 {
			extra = append(extra, fmt.Sprintf("%d snoozed", res.Snoozed))
		}
		if len(extra) > 0 {
			fmt.Fprintf(a.out, "\n(%s; use list --all)\n", strings.Join(extra, "; "))
		}
		return false, nil
	})
}

func (a app) report(label string, it *Item) {
	fmt.Fprintf(a.out, "%s:\n%s\n", label, Format(it))
}

func (a app) add(args []string) error {
	p, err := parseWith(args, flagSpec{bools: []string{"top"}, values: []string{"priority", "area"}, multi: []string{"link"}}, 1, "TITLE")
	if err != nil {
		return err
	}
	prio := "p2"
	if s, ok := p.val("priority"); ok {
		if prio, err = parsePriority(s); err != nil {
			return err
		}
	}
	areaFlag, _ := p.val("area")
	area, err := a.checkArea(areaFlag)
	if err != nil {
		return err
	}
	return a.store.With(func(db *DB) (bool, error) {
		it := &Item{
			ID:       db.NextID,
			Title:    p.pos[0],
			Priority: prio,
			Area:     area,
			Links:    append([]string{}, p.vals["link"]...),
			Notes:    []Note{},
			Created:  time.Now().Format("2006-01-02T15:04:05"),
		}
		db.NextID++
		index := -1
		if p.bools["top"] {
			index = 0
		}
		db.Place(it, index)
		a.report("Added", it)
		return true, nil
	})
}

func (a app) edit(args []string) error {
	p, err := parseWith(args, flagSpec{values: []string{"title", "priority", "area"}, multi: []string{"add-link"}}, 1, "ID")
	if err != nil {
		return err
	}
	id, err := parseID(p.pos[0])
	if err != nil {
		return err
	}
	prio, setPrio := p.val("priority")
	if setPrio {
		if _, err := parsePriority(prio); err != nil {
			return err
		}
	}
	areaFlag, setArea := p.val("area")
	area, err := a.checkArea(areaFlag)
	if err != nil {
		return err
	}
	return a.store.With(func(db *DB) (bool, error) {
		it, err := db.Find(id)
		if err != nil {
			return false, err
		}
		if t, ok := p.val("title"); ok && t != "" {
			it.Title = t
		}
		if setPrio && prio != it.Priority {
			it.Priority = prio
			db.Place(it, -1)
		}
		if setArea {
			it.Area = area
		}
		it.Links = append(it.Links, p.vals["add-link"]...)
		a.report("Updated", it)
		return true, nil
	})
}

func (a app) move(args []string) error {
	p, err := parseWith(args, flagSpec{bools: []string{"top", "bottom"}, values: []string{"to", "before", "after", "priority"}}, 1, "ID")
	if err != nil {
		return err
	}
	id, err := parseID(p.pos[0])
	if err != nil {
		return err
	}
	modes := 0
	for _, b := range []string{"top", "bottom"} {
		if p.bools[b] {
			modes++
		}
	}
	for _, v := range []string{"to", "before", "after"} {
		if _, ok := p.vals[v]; ok {
			modes++
		}
	}
	if modes != 1 {
		return usageError{"move needs exactly one of --top, --bottom, --to, --before, --after"}
	}
	prio, setPrio := p.val("priority")
	if setPrio {
		if _, err := parsePriority(prio); err != nil {
			return err
		}
	}
	return a.store.With(func(db *DB) (bool, error) {
		it, err := db.Find(id)
		if err != nil {
			return false, err
		}
		if setPrio {
			it.Priority = prio
		}
		index := -1
		switch {
		case p.bools["top"]:
			index = 0
		case p.bools["bottom"]:
		default:
			if s, ok := p.val("to"); ok {
				n, err := strconv.Atoi(s)
				if err != nil {
					return false, usageError{fmt.Sprintf("--to must be a position, got %q", s)}
				}
				index = max(n-1, 0)
				break
			}
			ref, after := p.val("after")
			if !after {
				ref, _ = p.val("before")
			}
			otherID, err := parseID(ref)
			if err != nil {
				return false, err
			}
			other, err := db.Find(otherID)
			if err != nil {
				return false, err
			}
			if other == it {
				return false, errors.New("cannot move an item relative to itself")
			}
			it.Priority = other.Priority
			db.remove(it)
			index = indexOf(db.Bucket(it.Priority), other)
			if after {
				index++
			}
		}
		db.Place(it, index)
		fmt.Fprintf(a.out, "%s order now:\n", strings.ToUpper(it.Priority))
		for n, peer := range db.Bucket(it.Priority) {
			mark := ""
			if peer == it {
				mark = "   <- moved"
			}
			fmt.Fprintf(a.out, "%d. #%d %s%s\n", n+1, peer.ID, peer.Title, mark)
		}
		return true, nil
	})
}

func (a app) note(args []string) error {
	p, err := parseWith(args, flagSpec{}, 2, "ID TEXT")
	if err != nil {
		return err
	}
	id, err := parseID(p.pos[0])
	if err != nil {
		return err
	}
	return a.store.With(func(db *DB) (bool, error) {
		it, err := db.Find(id)
		if err != nil {
			return false, err
		}
		it.Notes = append(it.Notes, Note{Date: today(), Text: p.pos[1]})
		a.report("Noted", it)
		return true, nil
	})
}

func (a app) snooze(args []string) error {
	p, err := parseWith(args, flagSpec{}, 2, "ID YYYY-MM-DD|none")
	if err != nil {
		return err
	}
	id, err := parseID(p.pos[0])
	if err != nil {
		return err
	}
	until, err := parseDate(p.pos[1])
	if err != nil {
		return err
	}
	return a.store.With(func(db *DB) (bool, error) {
		it, err := db.Find(id)
		if err != nil {
			return false, err
		}
		it.SnoozeUntil = until
		a.report("Snoozed", it)
		return true, nil
	})
}

func (a app) closeItem(args []string, status string, spec flagSpec) error {
	p, err := parseWith(args, spec, 1, "ID")
	if err != nil {
		return err
	}
	id, err := parseID(p.pos[0])
	if err != nil {
		return err
	}
	reason, _ := p.val("reason")
	return a.store.With(func(db *DB) (bool, error) {
		it, err := db.Find(id)
		if err != nil {
			return false, err
		}
		db.Close(it, status, reason)
		a.report("Archived as "+status, it)
		return true, nil
	})
}

func (a app) done(args []string) error { return a.closeItem(args, "done", flagSpec{}) }

func (a app) drop(args []string) error {
	return a.closeItem(args, "dropped", flagSpec{values: []string{"reason"}})
}

func (a app) reopen(args []string) error {
	p, err := parseWith(args, flagSpec{}, 1, "ID")
	if err != nil {
		return err
	}
	id, err := parseID(p.pos[0])
	if err != nil {
		return err
	}
	return a.store.With(func(db *DB) (bool, error) {
		it, err := db.Reopen(id)
		if err != nil {
			return false, err
		}
		a.report("Reopened", it)
		return true, nil
	})
}

func (a app) archive(args []string) error {
	p, err := parseWith(args, flagSpec{bools: []string{"json"}, values: []string{"since", "status", "area"}}, 0, "no arguments")
	if err != nil {
		return err
	}
	since, _ := p.val("since")
	if _, err := parseDate(since); err != nil {
		return err
	}
	status, _ := p.val("status")
	if status != "" && status != "done" && status != "dropped" {
		return usageError{fmt.Sprintf("--status must be done or dropped, got %q", status)}
	}
	area, _ := p.val("area")
	return a.store.With(func(db *DB) (bool, error) {
		items := []*Item{}
		for _, it := range db.Archive {
			if (since == "" || it.Closed >= since) && (status == "" || it.Status == status) &&
				(area == "" || (it.Area != nil && *it.Area == area)) {
				items = append(items, it)
			}
		}
		sort.SliceStable(items, func(i, j int) bool { return items[i].Closed > items[j].Closed })
		if p.bools["json"] {
			return false, a.writeJSON(items)
		}
		if len(items) == 0 {
			fmt.Fprintln(a.out, "No archived items match.")
		}
		for _, it := range items {
			fmt.Fprintln(a.out, Format(it))
		}
		return false, nil
	})
}

func (a app) show(args []string) error {
	p, err := parseWith(args, flagSpec{bools: []string{"json"}}, 1, "ID")
	if err != nil {
		return err
	}
	id, err := parseID(p.pos[0])
	if err != nil {
		return err
	}
	return a.store.With(func(db *DB) (bool, error) {
		for _, it := range append(append([]*Item{}, db.Items...), db.Archive...) {
			if it.ID == id {
				if p.bools["json"] {
					return false, a.writeJSON(it)
				}
				fmt.Fprintf(a.out, "%s | %s\n", it.Priority, Format(it))
				return false, nil
			}
		}
		return false, fmt.Errorf("no item with id %d", id)
	})
}

func (a app) areas(args []string) error {
	p, err := parseWith(args, flagSpec{bools: []string{"json"}}, 0, "no arguments")
	if err != nil {
		return err
	}
	known := LoadAreas(a.areasDir)
	if p.bools["json"] {
		if known == nil {
			known = []Area{}
		}
		return a.writeJSON(known)
	}
	if len(known) == 0 {
		fmt.Fprintf(a.out, "No org areas found at %s\n", a.areasDir)
	}
	for _, k := range known {
		fmt.Fprintf(a.out, "%s: %s\n", k.Slug, k.Title)
	}
	return nil
}

const ruleWidth = 60

func heading(label string, count int) string {
	text := fmt.Sprintf("── %s (%d) ", label, count)
	return text + strings.Repeat("─", max(ruleWidth-utf8.RuneCountInString(text), 0))
}

// Format renders one item: a headline row, then detail rows indented under the title.
func Format(it *Item) string {
	const prefix = "  "
	ident := fmt.Sprintf("%3d", it.ID)
	head := prefix + ident + "  " + it.Title
	if it.Area != nil {
		head += "  [" + *it.Area + "]"
	}
	lines := []string{head}
	pad := strings.Repeat(" ", len(prefix)+len(ident)+2)
	if it.Snoozed() {
		lines = append(lines, pad+"⏸ snoozed until "+*it.SnoozeUntil)
	}
	for _, l := range it.Links {
		lines = append(lines, pad+"↗ "+l)
	}
	for _, n := range it.Notes {
		lines = append(lines, fmt.Sprintf("%s• %s  (%s)", pad, n.Text, n.Date))
	}
	if it.Status != "" {
		mark := "✗"
		if it.Status == "done" {
			mark = "✓"
		}
		line := fmt.Sprintf("%s%s %s %s", pad, mark, it.Status, it.Closed)
		if it.Reason != "" {
			line += ": " + it.Reason
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
