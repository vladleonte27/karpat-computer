package hold

import (
	"context"
	"sync"
	"time"
)

// State implements Ghost's human-in-the-loop Take Over / Hand Back trust model.
// While held by the human, agent commands wait outside the action lock (so status,
// viewer, live input, and handback remain instant) and never fight the human's cursor.
type State struct {
	mu         sync.Mutex
	held       bool
	heldBy     string
	heldSince  time.Time
	humanUntil time.Time
	steerNotes []string
	changed    chan struct{}
}

// TouchHuman records direct live mouse/keyboard interaction from the human without requiring
// an explicit Take Over button. Agent actions smoothly yield during the short grace window.
func (s *State) TouchHuman(grace time.Duration) {
	if grace <= 0 {
		grace = 2500 * time.Millisecond
	}
	s.mu.Lock()
	until := time.Now().Add(grace)
	if until.After(s.humanUntil) {
		s.humanUntil = until
	}
	s.mu.Unlock()
}

func New() *State {
	return &State{
		changed: make(chan struct{}),
	}
}

func (s *State) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *State) TakeOver(who string) (already bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if who == "" {
		who = "human"
	}
	if s.held {
		return true
	}
	s.held = true
	s.heldBy = who
	s.heldSince = time.Now()
	s.notifyLocked()
	return false
}

func (s *State) HandBack() (wasHeld bool, heldDuration time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held {
		return false, 0
	}
	dur := time.Since(s.heldSince)
	s.held = false
	s.heldBy = ""
	s.heldSince = time.Time{}
	s.notifyLocked()
	return true, dur
}

func (s *State) Snapshot() (held bool, who string, since time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held, s.heldBy, s.heldSince
}

func (s *State) AddSteer(note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if note == "" {
		return
	}
	if len(s.steerNotes) >= 20 {
		s.steerNotes = s.steerNotes[1:]
	}
	s.steerNotes = append(s.steerNotes, note)
}

func (s *State) DrainSteer() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.steerNotes) == 0 {
		return nil
	}
	out := make([]string, len(s.steerNotes))
	copy(out, s.steerNotes)
	s.steerNotes = nil
	return out
}

// WaitIfHeld waits up to maxWait for the human to hand control back.
// Returns (waitedDuration, stillHeld, heldBy).
func (s *State) WaitIfHeld(ctx context.Context, maxWait time.Duration) (time.Duration, bool, string) {
	start := time.Now()
	deadline := start.Add(maxWait)

	for {
		s.mu.Lock()
		now := time.Now()
		if !s.held && !now.Before(s.humanUntil) {
			s.mu.Unlock()
			return time.Since(start), false, ""
		}
		who := s.heldBy
		if who == "" {
			who = "human"
		}
		ch := s.changed
		graceRem := time.Until(s.humanUntil)
		held := s.held
		s.mu.Unlock()

		rem := time.Until(deadline)
		if rem <= 0 {
			return time.Since(start), true, who
		}
		waitFor := rem
		if !held && graceRem > 0 && graceRem < waitFor {
			waitFor = graceRem
		}
		timer := time.NewTimer(waitFor)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
			if !held {
				continue
			}
			return time.Since(start), true, who
		case <-ctx.Done():
			timer.Stop()
			return time.Since(start), true, who
		}
	}
}
