package cdp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"karpat.cloud/karpat-computer/internal/runtimedir"
	"karpat.cloud/karpat-computer/internal/snap"
	"karpat.cloud/karpat-computer/internal/ws"
)

// Box represents an element's viewport bounding rectangle.
type Box struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// ActionOutcome is the structured result returned by every Ghost verb.
type ActionOutcome struct {
	Summary    string         `json:"summary"`
	Changed    bool           `json:"changed"`
	URL        string         `json:"url"`
	Title      string         `json:"title"`
	Box        *Box           `json:"box,omitempty"`
	ViewportW  int            `json:"vw"`
	ViewportH  int            `json:"vh"`
	StopClass  string         `json:"stop_class,omitempty"`
	StopReason string         `json:"stop_reason,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
}

// Config configures the embedded Chromium CDP backend.
type Config struct {
	ChromePath    string
	ProfileDir    string
	Width         int
	Height        int
	NoPointer     bool
	DisplayEnv       string   // If non-empty (Full Desktop mode), launch visible Chrome inside Xvfb display
	ExtraEnv         []string // Extra environment for Chrome in desktop mode (D-Bus, cursor theme, ...)
	BlockTracking    bool     // Block ad pixels & analytics trackers (Ghost notrack rule)
	LowRAM           bool     // Nano VPS profile (1 vCPU / <=2.5 GB RAM): cap renderers & V8 heap
	PreferredCDPPort int      // Stable preferred DevTools port (e.g. 9222); falls back to ephemeral if busy
	DownloadsDir     string   // Default browser download directory (defaults to ~/Downloads)
}

type rpcReq struct {
	ID     int64          `json:"id"`
	Method string         `json:"method"`
	Params map[string]any `json:"params,omitempty"`
}

type rpcMsg struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Browser drives an isolated muted Chromium instance directly over CDP WebSocket.
//
// The browser keeps exactly one live CDP session, attached to the tab the agent is
// working in. Switching tabs (by the agent, or by a human clicking another tab in the
// desktop) swaps that session atomically; if the tab or the whole browser goes away,
// the next call transparently re-attaches or relaunches Chrome with the same profile.
type Browser struct {
	cfg Config

	chromeBin    string
	args         []string // launch args, without the trailing start URL
	env          []string
	cdpPort      int
	displayEnv   string
	downloadsDir string
	httpc        *http.Client

	procMu sync.Mutex
	chrome *proc
	xvfb   *proc
	xvfbRT string // private runtime dir of the internal Xvfb (removed on Close)

	sessMu   sync.RWMutex
	sess     *session
	switchMu sync.Mutex // serialises attach / revive / tab changes
	nextID   atomic.Int64

	tabMu    sync.Mutex
	tabOrder []string // stable first-seen order of page target IDs (tab numbers)

	stateMu     sync.Mutex
	refs        map[string]snap.RefEntry
	refGen      int
	lastLines   []string
	currentURL  string
	currentTitl string

	frameMu      sync.RWMutex
	latestJPEG   []byte
	frameVersion uint64
	frameCond    chan struct{}
	viewerCount  int
	casting      bool

	visMu    sync.RWMutex
	onVisual func(cmd, label string, box *Box) bool

	closed    atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
}

var (
	errBrowserClosed = errors.New("browser is closed")
	errConnClosed    = errors.New("cdp connection closed")
	errChromeExited  = errors.New("chrome exited during startup")
)

// session is one CDP WebSocket attached to a single page target (tab).
type session struct {
	conn     *ws.Conn
	targetID string

	mu      sync.Mutex
	pending map[int64]chan rpcMsg
	dead    bool
}

func newSession(conn *ws.Conn, targetID string) *session {
	return &session{conn: conn, targetID: targetID, pending: make(map[int64]chan rpcMsg)}
}

func (s *session) register(id int64) (chan rpcMsg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return nil, false
	}
	ch := make(chan rpcMsg, 1)
	s.pending[id] = ch
	return ch, true
}

func (s *session) take(id int64) chan rpcMsg {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := s.pending[id]
	delete(s.pending, id)
	return ch
}

func (s *session) drop(id int64) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

// fail marks the session dead and releases every waiter with errConnClosed.
func (s *session) fail() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return
	}
	s.dead = true
	for id, ch := range s.pending {
		close(ch)
		delete(s.pending, id)
	}
}

func (s *session) alive() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.dead
}

func (s *session) shutdown() {
	if s == nil {
		return
	}
	s.fail()
	_ = s.conn.Close()
}

// proc is a child process whose exit is observed exactly once.
type proc struct {
	cmd    *exec.Cmd
	exited chan struct{}
}

func startProc(cmd *exec.Cmd) (*proc, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return watchProc(cmd), nil
}

func watchProc(cmd *exec.Cmd) *proc {
	p := &proc{cmd: cmd, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.exited)
	}()
	return p
}

func (p *proc) alive() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func (p *proc) pid() int {
	if p == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// stop asks the process to exit (SIGTERM), waits up to grace, then SIGKILLs it.
func (p *proc) stop(grace time.Duration) {
	if !p.alive() {
		return
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err == nil {
		select {
		case <-p.exited:
			return
		case <-time.After(grace):
		}
	}
	_ = p.cmd.Process.Kill()
	select {
	case <-p.exited:
	case <-time.After(3 * time.Second):
	}
}

// Start launches an isolated, muted Chromium process and connects to its primary page over CDP.
func Start(cfg Config) (*Browser, error) {
	if cfg.Width <= 0 {
		cfg.Width = 1280
	}
	if cfg.Height <= 0 {
		cfg.Height = 800
	}
	chromeBin := cfg.ChromePath
	if chromeBin == "" {
		chromeBin = findChrome()
	}
	if chromeBin == "" {
		return nil, errors.New("no Chromium/Chrome binary found (install chromium or google-chrome, or pass --chrome)")
	}
	if cfg.ProfileDir == "" {
		dir, err := os.MkdirTemp("", "karpat-computer-profile-*")
		if err != nil {
			return nil, err
		}
		cfg.ProfileDir = dir
	} else {
		if err := os.MkdirAll(cfg.ProfileDir, 0o700); err != nil {
			return nil, err
		}
	}

	downloadsDir := strings.TrimSpace(cfg.DownloadsDir)
	if downloadsDir == "" {
		if home, herr := os.UserHomeDir(); herr == nil && home != "" {
			downloadsDir = filepath.Join(home, "Downloads")
		} else {
			downloadsDir = filepath.Join(cfg.ProfileDir, "Downloads")
		}
	}
	_ = os.MkdirAll(downloadsDir, 0o755)
	_ = ensureChromeDownloadPrefs(cfg.ProfileDir, downloadsDir)

	port, err := pickPort(cfg.PreferredCDPPort)
	if err != nil {
		return nil, err
	}

	// Prefer real headful Chrome inside an isolated Xvfb display (like a real desktop VM)
	// whenever Xvfb is installed on Linux. Real headful Chrome provides authentic window metrics,
	// WebGL, and frame pacing so human verification & interactive web apps work seamlessly.
	var ownXvfb *proc
	var ownRT string // the internal Xvfb session's private runtime dir
	displayEnv := cfg.DisplayEnv
	if displayEnv == "" {
		if xvfbBin, err := exec.LookPath("Xvfb"); err == nil {
			if disp, rt, c, err := startInternalXvfb(xvfbBin, cfg.Width, cfg.Height); err == nil {
				displayEnv = disp
				ownXvfb = watchProc(c)
				ownRT = rt
			}
		}
	}

	b := &Browser{
		cfg:          cfg,
		chromeBin:    chromeBin,
		args:         chromeArgs(cfg, displayEnv, port, os.Geteuid() == 0),
		env:          privateChromeEnv(cfg, displayEnv, ownRT),
		cdpPort:      port,
		displayEnv:   displayEnv,
		downloadsDir: downloadsDir,
		httpc:        &http.Client{Timeout: 3 * time.Second},
		xvfb:         ownXvfb,
		xvfbRT:       ownRT,
		refs:         make(map[string]snap.RefEntry),
		frameCond:    make(chan struct{}),
		done:         make(chan struct{}),
	}

	id, wsURL, err := b.launchAndWait()
	if errors.Is(err, errChromeExited) && !hasArg(b.args, "--no-sandbox") {
		// The setuid/userns sandbox is unavailable on this host. Fall back so the
		// computer still works; running as a regular user with a sandbox avoids the banner.
		fmt.Fprintln(os.Stderr, "karpat-computer: chrome sandbox unavailable, retrying with --no-sandbox")
		b.args = append([]string{"--no-sandbox"}, b.args...)
		id, wsURL, err = b.launchAndWait()
	}
	if err != nil {
		b.Close()
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b.switchMu.Lock()
	_, err = b.attach(ctx, id, wsURL)
	b.switchMu.Unlock()
	if err != nil {
		b.Close()
		return nil, err
	}
	// Configure Chrome's live download path via CDP so downloads always land in ~/Downloads with no popup.
	_, _ = b.Call(ctx, "Browser.setDownloadBehavior", map[string]any{
		"behavior":      "allow",
		"downloadPath":  b.downloadsDir,
		"eventsEnabled": true,
	})
	// Restore last signed-in tab(s) if Chrome booted onto about:blank after a daemon/X restart.
	b.restoreSessionTabs(ctx)
	go b.foregroundLoop()
	// Capture an initial frame so the viewer always has something immediately.
	_, _ = b.CaptureFrame(ctx, 65)
	return b, nil
}

// chromeArgs builds Chrome's command line (without the start URL).
func chromeArgs(cfg Config, displayEnv string, port int, root bool) []string {
	winW, winH := cfg.Width, cfg.Height
	if cfg.DisplayEnv != "" {
		// Flush full-width browser window down to the bottom dock (zero side gap).
		if winH > 40 {
			winH -= 40
		}
	}
	lowRAM := cfg.LowRAM || isLowRAMHost()
	diskCache := "--disk-cache-size=33554432"
	mediaCache := "--media-cache-size=16777216"
	rendererLimit := "--renderer-process-limit=4"
	if lowRAM {
		diskCache = "--disk-cache-size=16777216"
		mediaCache = "--media-cache-size=8388608"
		rendererLimit = "--renderer-process-limit=2"
	}
	args := []string{
		"--mute-audio",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--disable-features=AutomationControlled,CalculateNativeWinOcclusion,Translate,BackForwardCache,MediaRouter,OptimizationHints,InterestFeedContentSuggestions",
		"--disable-breakpad",
		"--disable-crash-reporter",
		"--disable-component-update",
		"--disable-domain-reliability",
		"--disable-client-side-phishing-detection",
		"--disable-default-apps",
		"--disable-dev-shm-usage",
		"--disable-popup-blocking",
		"--disable-sync",
		"--no-pings",
		diskCache,
		mediaCache,
		rendererLimit,
		// Never show "Restore pages? Chrome didn't shut down correctly".
		"--disable-session-crashed-bubble",
		"--hide-crash-restore-bubble",
		"--metrics-recording-only",
		"--password-store=basic",
		"--use-mock-keychain",
		fmt.Sprintf("--window-size=%d,%d", winW, winH),
		"--remote-debugging-address=127.0.0.1",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + cfg.ProfileDir,
	}
	if lowRAM {
		args = append(args, "--js-flags=--max-old-space-size=256")
	}
	switch {
	case displayEnv == "":
		args = append([]string{"--headless=new", "--disable-gpu"}, args...)
	case cfg.DisplayEnv != "":
		// Full desktop: flush edge-to-edge maximized browser window, zero side gap.
		args = append([]string{"--ozone-platform=x11", "--window-position=0,0", "--start-maximized"}, args...)
	default:
		args = append([]string{"--ozone-platform=x11", "--window-position=0,0"}, args...)
	}
	if root {
		// Chrome refuses to start as root without it. The installer runs the daemon as
		// the unprivileged "karpat" user, so this (and its warning banner) is a fallback.
		args = append([]string{"--no-sandbox"}, args...)
	}
	return args
}

// isLowRAMHost returns true on 1-vCPU or <=2.5 GiB RAM Nano VPS boxes so Chrome
// automatically caps renderer processes & V8 heap to stay well inside 2 GB RAM.
func isLowRAMHost() bool {
	if runtime.NumCPU() <= 1 {
		return true
	}
	if runtime.GOOS != "linux" {
		return false
	}
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.Atoi(fields[1]); err == nil && kb > 0 && kb <= 2560*1024 {
					return true
				}
			}
			break
		}
	}
	return false
}

// chromeEnv returns the environment for Chrome. The desktop's GTK dark theme is not
// forwarded: websites keep their normal colour scheme.
// privateChromeEnv is chromeEnv for Chrome on a private Xvfb (desktop mode or
// the internal one): nothing in it points into the user's session runtime dir
// (/run/user/<uid>), and on the internal Xvfb it carries that session's own
// runtime dir rt. Headless Chrome (no display) still gets nil and inherits.
func privateChromeEnv(cfg Config, displayEnv, rt string) []string {
	env := chromeEnv(cfg, displayEnv)
	switch {
	case env == nil:
		return nil
	case rt != "":
		return runtimedir.Isolate(env, rt)
	default:
		return runtimedir.Scrub(env)
	}
}

func chromeEnv(cfg Config, displayEnv string) []string {
	if displayEnv == "" {
		return nil // inherit
	}
	env := make([]string, 0, len(os.Environ())+len(cfg.ExtraEnv)+1)
	override := map[string]bool{"DISPLAY": true, "GTK_THEME": true}
	for _, kv := range cfg.ExtraEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			override[k] = true
		}
	}
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && override[k] {
			continue
		}
		env = append(env, kv)
	}
	for _, kv := range cfg.ExtraEnv {
		if strings.HasPrefix(kv, "GTK_THEME=") || strings.HasPrefix(kv, "DISPLAY=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "DISPLAY="+displayEnv)
}

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// launchAndWait starts Chrome and waits for its first page target.
func (b *Browser) launchAndWait() (string, string, error) {
	p, err := b.launch("about:blank")
	if err != nil {
		return "", "", err
	}
	return waitForPageTarget(b.cdpPort, 15*time.Second, p.exited)
}

// launch starts a fresh Chrome process with the configured profile and port.
func (b *Browser) launch(startURL string) (*proc, error) {
	if b.env != nil {
		// Chrome on an X display: refuse an env that shares the user's runtime dir or buses.
		if err := runtimedir.CheckEnv(b.env); err != nil {
			return nil, fmt.Errorf("refusing to start chrome: %w", err)
		}
	}
	b.procMu.Lock()
	old := b.chrome
	b.procMu.Unlock()
	if old.alive() {
		old.stop(2 * time.Second)
	}
	if err := markCleanExit(b.cfg.ProfileDir); err != nil {
		fmt.Fprintf(os.Stderr, "karpat-computer: could not mark chrome profile clean: %v\n", err)
	}
	args := append(append([]string(nil), b.args...), startURL)
	cmd := exec.Command(b.chromeBin, args...)
	cmd.Env = b.env
	// nil Stdout/Stderr = /dev/null: no pipe that Chrome's helpers could hold open.
	p, err := startProc(cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to start chrome (%s): %w", b.chromeBin, err)
	}
	b.procMu.Lock()
	b.chrome = p
	b.procMu.Unlock()
	return p, nil
}

func (b *Browser) chromeProc() *proc {
	b.procMu.Lock()
	defer b.procMu.Unlock()
	return b.chrome
}

// LaunchCommand returns the exact argv that starts this browser (same profile, same
// DevTools port). Starting it while Chrome runs just opens a new window in it.
func (b *Browser) LaunchCommand() []string {
	return append([]string{b.chromeBin}, b.args...)
}

func findChrome() string {
	candidates := []string{
		"chromium",
		"chromium-browser",
		"google-chrome",
		"google-chrome-stable",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/usr/local/bin/google-chrome",
		"/usr/bin/google-chrome",
		"/snap/bin/chromium",
	}
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

func pickPort(preferred int) (int, error) {
	if preferred >= 1024 && preferred <= 65535 {
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", preferred)); err == nil {
			_ = ln.Close()
			return preferred, nil
		}
	}
	return pickFreePort()
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// waitForPageTarget polls the DevTools endpoint until a page target exists and returns
// its id and WebSocket URL. It gives up early once the launched process has exited
// and nothing answers on the port.
func waitForPageTarget(port int, timeout time.Duration, exited <-chan struct{}) (string, string, error) {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	listURL := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	for time.Now().Before(deadline) {
		resp, err := client.Get(listURL)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var targets []rawTarget
			if json.Unmarshal(body, &targets) == nil {
				for _, t := range targets {
					if t.isPage() {
						return t.ID, t.WebSocketDebuggerURL, nil
					}
				}
			}
		} else if exited != nil {
			select {
			case <-exited:
				return "", "", errChromeExited
			default:
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return "", "", errors.New("timed out waiting for Chromium CDP target")
}

func (b *Browser) readLoop(s *session) {
	for {
		raw, err := s.conn.ReadMessage()
		if err != nil {
			s.fail()
			return
		}
		var msg rpcMsg
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			if ch := s.take(msg.ID); ch != nil {
				ch <- msg
			}
			continue
		}
		switch msg.Method {
		case "Page.screencastFrame":
			var ev struct {
				Data      string `json:"data"`
				SessionID int    `json:"sessionId"`
			}
			if json.Unmarshal(msg.Params, &ev) == nil && ev.Data != "" {
				if b.current() == s {
					if jpegBytes, err := base64.StdEncoding.DecodeString(ev.Data); err == nil {
						b.publishFrame(jpegBytes)
					}
				}
				go func(sid int) {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_, _ = b.callOn(ctx, s, "Page.screencastFrameAck", map[string]any{"sessionId": sid})
				}(ev.SessionID)
			}
		case "Inspector.detached":
			// The tab was closed (or taken over): drop this session so the next
			// call re-attaches to whatever tab is in front now.
			s.shutdown()
			return
		}
	}
}

func (b *Browser) current() *session {
	b.sessMu.RLock()
	defer b.sessMu.RUnlock()
	return b.sess
}

// attach opens a CDP session on a page target, prepares it exactly like the first
// one (domains, emulation, tracking block, screencast) and makes it current.
// The caller must hold switchMu.
func (b *Browser) attach(ctx context.Context, targetID, wsURL string) (*session, error) {
	if b.closed.Load() {
		return nil, errBrowserClosed
	}
	if cur := b.current(); cur.alive() && cur.targetID == targetID {
		return cur, nil
	}
	conn, err := ws.Dial(wsURL, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("cdp ws dial: %w", err)
	}
	s := newSession(conn, targetID)
	go b.readLoop(s)
	for _, domain := range []string{"Page.enable", "DOM.enable", "Runtime.enable", "Accessibility.enable", "Network.enable"} {
		if _, err := b.callOn(ctx, s, domain, nil); err != nil {
			s.shutdown()
			return nil, fmt.Errorf("%s failed: %w", domain, err)
		}
	}
	_, _ = b.callOn(ctx, s, "Inspector.enable", nil)
	if b.cfg.DisplayEnv == "" {
		_, _ = b.callOn(ctx, s, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width":             b.cfg.Width,
			"height":            b.cfg.Height,
			"deviceScaleFactor": 1,
			"mobile":            false,
		})
	}
	if b.cfg.BlockTracking {
		_, _ = b.callOn(ctx, s, "Network.setBlockedURLs", map[string]any{"urls": DefaultBlockedTrackingPatterns})
	}

	b.frameMu.RLock()
	casting := b.casting
	b.frameMu.RUnlock()
	if casting {
		_, _ = b.callOn(ctx, s, "Page.startScreencast", b.screencastParams())
	}

	b.sessMu.Lock()
	old := b.sess
	b.sess = s
	b.sessMu.Unlock()
	if old != nil && old != s {
		old.shutdown()
	}
	b.noteTab(targetID)
	b.InvalidateRefs()
	return s, nil
}

// revive returns a live session, re-attaching to the front tab or relaunching
// Chrome (same profile and port) if it was closed or crashed.
func (b *Browser) revive(ctx context.Context) (*session, error) {
	b.switchMu.Lock()
	defer b.switchMu.Unlock()
	if b.closed.Load() {
		return nil, errBrowserClosed
	}
	if s := b.current(); s.alive() {
		return s, nil
	}
	return b.reviveLocked(ctx)
}

func (b *Browser) reviveLocked(_ context.Context) (*session, error) {
	// Own deadline: a relaunch must not fail just because the caller's call was short.
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	for attempt := 0; ; attempt++ {
		pages, err := b.listTargets(ctx)
		if err == nil {
			if len(pages) == 0 {
				t, nerr := b.newTarget(ctx)
				if nerr != nil {
					return nil, nerr
				}
				return b.attach(ctx, t.ID, t.WebSocketDebuggerURL)
			}
			return b.attach(ctx, pages[0].ID, pages[0].WebSocketDebuggerURL)
		}
		// DevTools is not answering. Give a live-but-busy Chrome a few seconds before
		// replacing it; a dead one is relaunched right away.
		if b.chromeProc().alive() && attempt < 10 {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		break
	}
	if b.closed.Load() {
		return nil, errBrowserClosed
	}
	id, wsURL, err := b.launchAndWait()
	if err != nil {
		return nil, fmt.Errorf("relaunch chrome: %w", err)
	}
	return b.attach(ctx, id, wsURL)
}

// foregroundLoop keeps the streamed tab in sync with the tab in front while someone
// is watching (e.g. a link opened a new tab). It does nothing while nobody watches.
func (b *Browser) foregroundLoop() {
	t := time.NewTicker(800 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-b.done:
			return
		case <-t.C:
		}
		if b.ViewerCount() == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		b.FollowForeground(ctx)
		cancel()
	}
}

func (b *Browser) publishFrame(jpeg []byte) {
	b.frameMu.Lock()
	b.latestJPEG = jpeg
	b.frameVersion++
	close(b.frameCond)
	b.frameCond = make(chan struct{})
	b.frameMu.Unlock()
}

// Call executes a synchronous CDP method on the current tab. If that tab (or Chrome)
// went away, it first re-attaches to the tab in front, relaunching Chrome if needed.
func (b *Browser) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if b.closed.Load() {
		return nil, errBrowserClosed
	}
	s := b.current()
	if !s.alive() {
		var err error
		if s, err = b.revive(ctx); err != nil {
			return nil, err
		}
	}
	return b.callOn(ctx, s, method, params)
}

func (b *Browser) callOn(ctx context.Context, s *session, method string, params map[string]any) (json.RawMessage, error) {
	id := b.nextID.Add(1)
	ch, ok := s.register(id)
	if !ok {
		return nil, errConnClosed
	}
	payload, err := json.Marshal(rpcReq{ID: id, Method: method, Params: params})
	if err != nil {
		s.drop(id)
		return nil, err
	}
	if err := s.conn.WriteText(payload); err != nil {
		s.drop(id)
		s.shutdown()
		return nil, err
	}

	select {
	case msg, ok := <-ch:
		if !ok {
			return nil, errConnClosed
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("cdp %s error %d: %s", method, msg.Error.Code, msg.Error.Message)
		}
		return msg.Result, nil
	case <-ctx.Done():
		s.drop(id)
		return nil, ctx.Err()
	}
}

func (b *Browser) screencastParams() map[string]any {
	return map[string]any{
		"format":        "jpeg",
		"quality":       68,
		"maxWidth":      b.cfg.Width,
		"maxHeight":     b.cfg.Height,
		"everyNthFrame": 1,
	}
}

// ViewerAttach / ViewerDetach enable zero-CPU-when-idle adaptive streaming.
func (b *Browser) ViewerAttach() {
	b.frameMu.Lock()
	b.viewerCount++
	needStart := !b.casting
	b.casting = true
	b.frameMu.Unlock()

	if needStart {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = b.Call(ctx, "Page.startScreencast", b.screencastParams())
		_, _ = b.CaptureFrame(ctx, 68)
	}
}

func (b *Browser) ViewerDetach() {
	b.frameMu.Lock()
	if b.viewerCount > 0 {
		b.viewerCount--
	}
	needStop := b.viewerCount == 0 && b.casting
	if needStop {
		b.casting = false
	}
	b.frameMu.Unlock()

	if needStop {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = b.Call(ctx, "Page.stopScreencast", nil)
	}
}

func (b *Browser) ViewerCount() int {
	b.frameMu.RLock()
	defer b.frameMu.RUnlock()
	return b.viewerCount
}

// LatestFrame returns the newest JPEG frame and its monotonic version.
func (b *Browser) LatestFrame() ([]byte, uint64, <-chan struct{}) {
	b.frameMu.RLock()
	defer b.frameMu.RUnlock()
	return b.latestJPEG, b.frameVersion, b.frameCond
}

// CaptureFrame takes a fresh JPEG screenshot and updates the shared viewer frame buffer.
func (b *Browser) CaptureFrame(ctx context.Context, quality int) ([]byte, error) {
	if quality <= 0 {
		quality = 75
	}
	raw, err := b.Call(ctx, "Page.captureScreenshot", map[string]any{
		"format":  "jpeg",
		"quality": quality,
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	jpegBytes, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return nil, err
	}
	b.publishFrame(jpegBytes)
	return jpegBytes, nil
}

// InvalidateRefs marks existing snapshot refs stale (e.g. after human Hand Back).
func (b *Browser) InvalidateRefs() {
	b.stateMu.Lock()
	b.refs = make(map[string]snap.RefEntry)
	b.refGen++
	b.stateMu.Unlock()
}

func (b *Browser) evalString(ctx context.Context, expr string) string {
	raw, err := b.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
	})
	if err != nil {
		return ""
	}
	var res struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Result.Value == nil {
		return ""
	}
	return fmt.Sprint(res.Result.Value)
}

func (b *Browser) PageInfo(ctx context.Context) (url, title string) {
	url = b.evalString(ctx, "window.location.href")
	title = b.evalString(ctx, "document.title")
	b.stateMu.Lock()
	b.currentURL = url
	b.currentTitl = title
	b.stateMu.Unlock()
	return url, title
}

// waitSettle waits for document.readyState === "complete" + brief paint settle (no blind long sleeps).
func (b *Browser) waitSettle(ctx context.Context, maxWait time.Duration) {
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		state := b.evalString(ctx, "document.readyState")
		if state == "complete" {
			time.Sleep(120 * time.Millisecond)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// SetVisualCallback registers a live pre-action telemetry hook (used to stream cursor/box/typing
// overlays over SSE BEFORE clicks/navigations commit). Return true if at least one live viewer is watching.
func (b *Browser) SetVisualCallback(fn func(cmd, label string, box *Box) bool) {
	b.visMu.Lock()
	b.onVisual = fn
	b.visMu.Unlock()
}

func (b *Browser) emitVisual(cmd, label string, box *Box) bool {
	b.visMu.RLock()
	fn := b.onVisual
	b.visMu.RUnlock()
	if fn == nil {
		return false
	}
	return fn(cmd, label, box)
}

func clipLabel(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " "))
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-1] + "…"
}

// Open navigates to targetURL, waits for settle, invalidates stale refs, and checks stop classes.
func (b *Browser) Open(ctx context.Context, targetURL string) (ActionOutcome, error) {
	if !strings.Contains(targetURL, "://") && !strings.HasPrefix(targetURL, "about:") {
		targetURL = "https://" + targetURL
	}
	b.emitVisual("visual.open", clipLabel(targetURL, 64), nil)
	if _, err := b.Call(ctx, "Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return ActionOutcome{}, err
	}
	b.waitSettle(ctx, 10*time.Second)
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	b.saveSessionTabs(ctx)
	stopClass, stopReason := snap.DetectStopClass(u, t, nil)
	return ActionOutcome{
		Summary:    fmt.Sprintf("navigated to %s (%q)", u, t),
		Changed:    true,
		URL:        u,
		Title:      t,
		ViewportW:  b.cfg.Width,
		ViewportH:  b.cfg.Height,
		StopClass:  stopClass,
		StopReason: stopReason,
	}, nil
}

// Snapshot pulls CDP's full accessibility tree, compacts it via Ghost's snap rules, and stores fresh refs.
// Always retains the full page ref map (up to 600 refs) so a small maxLines display limit never orphans later refs.
func (b *Browser) Snapshot(ctx context.Context, interactive bool, maxLines int) (snap.Result, string, string, error) {
	b.emitVisual("visual.scan", "Scanning page controls", nil)
	raw, err := b.Call(ctx, "Accessibility.getFullAXTree", nil)
	if err != nil {
		return snap.Result{}, "", "", err
	}
	var payload struct {
		Nodes []snap.AXNode `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return snap.Result{}, "", "", err
	}
	buildLimit := maxLines
	if buildLimit < 600 {
		buildLimit = 600
	}
	res := snap.Build(payload.Nodes, interactive, buildLimit)
	u, t := b.PageInfo(ctx)
	if res.StopClass == "" {
		res.StopClass, res.StopReason = snap.DetectStopClass(u, t, res.Lines)
	}

	b.stateMu.Lock()
	b.refs = res.Refs
	b.refGen++
	b.lastLines = res.Lines
	b.stateMu.Unlock()

	if maxLines > 0 && len(res.Lines) > maxLines {
		res.Truncated += len(res.Lines) - maxLines
		res.Lines = res.Lines[:maxLines]
	}

	return res, u, t, nil
}

