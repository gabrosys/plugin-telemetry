package events

import (
	"sync"
	"time"
)

// Key names the runs of one event query on one database.
type Key struct{ Query, Database string }

// State is the window state of one event query on one database.
type State struct {
	Lower   time.Time           // zero until a run succeeds: the next run is a first run
	Upper   time.Time           // the upper bound of the last successful run
	Overlap map[uint64]struct{} // hashes of that run's rows whose event time is in [Upper − tolerance, Upper)
}

// First reports whether the next run is a first run.
func (s *State) First() bool { return s.Lower.IsZero() }

// Windows holds the State of each planned event job. The zero value holds none.
type Windows struct {
	mu     sync.Mutex // guards states
	states map[Key]window
}

type window struct {
	fingerprint string
	state       *State
}

// Plan keeps the state of each job of planned, keyed to its fingerprint, whose fingerprint is unchanged,
// starts the other jobs as first runs and drops the states of the jobs planned no longer holds.
func (w *Windows) Plan(planned map[Key]string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	next := make(map[Key]window, len(planned))
	for k, fp := range planned {
		if prev, ok := w.states[k]; ok && prev.fingerprint == fp {
			next[k] = prev
			continue
		}
		next[k] = window{fingerprint: fp, state: &State{}}
	}
	w.states = next
}

// Get returns the state of k planned with fingerprint, or nil when the plan has no such job.
func (w *Windows) Get(k Key, fingerprint string) *State {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s, ok := w.states[k]; ok && s.fingerprint == fingerprint {
		return s.state
	}
	return nil
}
