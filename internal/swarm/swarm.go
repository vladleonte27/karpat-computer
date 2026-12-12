package swarm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var validNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,23}$`)

// Capacity summarizes how many isolated Agent Computers this VPS can safely host
// based on physical RAM (K0 2GB -> 1, K1 4GB -> 2, K2 8GB -> 4, K3 16GB -> 8...).
type Capacity struct {
	TotalRAMMB    int    `json:"total_ram_mb"`
	CPUs          int    `json:"cpus"`
	PlanEstimate  string `json:"plan_estimate"`
	MaxComputers  int    `json:"max_computers"`
	ActiveTotal   int    `json:"active_total"`   // includes primary computer (1) + active swarm workers
	ActiveWorkers int    `json:"active_workers"` // swarm workers spawned by this manager
	FreeSlots     int    `json:"free_slots"`
}

// WorkerInfo describes one isolated child karpat-computer instance in the swarm.
type WorkerInfo struct {
	Name      string    `json:"name"`
	Port      int       `json:"port"`
	BaseURL   string    `json:"base_url"`
	ViewerURL string    `json:"viewer_url"`
	Display   string    `json:"display"`
	Mode      string    `json:"mode"`
	PID       int       `json:"pid"`
	Status    string    `json:"status"` // "running" | "stopped"
	RSSMB     int       `json:"rss_mb,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// Config configures the local swarm computer supervisor.
type Config struct {
	BinaryPath string
	BasePort   int // primary daemon port (default 7700); workers take 7701..7700+N
	BaseDisp   int // primary X11 display number (default 90); workers take :91..:90+N
	Token      string
	DataDir    string
	AllowExec  bool
	MaxSlots   int // optional override; 0 = auto-detect from host RAM (totalGB / 2, min 1)
}

type worker struct {
	info   WorkerInfo
	cmd    *exec.Cmd
	exited chan struct{}
}

// Manager supervises isolated parallel Agent Computers (each with its own Chrome profile,
// Xvfb display, workspace, and HTTP/MCP server) on a single KarpatCloud VPS.
type Manager struct {
	cfg     Config
	mu      sync.Mutex
	workers map[string]*worker
	httpc   *http.Client
}

func NewManager(cfg Config) *Manager {
	if cfg.BasePort <= 0 {
		cfg.BasePort = 7700
	}
	if cfg.BaseDisp <= 0 {
		cfg.BaseDisp = 90
	}
	if cfg.BinaryPath == "" {
		if exe, err := os.Executable(); err == nil {
			cfg.BinaryPath = exe
		}
	}
	return &Manager{
		cfg:     cfg,
		workers: make(map[string]*worker),
		httpc:   &http.Client{Timeout: 60 * time.Second},
	}
}

// Capacity computes host RAM-budgeted computer slots (K0=1, K1=2, K2=4, K3=8, K4=16, K5=32).
func (m *Manager) Capacity() Capacity {
	totalMB := detectTotalRAMMB()
	maxComp := m.cfg.MaxSlots
	if maxComp <= 0 {
		maxComp = MaxComputersForRAM(totalMB)
	}
	m.mu.Lock()
	activeW := 0
	for _, w := range m.workers {
		if w.alive() {
			activeW++
		}
	}
	m.mu.Unlock()
	activeTot := 1 + activeW // 1 = primary computer
	free := maxComp - activeTot
	if free < 0 {
		free = 0
	}
	return Capacity{
		TotalRAMMB:    totalMB,
		CPUs:          runtime.NumCPU(),
		PlanEstimate:  EstimatePlan(totalMB),
		MaxComputers:  maxComp,
		ActiveTotal:   activeTot,
		ActiveWorkers: activeW,
		FreeSlots:     free,
	}
}

// MaxComputersForRAM returns the safe parallel Agent Computer cap for a given RAM size in MiB.
// K0 (2 GB) -> 1, K1 (4 GB) -> 2, K2 (8 GB) -> 4, K3 (16 GB) -> 8, K4 (32 GB) -> 16, K5 (64 GB) -> 32.
func MaxComputersForRAM(totalMB int) int {
	if totalMB <= 0 {
		return 1
	}
	// KVM guests report ~1950 MiB for 2 GB, ~3915 MiB for 4 GB, ~32000 MiB for 32 GB.
	// Round up within 1 GiB tolerance so advertised KVM tiers always get full slot counts.
	gb := (totalMB + 1023) / 1024
	slots := gb / 2
	if slots < 1 {
		slots = 1
	}
	if slots > 32 {
		slots = 32
	}
	return slots
}

