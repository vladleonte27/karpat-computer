package routines

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Routine represents a recurring (5-field cron) or one-shot scheduled task with Pause/Resume support.
type Routine struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Schedule   string    `json:"schedule"`              // 5-field cron e.g. "0 11,17 * * *" or "15 16 * * 1-5" or "@hourly" / "@daily"
	SkillSlug  string    `json:"skill_slug,omitempty"`  // run a learned skill recipe
	Command    string    `json:"command,omitempty"`     // OR run a shell command
	URL        string    `json:"url,omitempty"`         // OR open a URL + capture snapshot
	Enabled    bool      `json:"enabled"`
	RunCount   int       `json:"run_count"`
	LastRunAt  time.Time `json:"last_run_at,omitempty"`
	LastStatus string    `json:"last_status,omitempty"`
	LastOutput string    `json:"last_output,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// RunnerFunc executes a single routine and returns (ok, summaryOutput).
type RunnerFunc func(ctx context.Context, rt Routine) (bool, string)

// Scheduler persists routines.json and ticks every 30s to trigger matching enabled routines.
type Scheduler struct {
	mu          sync.RWMutex
	path        string
	items       map[string]Routine
	lastChecked map[string]string // routineID -> YYYY-MM-DD HH:MM to guarantee at-most-once per minute
	runner      RunnerFunc
	stopCh      chan struct{}
	started     bool
}

func NewScheduler(path string, runner RunnerFunc) (*Scheduler, error) {
	s := &Scheduler{
		path:        path,
		items:       make(map[string]Routine),
		lastChecked: make(map[string]string),
		runner:      runner,
		stopCh:      make(chan struct{}),
	}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if raw, err := os.ReadFile(path); err == nil {
			var list []Routine
			if json.Unmarshal(raw, &list) == nil {
				for _, r := range list {
					s.items[r.ID] = r
				}
			}
		}
	}
	return s, nil
}

func (s *Scheduler) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()

	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case now := <-ticker.C:
				s.Tick(now)
			}
		}
	}()
}

func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	s.started = false
	close(s.stopCh)
	s.mu.Unlock()
}

func (s *Scheduler) List() []Routine {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Routine, 0, len(s.items))
	for _, r := range s.items {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

func (s *Scheduler) Create(r Routine) (Routine, error) {
	r.Name = strings.TrimSpace(r.Name)
	r.Schedule = strings.TrimSpace(r.Schedule)
	if r.Name == "" {
		return Routine{}, fmt.Errorf("routine name required")
	}
	if r.Schedule == "" {
		r.Schedule = "0 9 * * 1-5"
	}
	if err := ValidateCron(r.Schedule); err != nil {
		return Routine{}, err
	}
	if r.SkillSlug == "" && r.Command == "" && r.URL == "" {
		return Routine{}, fmt.Errorf("routine requires skill_slug, command, or url")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if r.ID == "" {
		b := make([]byte, 5)
		_, _ = rand.Read(b)
		r.ID = "rtn-" + hex.EncodeToString(b)
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	s.items[r.ID] = r
	return r, s.saveLocked()
}

func (s *Scheduler) Toggle(id string, enabled bool) (Routine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.items[id]
	if !ok {
		return Routine{}, fmt.Errorf("routine %q not found", id)
	}
	r.Enabled = enabled
	s.items[id] = r
	return r, s.saveLocked()
}

func (s *Scheduler) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return fmt.Errorf("routine %q not found", id)
	}
	delete(s.items, id)
	return s.saveLocked()
}

// RunNow executes a routine immediately and records its status.
func (s *Scheduler) RunNow(ctx context.Context, id string) (Routine, error) {
	s.mu.RLock()
	r, ok := s.items[id]
	runner := s.runner
	s.mu.RUnlock()
	if !ok {
		return Routine{}, fmt.Errorf("routine %q not found", id)
	}
	if runner == nil {
		return Routine{}, fmt.Errorf("no routine runner configured")
	}
	okRun, summary := runner(ctx, r)
	status := "ok"
	if !okRun {
		status = "error"
	}
	if len(summary) > 500 {
		summary = summary[:500] + "..."
	}
	s.mu.Lock()
	cur := s.items[id]
	cur.RunCount++
	cur.LastRunAt = time.Now().UTC()
	cur.LastStatus = status
	cur.LastOutput = summary
	s.items[id] = cur
	_ = s.saveLocked()
	s.mu.Unlock()
	return cur, nil
}

// Tick evaluates all enabled routines against the given wall clock time.
func (s *Scheduler) Tick(now time.Time) {
	minuteKey := now.Format("2006-01-02 15:04")
	var due []Routine

	s.mu.Lock()
	for id, r := range s.items {
		if !r.Enabled {
			continue
		}
		if s.lastChecked[id] == minuteKey {
			continue
		}
		if MatchesCron(r.Schedule, now) {
			s.lastChecked[id] = minuteKey
			due = append(due, r)
		}
	}
	s.mu.Unlock()

	for _, r := range due {
		go func(rt Routine) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			_, _ = s.RunNow(ctx, rt.ID)
		}(r)
	}
}

func (s *Scheduler) saveLocked() error {
	if s.path == "" {
		return nil
	}
	list := make([]Routine, 0, len(s.items))
	for _, r := range s.items {
		list = append(list, r)
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, raw, 0o600)
}

func expandMacro(expr string) string {
	switch strings.ToLower(strings.TrimSpace(expr)) {
	case "@hourly":
		return "0 * * * *"
	case "@daily", "@midnight":
		return "0 0 * * *"
	case "@weekly":
		return "0 0 * * 0"
	case "@weekdays":
		return "0 9 * * 1-5"
	default:
		return strings.TrimSpace(expr)
	}
}

func ValidateCron(expr string) error {
	fields := strings.Fields(expandMacro(expr))
	if len(fields) != 5 {
		return fmt.Errorf("cron expression %q must have 5 fields (min hour dom mon dow) or @hourly/@daily/@weekdays", expr)
	}
	limits := [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, f := range fields {
		if _, err := parseField(f, limits[i][0], limits[i][1]); err != nil {
			return fmt.Errorf("invalid cron field %d (%q): %w", i+1, f, err)
		}
	}
	return nil
}

// MatchesCron checks whether a standard 5-field cron expression matches time t.
func MatchesCron(expr string, t time.Time) bool {
	fields := strings.Fields(expandMacro(expr))
	if len(fields) != 5 {
		return false
	}
	vals := [5]int{t.Minute(), t.Hour(), t.Day(), int(t.Month()), int(t.Weekday())}
	limits := [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, f := range fields {
		set, err := parseField(f, limits[i][0], limits[i][1])
		if err != nil {
			return false
		}
		v := vals[i]
		if i == 4 && v == 0 && set[7] {
			continue // Sunday may be 0 or 7
		}
		if !set[v] {
			return false
		}
	}
	return true
}

func parseField(f string, min, max int) (map[int]bool, error) {
	out := make(map[int]bool)
	for _, part := range strings.Split(f, ",") {
		step := 1
		if slash := strings.Index(part, "/"); slash >= 0 {
			n, err := strconv.Atoi(part[slash+1:])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("bad step %q", part)
			}
			step = n
			part = part[:slash]
		}
		var lo, hi int
		if part == "*" || part == "" {
			lo, hi = min, max
		} else if dash := strings.Index(part, "-"); dash >= 0 {
			a, err1 := strconv.Atoi(part[:dash])
			b, err2 := strconv.Atoi(part[dash+1:])
			if err1 != nil || err2 != nil || a < min || b > max || a > b {
				return nil, fmt.Errorf("bad range %q", part)
			}
			lo, hi = a, b
		} else {
			a, err := strconv.Atoi(part)
			if err != nil || a < min || a > max {
				return nil, fmt.Errorf("out of range %q", part)
			}
			lo, hi = a, a
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	return out, nil
}
