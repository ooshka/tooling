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

	"github.com/ooshka/tooling/internal/revai/model"
	"github.com/ooshka/tooling/internal/revai/store"
)

// State describes the active run of a review's agent. It lives in the
// review's agent.json while the run holds the run lock.
type State struct {
	PID       int      `json:"pid"`
	Request   Request  `json:"request"`
	StartedAt string   `json:"started_at"`
	Threads   []string `json:"threads"`
	Cancelled bool     `json:"cancelled,omitempty"`
}

// Pending reports whether the active run will answer t.
func (s *State) Pending(t model.Thread) bool {
	return s != nil && slices.Contains(s.Threads, t.ID)
}

// Outcome is what one `revai agent review|reply|audit` invocation did.
type Outcome struct {
	// Cancelled: the run was stopped by `revai agent cancel`.
	Cancelled bool     `json:"cancelled"`
	Runs      []Result `json:"runs"`
	// Held lists the threads an audit left out because they wait on the agent
	// or have unposted sends, though the code may have changed under them.
	Held []string `json:"held,omitempty"`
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

// Run asks the review's agent to review the change, reply to every thread
// waiting on it, or audit the threads on the PR. Only one run is active per review: a request made while one
// is running is refused, and the developer asks again once it finishes. A
// reply or audit run with no thread to work on does nothing.
func Run(r store.Review, req Request, opts Options) (Outcome, error) {
	out := Outcome{Runs: []Result{}}
	if err := r.Ensure(); err != nil {
		return out, err
	}
	lock, err := tryRunLock(r)
	if err != nil {
		return out, err
	}
	if lock == nil {
		return out, Error{"the agent is already running; wait for it to finish or revai agent cancel"}
	}
	defer lock.Close()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	opts.Signals = sigs

	ids := []string{}
	switch req {
	case Reply:
		ids, err = waitingOnAgent(r)
	case Audit:
		ids, out.Held, err = toAudit(r)
	}
	if err != nil {
		return out, err
	}
	if req != Review && len(ids) == 0 {
		return out, nil
	}
	err = withState(r, func(*State) *State {
		return &State{PID: os.Getpid(), Request: req, StartedAt: model.Now(), Threads: ids}
	})
	if err != nil {
		return out, err
	}
	res, runErr := runOnce(r, req, ids, opts)
	err = withState(r, func(s *State) *State {
		if s != nil {
			out.Cancelled = s.Cancelled
		}
		return nil
	})
	switch {
	case err != nil:
		return out, err
	case out.Cancelled:
		return out, nil
	case runErr != nil:
		return out, runErr
	}
	out.Runs = append(out.Runs, res)
	return out, nil
}

// Cancel stops the active run.
func Cancel(r store.Review) (*State, error) {
	cur, err := Current(r)
	if err != nil || cur == nil {
		return nil, err
	}
	err = withState(r, func(s *State) *State {
		if s == nil {
			return nil
		}
		s.Cancelled = true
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
