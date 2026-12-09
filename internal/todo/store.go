// Package todo implements the todo CLI: a global list of items in p1/p2/p3
// priority buckets, with a hand-set order inside each bucket.
package todo

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Priorities in display order, highest first.
var Priorities = []string{"p1", "p2", "p3"}

type Note struct {
	Date string `json:"date"`
	Text string `json:"text"`
}

type Item struct {
	ID          int      `json:"id"`
	Title       string   `json:"title"`
	Priority    string   `json:"priority"`
	Links       []string `json:"links"`
	Notes       []Note   `json:"notes"`
	Created     string   `json:"created"`
	SnoozeUntil *string  `json:"snooze_until,omitempty"`
	Status      string   `json:"status,omitempty"`
	Closed      string   `json:"closed,omitempty"`
	Reason      string   `json:"reason,omitempty"`
}

// DB is the whole store. The order of Items is the order within each bucket.
// Active ids are unique; an archived item keeps the id it had when closed, so
// several archived items may share one.
type DB struct {
	Items   []*Item `json:"items"`
	Archive []*Item `json:"archive"`
}

func today() string { return time.Now().Format("2006-01-02") }

func validPriority(p string) bool {
	for _, q := range Priorities {
		if p == q {
			return true
		}
	}
	return false
}

// Snoozed reports whether the item is hidden from the default summary today.
func (it *Item) Snoozed() bool {
	return it.SnoozeUntil != nil && *it.SnoozeUntil > today()
}

// Store is the on-disk location of the list. Every command holds an exclusive
// lock on Path+".lock" for its whole read-modify-write, so an agent and an
// editor client can run commands at the same time.
type Store struct {
	Path string
}

// DefaultPath is $TODO_FILE, else $XDG_DATA_HOME/todo/todo.json, else
// ~/.local/share/todo/todo.json.
func DefaultPath(getenv func(string) string) string {
	if p := getenv("TODO_FILE"); p != "" {
		return p
	}
	base := getenv("XDG_DATA_HOME")
	if base == "" {
		base = filepath.Join(getenv("HOME"), ".local", "share")
	}
	return filepath.Join(base, "todo", "todo.json")
}

// With loads the list under lock, runs fn, and saves if fn reports a change.
func (s Store) With(fn func(db *DB) (changed bool, err error)) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	db, err := s.load()
	if err != nil {
		return err
	}
	changed, err := fn(db)
	if err != nil || !changed {
		return err
	}
	return s.save(db)
}

func (s Store) load() (*DB, error) {
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return &DB{Items: []*Item{}, Archive: []*Item{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var db DB
	if err := json.Unmarshal(data, &db); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path, err)
	}
	if db.Items == nil {
		db.Items = []*Item{}
	}
	if db.Archive == nil {
		db.Archive = []*Item{}
	}
	return &db, nil
}

func (s Store) save(db *DB) error {
	data, err := json.MarshalIndent(db, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.Path), ".todo-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.Path)
}

// FreeID returns the smallest positive id no active item holds.
func (db *DB) FreeID() int {
	used := make(map[int]bool, len(db.Items))
	for _, it := range db.Items {
		used[it.ID] = true
	}
	id := 1
	for used[id] {
		id++
	}
	return id
}

// FindArchived returns the most recently closed archived item with the given id.
func (db *DB) FindArchived(id int) (*Item, error) {
	for i := len(db.Archive) - 1; i >= 0; i-- {
		if db.Archive[i].ID == id {
			return db.Archive[i], nil
		}
	}
	return nil, fmt.Errorf("no archived item with id %d", id)
}

// Find returns the active item with the given id.
func (db *DB) Find(id int) (*Item, error) {
	for _, it := range db.Items {
		if it.ID == id {
			return it, nil
		}
	}
	return nil, fmt.Errorf("no active item with id %d", id)
}

// Bucket returns the active items of one priority in their order.
func (db *DB) Bucket(priority string) []*Item {
	var out []*Item
	for _, it := range db.Items {
		if it.Priority == priority {
			out = append(out, it)
		}
	}
	return out
}

func indexOf(items []*Item, it *Item) int {
	for i, x := range items {
		if x == it {
			return i
		}
	}
	return -1
}

func (db *DB) remove(it *Item) {
	if i := indexOf(db.Items, it); i >= 0 {
		db.Items = append(db.Items[:i], db.Items[i+1:]...)
	}
}

// Place puts it at 0-based position index within its priority bucket; a
// negative index or one past the end means last.
func (db *DB) Place(it *Item, index int) {
	db.remove(it)
	peers := db.Bucket(it.Priority)
	var pos int
	switch {
	case index < 0 || index >= len(peers):
		if len(peers) > 0 {
			pos = indexOf(db.Items, peers[len(peers)-1]) + 1
		} else {
			pos = len(db.Items)
		}
	default:
		pos = indexOf(db.Items, peers[index])
	}
	db.Items = append(db.Items, nil)
	copy(db.Items[pos+1:], db.Items[pos:])
	db.Items[pos] = it
}

// Close moves an active item to the archive with status "done" or "dropped".
func (db *DB) Close(it *Item, status, reason string) {
	db.remove(it)
	it.Status = status
	it.Closed = today()
	it.Reason = reason
	db.Archive = append(db.Archive, it)
}

// Reopen moves the most recently closed archived item with the given id back
// to the end of its bucket under the smallest free id.
func (db *DB) Reopen(id int) (*Item, error) {
	it, err := db.FindArchived(id)
	if err != nil {
		return nil, err
	}
	i := indexOf(db.Archive, it)
	db.Archive = append(db.Archive[:i], db.Archive[i+1:]...)
	it.Status, it.Closed, it.Reason = "", "", ""
	it.ID = db.FreeID()
	db.Place(it, -1)
	return it, nil
}