// EstimatePlan maps host RAM to its closest KarpatCloud KVM plan name.
func EstimatePlan(totalMB int) string {
	gb := (totalMB + 512) / 1024
	switch {
	case gb <= 2:
		return "K0 (1 vCPU / 2 GB)"
	case gb <= 4:
		return "K1 (2 vCPU / 4 GB)"
	case gb <= 8:
		return "K2 (4 vCPU / 8 GB)"
	case gb <= 16:
		return "K3 (6 vCPU / 16 GB)"
	case gb <= 32:
		return "K4 (8 vCPU / 32 GB)"
	default:
		return "K5+ (64 GB+)"
	}
}

func (m *Manager) Spawn(ctx context.Context, name, mode, startURL string) (WorkerInfo, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if !validNameRe.MatchString(name) || name == "default" || name == "primary" {
		return WorkerInfo{}, fmt.Errorf("invalid swarm worker name %q (use 1-24 lowercase a-z, 0-9, -, _)", name)
	}
	if mode == "" {
		mode = "auto"
	}

	m.mu.Lock()
	if existing, ok := m.workers[name]; ok && existing.alive() {
		info := existing.info
		m.mu.Unlock()
		return info, nil
	}
	// Enforce host RAM swarm cap (primary + workers <= MaxComputers).
	maxComp := m.cfg.MaxSlots
	if maxComp <= 0 {
		maxComp = MaxComputersForRAM(detectTotalRAMMB())
	}
	activeW := 0
	usedPorts := map[int]bool{m.cfg.BasePort: true}
	usedDisps := map[int]bool{m.cfg.BaseDisp: true}
	for _, w := range m.workers {
		if w.alive() {
			activeW++
			usedPorts[w.info.Port] = true
			if n, err := strconv.Atoi(strings.TrimPrefix(w.info.Display, ":")); err == nil {
				usedDisps[n] = true
			}
		}
	}
	if 1+activeW >= maxComp {
		totalMB := detectTotalRAMMB()
		m.mu.Unlock()
		return WorkerInfo{}, fmt.Errorf("swarm slot limit reached (%d/%d computers active on %s / %d MB RAM — stop a worker or upgrade plan for more parallel computers)",
			1+activeW, maxComp, EstimatePlan(totalMB), totalMB)
	}

	port := 0
	for p := m.cfg.BasePort + 1; p <= m.cfg.BasePort+64; p++ {
		if usedPorts[p] {
			continue
		}
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			_ = ln.Close()
			port = p
			break
		}
	}
	if port == 0 {
		m.mu.Unlock()
		return WorkerInfo{}, fmt.Errorf("no free loopback port found near %d", m.cfg.BasePort)
	}

	dispNum := m.cfg.BaseDisp + 1
	for usedDisps[dispNum] {
		dispNum++
	}
	disp := fmt.Sprintf(":%d", dispNum)

	workerDir := filepath.Join(m.cfg.DataDir, "swarm", name)
	profileDir := filepath.Join(workerDir, "profile")
	workspaceDir := filepath.Join(workerDir, "workspace")
	_ = os.MkdirAll(profileDir, 0o700)
	_ = os.MkdirAll(workspaceDir, 0o755)

	listen := fmt.Sprintf("127.0.0.1:%d", port)
	args := []string{
		"serve",
		"--listen", listen,
		"--session", "swarm-" + name,
		"--profile-name", "swarm-" + name,
		"--profile", profileDir,
		"--data-dir", workerDir,
		"--workspace", workspaceDir,
		"--mode", mode,
		"--display", disp,
		"--vnc-port", strconv.Itoa(5900 + (dispNum - m.cfg.BaseDisp)),
		"--width", "1280",
		"--height", "720",
	}
	if m.cfg.AllowExec {
		args = append(args, "--allow-exec")
	}

	cmd := exec.Command(m.cfg.BinaryPath, args...)
	baseEnv := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "DISPLAY=") {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	cmd.Env = append(baseEnv,
		"DISPLAY="+disp,
		"KC_TOKEN="+m.cfg.Token,
		"KC_SWARM_WORKER=1",
		"GOMEMLIMIT=32MiB",
		"GOGC=50",
	)
	if err := cmd.Start(); err != nil {
		m.mu.Unlock()
		return WorkerInfo{}, fmt.Errorf("spawn swarm computer %q: %w", name, err)
	}

	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	baseURL := "http://" + listen
	w := &worker{
		info: WorkerInfo{
			Name:      name,
			Port:      port,
			BaseURL:   baseURL,
			ViewerURL: baseURL + "/view",
			Display:   disp,
			Mode:      mode,
			PID:       cmd.Process.Pid,
			Status:    "running",
			StartedAt: time.Now().UTC(),
		},
		cmd:    cmd,
		exited: exited,
	}
	m.workers[name] = w
	m.mu.Unlock()

	// Wait up to 20s for the child computer's /health endpoint to report ok.
	deadline := time.Now().Add(20 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			m.stopInstance(name, w)
			return WorkerInfo{}, ctx.Err()
		case <-exited:
			m.forget(name, w)
			return WorkerInfo{}, fmt.Errorf("swarm computer %q exited during startup", name)
		default:
		}
		if h, err := m.fetchHealth(baseURL); err == nil && h.OK {
			m.mu.Lock()
			w.info.RSSMB = h.RSSMB
			m.mu.Unlock()
			ready = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !ready {
		m.stopInstance(name, w)
		return WorkerInfo{}, fmt.Errorf("swarm computer %q timed out waiting for /health", name)
	}

	if strings.TrimSpace(startURL) != "" {
		_, _ = m.ForwardCmd(ctx, name, map[string]any{"cmd": "open", "args": []string{startURL}})
	}

	m.mu.Lock()
	out := w.info
	m.mu.Unlock()
	return out, nil
}

// forget removes a worker entry only if it is still the same instance (a concurrent
// re-spawn under the same name must not be dropped).
func (m *Manager) forget(name string, w *worker) {
	m.mu.Lock()
	if cur, ok := m.workers[name]; ok && cur == w {
		delete(m.workers, name)
	}
	m.mu.Unlock()
}

func (m *Manager) List() []WorkerInfo {
	// Snapshot info under the lock: Spawn updates w.info.RSSMB under m.mu, so copying
	// w.info outside it is a data race.
	type snap struct {
		w    *worker
		info WorkerInfo
	}
	m.mu.Lock()
	ws := make([]snap, 0, len(m.workers))
	for _, w := range m.workers {
		ws = append(ws, snap{w: w, info: w.info})
	}
	m.mu.Unlock()

	out := make([]WorkerInfo, 0, len(ws))
	for _, sn := range ws {
		w, info := sn.w, sn.info
		if !w.alive() {
			info.Status = "stopped"
		} else if h, err := m.fetchHealth(info.BaseURL); err == nil && h.OK {
			info.Status = "running"
			info.RSSMB = h.RSSMB
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (m *Manager) Stop(name string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	m.mu.Lock()
	w, ok := m.workers[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("swarm computer %q not found", name)
	}
	delete(m.workers, name)
	m.mu.Unlock()
	terminate(w)
	return nil
}

// stopInstance stops w and removes it from the registry only if name still maps to w,
// so a failed startup can never kill a newer worker re-spawned under the same name.
func (m *Manager) stopInstance(name string, w *worker) {
	m.forget(name, w)
	terminate(w)
}

func terminate(w *worker) {
	if w.alive() && w.cmd != nil && w.cmd.Process != nil {
		if err := w.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			// Windows has no SIGTERM: go straight to Kill instead of waiting 3s.
			_ = w.cmd.Process.Kill()
		}
		select {
		case <-w.exited:
		case <-time.After(3 * time.Second):
			_ = w.cmd.Process.Kill()
			select {
			case <-w.exited:
			case <-time.After(2 * time.Second):
			}
		}
	}
}

func (m *Manager) StopAll() {
	m.mu.Lock()
	names := make([]string, 0, len(m.workers))
	for n := range m.workers {
		names = append(names, n)
	}
	m.mu.Unlock()
	for _, n := range names {
		_ = m.Stop(n)
	}
}

// ForwardCmd sends any /cmd JSON payload directly to a named swarm computer and returns its parsed response.
func (m *Manager) ForwardCmd(ctx context.Context, name string, payload map[string]any) (map[string]any, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	m.mu.Lock()
	w, ok := m.workers[name]
	baseURL := ""
	if ok {
		baseURL = w.info.BaseURL
	}
	m.mu.Unlock()
	if !ok || !w.alive() {
		return nil, fmt.Errorf("swarm computer %q is not running (spawn it with swarm_spawn first)", name)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/cmd", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Karpat-Token", m.cfg.Token)
	req.Header.Set("X-Karpat-Primary-Approved", "1")
	resp, err := m.httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("invalid response from swarm computer %q (HTTP %d): %s", name, resp.StatusCode, string(body))
	}
	return parsed, nil
}

func (w *worker) alive() bool {
	if w == nil {
		return false
	}
	select {
	case <-w.exited:
		return false
	default:
		return true
	}
}

type healthResp struct {
	OK    bool `json:"ok"`
	RSSMB int  `json:"rss_mb"`
}

func (m *Manager) fetchHealth(baseURL string) (healthResp, error) {
	c := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := c.Get(baseURL + "/health")
	if err != nil {
		return healthResp{}, err
	}
	defer resp.Body.Close()
	var h healthResp
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return healthResp{}, err
	}
	return h, nil
}

func detectTotalRAMMB() int {
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(line, "MemTotal:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						if kb, err := strconv.Atoi(fields[1]); err == nil && kb > 0 {
							return kb / 1024
						}
					}
				}
			}
		}
	}
	return 4096
}
