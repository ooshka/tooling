package agent

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"revai/internal/model"
	"revai/internal/store"
)

// State describes the active run of a review's agent. It lives in the
// review's agent.json while the run holds the run lock.
type State struct {
	PID       int      `json:"pid"`
	Request   Request  `json:"request"`
	StartedAt string   `json:"started_at"`
	Threads   []string `json:"threads"`
	// Next is the follow-up requested while this run was active.
	Next      Request `json:"next,omitempty"`
	Cancelled bool    `json:"cancelled,omitempty"`
}

// Pending reports whether t will be answered by the active run or its
// follow-up.
func (s *State) Pending(t model.Thread) bool {
	if s == nil {
		return false
	}
	if slices.Contains(s.Threads, t.ID) {
		return true
	}
	return s.Next == Reply && t.WaitingOn() == "agent"
}

// Outcome is what one `revai agent review|reply` invocation did.
type Outcome struct {
	// Queued: another run was active and will run this request after it.
	Queued bool `json:"queued"`
	// Cancelled: the run was stopped by `revai agent cancel`.
	Cancelled bool     `json:"cancelled"`
	Runs      []Result `json:"runs"`
}

func statePath(r store.Review) string { return filepath.Join(r.Path, "agent.json") }

func openLock(r store.Review, name string) (*os.File, error) {
	if err := os.MkdirAll(r.Path, 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(r.Path, name), os.O_CREATE|os.O_RDWR, 0o644)
}

// tryRunLock takes the run lock without waiting; it returns nil when another
// process holds it.
func tryRunLock(r store.Review) (*os.File, error) {
	f, err := openLock(r, ".agent.lock")
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, nil
	}
	return f, nil
}

// withState runs fn on agent.json under the state lock, which is held only
// for the read-modify-write. fn gets nil when there is no state file; it
// returns the state to write, or nil to remove the file.
func withState(r store.Review, fn func(*State) *State) error {
	lock, err := openLock(r, ".agent.state.lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	var cur *State
	var st State
	if err := store.ReadJSON(statePath(r), &st); err == nil {
		cur = &st
	} else if !errors.Is(err, fs.ErrNotExist) {
		var syntax *json.SyntaxError
		if !errors.As(err, &syntax) {
			return err
		}
	}
	next := fn(cur)
	if next == nil {
		if err := os.Remove(statePath(r)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return store.WriteJSON(statePath(r), next)
}

// Current returns the active run, or nil when none is running. A state file
// left by a run that died is ignored.
func Current(r store.Review) (*State, error) {
	if _, err := os.Stat(statePath(r)); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	lock, err := tryRunLock(r)
	if err != nil {
		return nil, err
	}
	if lock != nil {
		lock.Close()
		return nil, nil
	}
	var cur *State
	err = withState(r, func(s *State) *State { cur = s; return s })
	return cur, err
}

func waitingOnAgent(r store.Review) ([]string, error) {
	threads, err := r.Threads()
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, t := range threads {
		if t.WaitingOn() == "agent" {
			ids = append(ids, t.ID)
		}
	}
	return ids, nil
}

// Run asks the review's agent to review the change or reply to every thread
// waiting on it. When a run is already active, the request is recorded as
// that run's follow-up and Run returns at once: however many requests arrive
// during a run, one follow-up run serves them all ("review" outranks
// "reply"). A reply run with no thread waiting does nothing. A failed or
// cancelled run drops its follow-up.
func Run(r store.Review, req Request, opts Options) (Outcome, error) {
	var out Outcome
	if err := r.Ensure(); err != nil {
		return out, err
	}
	var lock *os.File
	for deadline := time.Now().Add(5 * time.Second); ; {
		var err error
		if lock, err = tryRunLock(r); err != nil {
			return out, err
		}
		if lock != nil {
			break
		}
		queued := false
		err = withState(r, func(s *State) *State {
			if s == nil {
				return nil
			}
			if s.Next != Review {
				s.Next = req
			}
			queued = true
			return s
		})
		if err != nil || queued {
			out.Queued = queued
			return out, err
		}
		// The active run is finishing; take over once it lets go.
		if time.Now().After(deadline) {
			return out, Error{"the agent run lock is held but the run has no state"}
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer lock.Close()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	opts.Signals = sigs

	for {
		ids := []string{}
		if req == Reply {
			var err error
			if ids, err = waitingOnAgent(r); err != nil {
				return out, err
			}
		}
		err := withState(r, func(*State) *State {
			return &State{PID: os.Getpid(), Request: req, StartedAt: model.Now(), Threads: ids}
		})
		if err != nil {
			return out, err
		}
		var runErr error
		if req == Review || len(ids) > 0 {
			var res Result
			res, runErr = runOnce(r, req, opts)
			if runErr == nil {
				out.Runs = append(out.Runs, res)
			}
		}
		// Deciding to stop and removing the state happen under one lock, so a
		// request either lands as this run's follow-up or finds no run.
		var next Request
		err = withState(r, func(s *State) *State {
			if s == nil {
				return nil
			}
			out.Cancelled, next = s.Cancelled, s.Next
			if out.Cancelled || runErr != nil || next == "" {
				return nil
			}
			s.Next = ""
			return s
		})
		switch {
		case err != nil:
			return out, err
		case out.Cancelled:
			return out, nil
		case runErr != nil:
			return out, runErr
		case next == "":
			return out, nil
		}
		req = next
	}
}

// Cancel stops the active run and drops its follow-up.
func Cancel(r store.Review) (*State, error) {
	cur, err := Current(r)
	if err != nil || cur == nil {
		return nil, err
	}
	err = withState(r, func(s *State) *State {
		if s == nil {
			return nil
		}
		s.Cancelled, s.Next = true, ""
		return s
	})
	if err != nil {
		return nil, err
	}
	return cur, syscall.Kill(cur.PID, syscall.SIGTERM)
}

// Running reports whether an agent run holds the review's run lock.
func Running(r store.Review) (bool, error) {
	lock, err := tryRunLock(r)
	if err != nil {
		return false, err
	}
	if lock == nil {
		return true, nil
	}
	return false, lock.Close()
}