// desktopBox converts a Chrome CDP viewport Box into exact X11 desktop coordinates
// when running in Full Desktop mode (accounting for Chrome's live window position,
// tab bar, address bar, and bookmarks bar). In browser-only mode it returns box unchanged.
func (b *Browser) desktopBox(ctx context.Context, box Box) Box {
	if b.cfg.DisplayEnv == "" {
		return box
	}
	raw := b.evalString(ctx, `(() => {
		const ox = (window.screenX || 0) + Math.max(0, Math.round(((window.outerWidth || 0) - (window.innerWidth || 0)) / 2));
		const oy = (window.screenY || 0) + Math.max(0, (window.outerHeight || 0) - (window.innerHeight || 0));
		return ox + "," + oy;
	})()`)
	parts := strings.Split(strings.TrimSpace(raw), ",")
	if len(parts) != 2 {
		return box
	}
	ox, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	oy, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err1 != nil || err2 != nil {
		return box
	}
	return Box{X: box.X + ox, Y: box.Y + oy, W: box.W, H: box.H}
}

func (b *Browser) resolveRefBox(ctx context.Context, ref string) (snap.RefEntry, Box, error) {
	// Accept both Ghost ("e4") and Vercel agent-browser ("@e4") ref syntax seamlessly.
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "@")
	b.stateMu.Lock()
	entry, ok := b.refs[ref]
	b.stateMu.Unlock()
	if !ok {
		return snap.RefEntry{}, Box{}, fmt.Errorf("unknown or stale ref %q — call computer_observe to refresh refs", ref)
	}

	// Scroll element into view first so off-screen elements become clickable cleanly.
	_, _ = b.Call(ctx, "DOM.scrollIntoViewIfNeeded", map[string]any{
		"backendNodeId": entry.BackendDOMNodeID,
	})

	raw, err := b.Call(ctx, "DOM.getBoxModel", map[string]any{
		"backendNodeId": entry.BackendDOMNodeID,
	})
	if err != nil {
		return entry, Box{}, fmt.Errorf("element %s (%s %q) is no longer attached or visible — call computer_observe to refresh refs", ref, entry.Role, entry.Name)
	}
	var res struct {
		Model struct {
			Content []float64 `json:"content"`
		} `json:"model"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || len(res.Model.Content) < 8 {
		return entry, Box{}, fmt.Errorf("could not read geometry for %s", ref)
	}
	q := res.Model.Content
	minX, maxX := q[0], q[0]
	minY, maxY := q[1], q[1]
	for i := 0; i < 8; i += 2 {
		if q[i] < minX {
			minX = q[i]
		}
		if q[i] > maxX {
			maxX = q[i]
		}
		if q[i+1] < minY {
			minY = q[i+1]
		}
		if q[i+1] > maxY {
			maxY = q[i+1]
		}
	}
	return entry, Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}, nil
}

// ShowPointer renders Ghost's brief animated pink pointer dot in-page before an agent action.
func (b *Browser) ShowPointer(ctx context.Context, x, y float64) {
	if b.cfg.NoPointer {
		return
	}
	js := fmt.Sprintf(`(() => {
		let p = document.getElementById('__kc_pointer');
		if (!p) {
			p = document.createElement('div');
			p.id = '__kc_pointer';
			p.style.cssText = 'position:fixed;z-index:2147483647;width:18px;height:18px;margin:-9px 0 0 -9px;border-radius:50%%;border:3px solid #ff4d8d;background:rgba(255,77,141,0.28);pointer-events:none;transition:left 140ms ease,top 140ms ease,opacity 300ms ease;box-shadow:0 0 12px rgba(255,77,141,0.7);';
			(document.body || document.documentElement).appendChild(p);
		}
		p.style.opacity = '1';
		p.style.left = '%fpx';
		p.style.top = '%fpx';
		clearTimeout(window.__kc_pt);
		window.__kc_pt = setTimeout(() => { p.style.opacity = '0'; }, 900);
	})()`, x, y)
	_, _ = b.Call(ctx, "Runtime.evaluate", map[string]any{"expression": js})
}

func (b *Browser) DispatchMouse(ctx context.Context, evType string, x, y float64, button string, clickCount int, deltaX, deltaY float64) error {
	params := map[string]any{
		"type": evType,
		"x":    x,
		"y":    y,
	}
	if button != "" {
		params["button"] = button
	}
	if clickCount > 0 {
		params["clickCount"] = clickCount
	}
	if evType == "mouseWheel" {
		params["deltaX"] = deltaX
		params["deltaY"] = deltaY
	}
	_, err := b.Call(ctx, "Input.dispatchMouseEvent", params)
	return err
}

func (b *Browser) DispatchKey(ctx context.Context, evType, key, text string, modifiers int) error {
	params := map[string]any{
		"type": evType,
	}
	if key != "" {
		params["key"] = key
		if vk := keyVirtualCode(key); vk > 0 {
			params["windowsVirtualKeyCode"] = vk
			params["nativeVirtualKeyCode"] = vk
		}
	}
	if text != "" {
		params["text"] = text
	}
	if modifiers != 0 {
		params["modifiers"] = modifiers
	}
	_, err := b.Call(ctx, "Input.dispatchKeyEvent", params)
	return err
}

func keyVirtualCode(k string) int {
	switch k {
	case "Enter":
		return 13
	case "Backspace":
		return 8
	case "Tab":
		return 9
	case "Escape":
		return 27
	case "ArrowLeft":
		return 37
	case "ArrowUp":
		return 38
	case "ArrowRight":
		return 39
	case "ArrowDown":
		return 40
	case "Delete":
		return 46
	case "Home":
		return 36
	case "End":
		return 35
	case "PageUp":
		return 33
	case "PageDown":
		return 34
	case " ":
		return 32
	}
	return 0
}

// ClickRef clicks a snapshot ref (or x,y coordinates), compares before/after state, and reports what changed.
func (b *Browser) ClickRef(ctx context.Context, target, button string, clickCount int) (ActionOutcome, error) {
	if button == "" {
		button = "left"
	}
	if clickCount <= 0 {
		clickCount = 1
	}

	beforeURL, _ := b.PageInfo(ctx)
	b.stateMu.Lock()
	beforeLines := append([]string(nil), b.lastLines...)
	b.stateMu.Unlock()

	entry, box, err := b.resolveRefBox(ctx, target)
	if err != nil {
		return ActionOutcome{}, err
	}
	cx := box.X + box.W/2
	cy := box.Y + box.H/2
	dBox := b.desktopBox(ctx, box)
	lbl := clipLabel(entry.Name, 44)
	if lbl == "" {
		lbl = entry.Role
	}
	if b.emitVisual("visual.click", lbl, &dBox) {
		time.Sleep(160 * time.Millisecond)
	}
	b.ShowPointer(ctx, cx, cy)
	_ = b.DispatchMouse(ctx, "mouseMoved", cx, cy, "none", 0, 0, 0)
	_ = b.DispatchMouse(ctx, "mousePressed", cx, cy, button, clickCount, 0, 0)
	_ = b.DispatchMouse(ctx, "mouseReleased", cx, cy, button, clickCount, 0, 0)

	b.waitSettle(ctx, 4*time.Second)
	afterURL, afterTitle := b.PageInfo(ctx)
	// Give SPA / client-side routers (Next.js, React Router, etc.) a brief window to commit
	// history.pushState navigation after clicking a link or button.
	if afterURL == beforeURL && (entry.Role == "link" || entry.Role == "button") {
		deadline := time.Now().Add(650 * time.Millisecond)
		for time.Now().Before(deadline) {
			time.Sleep(90 * time.Millisecond)
			u2, t2 := b.PageInfo(ctx)
			if u2 != beforeURL {
				afterURL, afterTitle = u2, t2
				b.waitSettle(ctx, 2*time.Second)
				afterURL, afterTitle = b.PageInfo(ctx)
				break
			}
		}
	}
	_, _ = b.CaptureFrame(ctx, 68)
	if afterURL != beforeURL {
		b.saveSessionTabs(ctx)
	}
	afterSnap, _, _, _ := b.Snapshot(ctx, true, 150)

	diffLines, diffTotal := snap.Diff(beforeLines, afterSnap.Lines, 10)
	changed := afterURL != beforeURL || diffTotal > 0
	var summary string
	if afterURL != beforeURL {
		summary = fmt.Sprintf("clicked %s (%s %q) -> navigated to %s (%q)", target, entry.Role, entry.Name, afterURL, afterTitle)
	} else if diffTotal > 0 {
		summary = fmt.Sprintf("clicked %s (%s %q); %d control(s) changed:\n%s", target, entry.Role, entry.Name, diffTotal, strings.Join(diffLines, "\n"))
	} else {
		summary = fmt.Sprintf("clicked %s (%s %q) -> no change", target, entry.Role, entry.Name)
	}
	return ActionOutcome{
		Summary:    summary,
		Changed:    changed,
		URL:        afterURL,
		Title:      afterTitle,
		Box:        &dBox,
		ViewportW:  b.cfg.Width,
		ViewportH:  b.cfg.Height,
		StopClass:  afterSnap.StopClass,
		StopReason: afterSnap.StopReason,
	}, nil
}

// FillRef focuses a ref, selects existing text, inserts new text, and optionally presses Enter.
func (b *Browser) FillRef(ctx context.Context, target, text string, pressEnter bool) (ActionOutcome, error) {
	entry, box, err := b.resolveRefBox(ctx, target)
	if err != nil {
		return ActionOutcome{}, err
	}
	cx := box.X + box.W/2
	cy := box.Y + box.H/2
	dBox := b.desktopBox(ctx, box)
	preview := clipLabel(text, 36)
	if b.emitVisual("visual.fill", fmt.Sprintf("%q", preview), &dBox) {
		time.Sleep(130 * time.Millisecond)
	}
	b.ShowPointer(ctx, cx, cy)
	_, _ = b.Call(ctx, "DOM.focus", map[string]any{"backendNodeId": entry.BackendDOMNodeID})
	_ = b.DispatchMouse(ctx, "mousePressed", cx, cy, "left", 1, 0, 0)
	_ = b.DispatchMouse(ctx, "mouseReleased", cx, cy, "left", 1, 0, 0)
	// Select all + backspace so existing field content is replaced cleanly.
	_ = b.DispatchKey(ctx, "keyDown", "a", "", 2) // Ctrl+A
	_ = b.DispatchKey(ctx, "keyUp", "a", "", 2)
	_ = b.DispatchKey(ctx, "keyDown", "Backspace", "", 0)
	_ = b.DispatchKey(ctx, "keyUp", "Backspace", "", 0)
	if _, err := b.Call(ctx, "Input.insertText", map[string]any{"text": text}); err != nil {
		return ActionOutcome{}, err
	}
	if pressEnter {
		b.emitVisual("visual.press", "Enter", &dBox)
		_ = b.DispatchKey(ctx, "keyDown", "Enter", "\r", 0)
		_ = b.DispatchKey(ctx, "keyUp", "Enter", "", 0)
		b.waitSettle(ctx, 4*time.Second)
	}
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	b.saveSessionTabs(ctx)
	stopClass, stopReason := snap.DetectStopClass(u, t, nil)
	return ActionOutcome{
		Summary:    fmt.Sprintf("filled %s (%s %q) with %d chars", target, entry.Role, entry.Name, len(text)),
		Changed:    true,
		URL:        u,
		Title:      t,
		Box:        &dBox,
		ViewportW:  b.cfg.Width,
		ViewportH:  b.cfg.Height,
		StopClass:  stopClass,
		StopReason: stopReason,
	}, nil
}

// TypeText inserts plain text into the currently focused control.
func (b *Browser) TypeText(ctx context.Context, text string) (ActionOutcome, error) {
	if _, err := b.Call(ctx, "Input.insertText", map[string]any{"text": text}); err != nil {
		return ActionOutcome{}, err
	}
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{
		Summary:   fmt.Sprintf("typed %d chars", len(text)),
		Changed:   true,
		URL:       u,
		Title:     t,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// PressKey dispatches a key or modifier chord like "Enter", "Escape", "Control+a".
func (b *Browser) PressKey(ctx context.Context, combo string) (ActionOutcome, error) {
	parts := strings.Split(combo, "+")
	mods := 0
	key := parts[len(parts)-1]
	for _, p := range parts[:len(parts)-1] {
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "alt":
			mods |= 1
		case "ctrl", "control":
			mods |= 2
		case "meta", "cmd", "super":
			mods |= 4
		case "shift":
			mods |= 8
		}
	}
	txt := ""
	if key == "Enter" {
		txt = "\r"
	} else if len(key) == 1 && mods == 0 {
		txt = key
	}
	b.emitVisual("visual.press", combo, nil)
	_ = b.DispatchKey(ctx, "keyDown", key, txt, mods)
	_ = b.DispatchKey(ctx, "keyUp", key, "", mods)
	if key == "Enter" {
		b.waitSettle(ctx, 3*time.Second)
	}
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{
		Summary:   fmt.Sprintf("pressed %s", combo),
		Changed:   true,
		URL:       u,
		Title:     t,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// Scroll scrolls the viewport up or down.
func (b *Browser) Scroll(ctx context.Context, dir string, pixels int) (ActionOutcome, error) {
	if pixels <= 0 {
		pixels = 520
	}
	dy := float64(pixels)
	if strings.EqualFold(dir, "up") {
		dy = -dy
	}
	b.emitVisual("visual.scroll", fmt.Sprintf("%s %dpx", strings.ToLower(dir), pixels), nil)
	_ = b.DispatchMouse(ctx, "mouseWheel", float64(b.cfg.Width)/2, float64(b.cfg.Height)/2, "none", 0, 0, dy)
	time.Sleep(150 * time.Millisecond)
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{
		Summary:   fmt.Sprintf("scrolled %s %dpx", dir, pixels),
		Changed:   true,
		URL:       u,
		Title:     t,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// ReadText extracts clean visible body text (capped for token efficiency),
// auto-settling briefly if the page is mid-navigation so reads after fill+enter never return empty.
func (b *Browser) ReadText(ctx context.Context, maxChars int) (string, string, string) {
	b.emitVisual("visual.read", "Reading page text", nil)
	if maxChars <= 0 {
		maxChars = 4000
	}
	if state := b.evalString(ctx, "document.readyState"); state != "complete" {
		b.waitSettle(ctx, 2500*time.Millisecond)
	}
	expr := fmt.Sprintf("(document.body ? document.body.innerText : '').replace(/\\n{3,}/g, '\\n\\n').slice(0, %d)", maxChars)
	txt := b.evalString(ctx, expr)
	if strings.TrimSpace(txt) == "" {
		b.waitSettle(ctx, 1800*time.Millisecond)
		txt = b.evalString(ctx, expr)
	}
	u, t := b.PageInfo(ctx)
	return txt, u, t
}

// WaitText polls (without blind sleeps) until text appears in the page or timeout expires.
func (b *Browser) WaitText(ctx context.Context, needle string, timeout time.Duration) (bool, string, string) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	deadline := time.Now().Add(timeout)
	low := strings.ToLower(needle)
	for time.Now().Before(deadline) {
		txt := strings.ToLower(b.evalString(ctx, "document.body ? document.body.innerText : ''"))
		if strings.Contains(txt, low) {
			u, t := b.PageInfo(ctx)
			return true, u, t
		}
		select {
		case <-ctx.Done():
			u, t := b.PageInfo(ctx)
			return false, u, t
		case <-time.After(200 * time.Millisecond):
		}
	}
	u, t := b.PageInfo(ctx)
	return false, u, t
}

// Back navigates history backward.
func (b *Browser) Back(ctx context.Context) (ActionOutcome, error) {
	_, _ = b.Call(ctx, "Runtime.evaluate", map[string]any{"expression": "history.back()"})
	b.waitSettle(ctx, 5*time.Second)
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{Summary: fmt.Sprintf("back -> %s (%q)", u, t), Changed: true, URL: u, Title: t, ViewportW: b.cfg.Width, ViewportH: b.cfg.Height}, nil
}

// Reload reloads the active page.
func (b *Browser) Reload(ctx context.Context) (ActionOutcome, error) {
	_, err := b.Call(ctx, "Page.reload", nil)
	if err != nil {
		return ActionOutcome{}, err
	}
	b.waitSettle(ctx, 8*time.Second)
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{Summary: fmt.Sprintf("reloaded %s (%q)", u, t), Changed: true, URL: u, Title: t, ViewportW: b.cfg.Width, ViewportH: b.cfg.Height}, nil
}

// Viewport returns the active viewport dimensions.
func (b *Browser) Viewport() (int, int) {
	return b.cfg.Width, b.cfg.Height
}

// ChromePID returns the child Chromium PID for resource telemetry.
func (b *Browser) ChromePID() int {
	if p := b.chromeProc(); p.alive() {
		return p.pid()
	}
	return 0
}

// CDPPort returns the active DevTools remote debugging TCP port.
func (b *Browser) CDPPort() int { return b.cdpPort }

// Display returns the X11 DISPLAY string Chrome is running on (empty if headless).
func (b *Browser) Display() string { return b.displayEnv }

// DownloadsDir returns the active browser downloads directory.
func (b *Browser) DownloadsDir() string { return b.downloadsDir }

// Close shuts Chrome down gracefully so the profile is left clean: CDP Browser.close,
// then SIGTERM, then SIGKILL after 2s. Concurrent callers block until it is done.
func (b *Browser) Close() {
	b.closeOnce.Do(func() {
		saveCtx, saveCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		b.saveSessionTabs(saveCtx)
		saveCancel()
		b.closed.Store(true)
		close(b.done)
		b.quitChrome(2 * time.Second)
		b.sessMu.Lock()
		s := b.sess
		b.sess = nil
		b.sessMu.Unlock()
		s.shutdown()
		b.chromeProc().stop(2 * time.Second)
		b.xvfb.stop(time.Second)
		_ = runtimedir.Remove(b.xvfbRT)
		if strings.HasPrefix(filepath.Base(b.cfg.ProfileDir), "karpat-computer-profile-") {
			_ = os.RemoveAll(b.cfg.ProfileDir)
		} else {
			_ = markCleanExit(b.cfg.ProfileDir)
		}
	})
}

// quitChrome asks Chrome to exit through the browser-level DevTools endpoint, which
// shuts down exactly like File > Exit, and waits up to grace for it to go.
func (b *Browser) quitChrome(grace time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	var ver struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	if err := b.devtoolsJSON(ctx, http.MethodGet, "/json/version", &ver); err != nil || ver.WS == "" {
		return
	}
	conn, err := ws.Dial(ver.WS, grace)
	if err != nil {
		return
	}
	defer conn.Close()
	if err := conn.WriteText([]byte(`{"id":1,"method":"Browser.close"}`)); err != nil {
		return
	}
	if p := b.chromeProc(); p.alive() {
		select {
		case <-p.exited:
		case <-ctx.Done():
		}
		return
	}
	// Chrome we did not start (e.g. launched from the dock): wait for the port to close.
	for ctx.Err() == nil {
		if _, err := b.listTargets(ctx); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// markCleanExit records a normal shutdown in the profile's Preferences so Chrome never
// offers "Restore pages?" after a crash, a SIGKILL or a power cut. Missing files are fine.
func markCleanExit(profileDir string) error {
	if profileDir == "" {
		return nil
	}
	path := filepath.Join(profileDir, "Default", "Preferences")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var prefs map[string]any
	if err := dec.Decode(&prefs); err != nil || prefs == nil {
		return fmt.Errorf("parse %s: %v", path, err)
	}
	prof, _ := prefs["profile"].(map[string]any)
	if prof == nil {
		prof = map[string]any{}
		prefs["profile"] = prof
	}
	if prof["exit_type"] == "Normal" && prof["exited_cleanly"] == true {
		return nil
	}
	prof["exit_type"] = "Normal"
	prof["exited_cleanly"] = true
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(prefs); err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	tmp := path + ".karpat-tmp"
	if err := os.WriteFile(tmp, bytes.TrimRight(buf.Bytes(), "\n"), mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ensureChromeDownloadPrefs seeds download.default_directory in Chrome's Default/Preferences
// so browser downloads always land reliably in downloadsDir without save-as prompts.
func ensureChromeDownloadPrefs(profileDir, downloadsDir string) error {
	if profileDir == "" || downloadsDir == "" {
		return nil
	}
	defDir := filepath.Join(profileDir, "Default")
	if err := os.MkdirAll(defDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(defDir, "Preferences")
	prefs := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		_ = dec.Decode(&prefs)
		if prefs == nil {
			prefs = map[string]any{}
		}
	}
	dl, _ := prefs["download"].(map[string]any)
	if dl == nil {
		dl = map[string]any{}
		prefs["download"] = dl
	}
	if dl["default_directory"] == downloadsDir && dl["prompt_for_download"] == false {
		return nil
	}
	dl["default_directory"] = downloadsDir
	dl["prompt_for_download"] = false
	dl["directory_upgrade"] = true
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(prefs); err != nil {
		return err
	}
	tmp := path + ".karpat-dl-tmp"
	if err := os.WriteFile(tmp, bytes.TrimRight(buf.Bytes(), "\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type savedSessionTabs struct {
	ActiveURL string   `json:"active_url"`
	Tabs      []string `json:"tabs,omitempty"`
}

func isRestorableURL(u string) bool {
	u = strings.TrimSpace(u)
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

func (b *Browser) sessionFilePath() string {
	if b.cfg.ProfileDir == "" || strings.HasPrefix(filepath.Base(b.cfg.ProfileDir), "karpat-computer-profile-") {
		return ""
	}
	return filepath.Join(b.cfg.ProfileDir, "karpat-last-session.json")
}

// saveSessionTabs persists the active & open HTTP(S) tab URLs inside the Chrome profile
// so a daemon or X11 restart restores the user's signed-in tabs instead of landing on about:blank.
func (b *Browser) saveSessionTabs(ctx context.Context) {
	path := b.sessionFilePath()
	if path == "" {
		return
	}
	curURL, _ := b.PageInfo(ctx)
	var urls []string
	seen := map[string]bool{}
	if isRestorableURL(curURL) {
		urls = append(urls, curURL)
		seen[curURL] = true
	}
	if tabs, err := b.ListTabs(ctx); err == nil {
		for _, t := range tabs {
			if isRestorableURL(t.URL) && !seen[t.URL] {
				urls = append(urls, t.URL)
				seen[t.URL] = true
				if len(urls) >= 5 {
					break
				}
			}
		}
	}
	if len(urls) == 0 {
		return
	}
	data, err := json.Marshal(savedSessionTabs{ActiveURL: urls[0], Tabs: urls})
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

// restoreSessionTabs re-opens the last saved tab(s) when Chrome starts on about:blank / newtab.
func (b *Browser) restoreSessionTabs(ctx context.Context) {
	path := b.sessionFilePath()
	if path == "" {
		return
	}
	curURL, _ := b.PageInfo(ctx)
	if isRestorableURL(curURL) {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return
	}
	var saved savedSessionTabs
	if json.Unmarshal(raw, &saved) != nil {
		return
	}
	if !isRestorableURL(saved.ActiveURL) {
		return
	}
	_, _ = b.Call(ctx, "Page.navigate", map[string]any{"url": saved.ActiveURL})
	b.waitSettle(ctx, 4*time.Second)
	for _, extra := range saved.Tabs {
		if extra == saved.ActiveURL || !isRestorableURL(extra) {
			continue
		}
		_, _ = b.Call(ctx, "Target.createTarget", map[string]any{"url": extra})
	}
}

// ParseInt helper for CLI arguments.
func ParseInt(s string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return fallback
	}
	return n
}
