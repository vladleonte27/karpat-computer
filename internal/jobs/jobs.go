package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxJobs        = 32
	maxOutputBytes = 64 * 1024
	finishedJobTTL = 30 * time.Minute
)

// Info is a JSON-safe snapshot of a background job running on the VPS.
type Info struct {
	ID         string    `json:"id"`
	Command    string    `json:"command"`
	WorkDir    string    `json:"workdir,omitempty"`
	Status     string    `json:"status"` // "running" | "done" | "failed" | "killed"
	PID        int       `json:"pid,omitempty"`
	ExitCode   int       `json:"exit_code"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	DurationMs int64     `json:"duration_ms"`
	OutputTail string    `json:"output_tail,omitempty"`
	OutputSize int       `json:"output_bytes"`
}

type ringBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
	tot int
}

func (r *ringBuf) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tot += len(p)
	if r.buf.Len()+len(p) > maxOutputBytes {
		all := append(r.buf.Bytes(), p...)
		if len(all) > maxOutputBytes {
			all = all[len(all)-maxOutputBytes:]
		}
		r.buf.Reset()
		_, _ = r.buf.Write(all)
		return len(p), nil
	}
	return r.buf.Write(p)
}

func (r *ringBuf) Tail(n int) (string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.buf.Bytes()
	if n > 0 && len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b), r.tot
}

type job struct {
	id         string
	command    string
	workdir    string
	cmd        *exec.Cmd
	cancel     context.CancelFunc
	out        *ringBuf
	mu         sync.Mutex
	status     string
	exitCode   int
	startedAt  time.Time
	finishedAt time.Time
}

// Manager supervises long-running asynchronous VPS shell jobs without blocking the agent loop.
type Manager struct {
	mu      sync.Mutex
	jobs    map[string]*job
	display string
}

func NewManager() *Manager {
	return &Manager{jobs: make(map[string]*job)}
}

// SetDisplay configures the X11 DISPLAY inherited by all background jobs.
func (m *Manager) SetDisplay(disp string) {
	m.mu.Lock()
	m.display = strings.TrimSpace(disp)
	m.mu.Unlock()
}

func (m *Manager) Start(command, workdir string, timeout time.Duration) (Info, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return Info{}, fmt.Errorf("command required")
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	id := "job_" + hex.EncodeToString(b)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	c := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	if workdir != "" {
		c.Dir = workdir
	}
	m.mu.Lock()
	disp := m.display
	m.mu.Unlock()
	if disp != "" {
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "DISPLAY=") {
				continue
			}
			env = append(env, kv)
		}
		c.Env = append(env, "DISPLAY="+disp)
	}
	// Put job in its own process group so Kill terminates child processes cleanly.
	setProcGroup(c)
	rb := &ringBuf{}
	c.Stdout = rb
	c.Stderr = rb

	if err := c.Start(); err != nil {
		cancel()
		return Info{}, err
	}

	j := &job{
		id:        id,
		command:   command,
		workdir:   workdir,
		cmd:       c,
		cancel:    cancel,
		out:       rb,
		status:    "running",
		startedAt: time.Now().UTC(),
	}

	m.mu.Lock()
	m.pruneLocked()
	m.jobs[id] = j
	m.mu.Unlock()

	go func() {
		err := c.Wait()
		cancel()
		j.mu.Lock()
		defer j.mu.Unlock()
		j.finishedAt = time.Now().UTC()
		if j.status == "killed" {
			return
		}
		if err != nil {
			j.status = "failed"
			if ee, ok := err.(*exec.ExitError); ok {
				j.exitCode = ee.ExitCode()
			} else {
				j.exitCode = -1
			}
		} else {
			j.status = "done"
			j.exitCode = 0
		}
	}()

	return j.snapshot(2000), nil
}

func (m *Manager) Status(id string, tailBytes int) (Info, error) {
	if tailBytes <= 0 {
		tailBytes = 4000
	}
	m.mu.Lock()
	j, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
		return Info{}, fmt.Errorf("job %q not found", id)
	}
	return j.snapshot(tailBytes), nil
}

func (m *Manager) List() []Info {
	m.mu.Lock()
	m.pruneExpiredLocked()
	list := make([]*job, 0, len(m.jobs))
	for _, j := range m.jobs {
		list = append(list, j)
	}
	m.mu.Unlock()
	out := make([]Info, 0, len(list))
	for _, j := range list {
		out = append(out, j.snapshot(400))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out
}

// Cleanup removes all completed/failed/killed jobs immediately and returns how many were removed.
func (m *Manager) Cleanup() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	removed := 0
	for id, j := range m.jobs {
		j.mu.Lock()
		st := j.status
		j.mu.Unlock()
		if st != "running" {
			delete(m.jobs, id)
			removed++
		}
	}
	return removed
}

func (m *Manager) Kill(id string) (Info, error) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
		return Info{}, fmt.Errorf("job %q not found", id)
	}
	j.mu.Lock()
	if j.status == "running" {
		j.status = "killed"
		j.exitCode = -1
		killProcGroup(j.cmd)
		j.cancel()
	}
	j.mu.Unlock()
	return j.snapshot(2000), nil
}

func (m *Manager) StopAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.jobs))
	for id := range m.jobs {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		_, _ = m.Kill(id)
	}
}

func (m *Manager) pruneExpiredLocked() {
	cutoff := time.Now().UTC().Add(-finishedJobTTL)
	for id, j := range m.jobs {
		j.mu.Lock()
		st := j.status
		fin := j.finishedAt
		j.mu.Unlock()
		if st != "running" && !fin.IsZero() && fin.Before(cutoff) {
			delete(m.jobs, id)
		}
	}
}

func (m *Manager) pruneLocked() {
	m.pruneExpiredLocked()
	if len(m.jobs) < maxJobs {
		return
	}
	// Remove oldest completed job.
	var oldestID string
	var oldestTime time.Time
	for id, j := range m.jobs {
		j.mu.Lock()
		st := j.status
		ts := j.startedAt
		j.mu.Unlock()
		if st != "running" && (oldestID == "" || ts.Before(oldestTime)) {
			oldestID = id
			oldestTime = ts
		}
	}
	if oldestID != "" {
		delete(m.jobs, oldestID)
	}
}

func (j *job) snapshot(tailBytes int) Info {
	j.mu.Lock()
	st := j.status
	ec := j.exitCode
	started := j.startedAt
	finished := j.finishedAt
	pid := 0
	if j.cmd != nil && j.cmd.Process != nil {
		pid = j.cmd.Process.Pid
	}
	j.mu.Unlock()

	end := finished
	if end.IsZero() {
		end = time.Now().UTC()
	}
	tail, tot := j.out.Tail(tailBytes)
	return Info{
		ID:         j.id,
		Command:    j.command,
		WorkDir:    j.workdir,
		Status:     st,
		PID:        pid,
		ExitCode:   ec,
		StartedAt:  started,
		FinishedAt: finished,
		DurationMs: end.Sub(started).Milliseconds(),
		OutputTail: tail,
		OutputSize: tot,
	}
}
