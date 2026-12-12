// Package desktop runs the agent's full Linux desktop: an Xvfb screen with a
// private D-Bus session, the Openbox window manager, a floating tint2 dock,
// x11vnc, an on-demand ffmpeg x11grab stream and xdotool/xclip input.
package desktop

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"karpat.cloud/karpat-computer/internal/runtimedir"
	"karpat.cloud/karpat-computer/internal/ws"
)

// Config configures the full Linux desktop runtime.
type Config struct {
	Enabled bool
	Display string // e.g. ":90" (the next free display is used if it is taken)
	Width   int    // e.g. 1440
	Height  int    // e.g. 900
	VNCPort int    // e.g. 5900 (localhost only)

	// Workspace is the folder Terminal and Files open in (default: $HOME/workspace).
	Workspace string
	// Home receives first-run defaults (terminal theme, default browser) when they
	// are missing (default: the current user's home).
	Home string
}

// Status reports the live state of the full desktop stack.
type Status struct {
	Enabled   bool   `json:"enabled"`
	Running   bool   `json:"running"`
	Display   string `json:"display,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	VNCPort   int    `json:"vnc_port,omitempty"`
	WM        string `json:"wm,omitempty"`
	Panel     string `json:"panel,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Available bool   `json:"available"`
	Note      string `json:"note,omitempty"`
}

// BrowserOpener brings the agent's browser to the front; a non-empty url is
// opened in a new tab.
type BrowserOpener func(ctx context.Context, url string) error

// Manager supervises the desktop session, streams it and injects input.
type Manager struct {
	mu      sync.Mutex
	cfg     Config
	running bool
	wmName  string
	panel   string
	note    string
	rt      string   // runtime dir: generated configs, launchers, wallpaper, D-Bus socket
	env     []string // session variables added on top of os.Environ (see Env)
	procs   []*proc  // session processes in start order (Xvfb first)

	browserArgv []string
	opener      BrowserOpener

	// privHome: the caller has a live login session, so the desktop keeps its XDG
	// config and data dirs inside rt instead of the caller's real home (privhome.go).
	privHome bool

	frameMu      sync.RWMutex
	latestJPEG   []byte
	frameVersion uint64
	frameCond    chan struct{}
	viewerCount  int
	grabCancel   context.CancelFunc
	grabCtx      context.Context // identifies the running grab loop
	grabVariant  int             // index into grabVariants that this ffmpeg accepts
	shotMu       sync.Mutex      // one one-shot capture at a time

	inputMu sync.Mutex // serialises every input action (pipe and exec)
	xdo     *xdoPipe
	wheel   wheelAccumulator // vertical
	hwheel  wheelAccumulator // horizontal (shift+wheel, trackpads)

	// x11vnc is started lazily only while at least one /vnc client is connected,
	// saving ~18 MB RAM and idle CPU during normal MJPEG viewing.
	vncMu        sync.Mutex
	vncProc      *proc
	vncClients   int
	vncIdleTimer *time.Timer
}

// New returns a stopped desktop manager.
func New(cfg Config) *Manager {
	if cfg.Display == "" {
		cfg.Display = ":90"
	}
	if cfg.Width <= 0 {
		cfg.Width = 1440
	}
	if cfg.Height <= 0 {
		cfg.Height = 900
	}
	if cfg.VNCPort <= 0 {
		cfg.VNCPort = 5900
	}
	if cfg.Home == "" {
		cfg.Home, _ = os.UserHomeDir()
	}
	if cfg.Workspace == "" && cfg.Home != "" {
		cfg.Workspace = filepath.Join(cfg.Home, "workspace")
	}
	return &Manager{cfg: cfg, frameCond: make(chan struct{})}
}

// HasDesktopBinaries reports whether the minimum desktop stack is installed.
func HasDesktopBinaries() bool {
	_, errX := exec.LookPath("Xvfb")
	_, errT := exec.LookPath("xdotool")
	return errX == nil && errT == nil
}

// Start launches Xvfb, D-Bus, the wallpaper, Openbox, the dock and x11vnc.
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		return nil
	}
	if !m.cfg.Enabled {
		m.note = "browser-only mode (start with --mode desktop for full Linux desktop)"
		return nil
	}
	xvfbPath, err := exec.LookPath("Xvfb")
	if err != nil {
		m.note = "Xvfb not installed — staying in lightweight browser mode"
		return fmt.Errorf("Xvfb not found: %w", err)
	}

	rt, err := runtimeDir()
	if err != nil {
		return err
	}
	m.rt = rt
	m.privHome = callerHasSession()
	if m.cfg.Workspace != "" {
		_ = os.MkdirAll(m.cfg.Workspace, 0o755)
	}

	disp := pickDisplay(m.cfg.Display)
	m.cfg.Display = disp
	m.env = m.sessionEnv(disp, "")
	xvfb, err := spawn(m.baseEnvLocked(), xvfbPath, disp,
		"-screen", "0", fmt.Sprintf("%dx%dx24", m.cfg.Width, m.cfg.Height),
		"-dpi", "96", "-nolisten", "tcp", "-ac")
	if err != nil {
		m.stopLocked() // removes the runtime dir
		return fmt.Errorf("start Xvfb: %w", err)
	}
	m.procs = append(m.procs, xvfb)
	if err := waitForPath(x11Socket(disp), 6*time.Second, xvfb.exited); err != nil {
		m.stopLocked()
		return fmt.Errorf("Xvfb %s did not come up: %w", disp, err)
	}

	if bus, addr := startDBus(rt, m.baseEnvLocked()); bus != nil {
		m.procs = append(m.procs, bus)
		m.env = m.sessionEnv(disp, addr)
	}
	env := m.baseEnvLocked()

	if err := writeSessionFiles(rt, m.cfg, m.browserArgv); err != nil {
		fmt.Fprintf(os.Stderr, "karpat-computer: desktop: %v\n", err)
	}
	if err := m.writeDesktopDefaults(rt); err != nil {
		fmt.Fprintf(os.Stderr, "karpat-computer: desktop: %v\n", err)
	}

	setWallpaper(env, filepath.Join(rt, wallpaperName(m.cfg.Width, m.cfg.Height)))

	for _, wm := range []struct {
		bin, name string
		args      []string
	}{
		{"openbox", "openbox", []string{"--sm-disable", "--config-file", filepath.Join(rt, "openbox", "rc.xml")}},
		{"xfwm4", "xfwm4", []string{"--compositor=off", "--sm-client-disable"}},
		{"fluxbox", "fluxbox", nil},
	} {
		p, err := exec.LookPath(wm.bin)
		if err != nil {
			continue
		}
		if wp, err := spawn(env, p, wm.args...); err == nil {
			m.wmName = wm.name
			m.procs = append(m.procs, wp)
			time.Sleep(300 * time.Millisecond) // let it manage the root window before the dock maps
			break
		}
	}

	if p, err := exec.LookPath("tint2"); err == nil {
		if pp, err := spawn(env, p, "-c", filepath.Join(rt, "tint2rc")); err == nil {
			m.panel = "tint2"
			m.procs = append(m.procs, pp)
		}
	} else if p, err := exec.LookPath("xfce4-panel"); err == nil {
		if pp, err := spawn(env, p, "--disable-wm-check"); err == nil {
			m.panel = "xfce4-panel"
			m.procs = append(m.procs, pp)
		}
	}

	// x11vnc is intentionally started lazily on first /vnc client in HandleWebsockify
	// to keep idle RAM minimal on 2-4 GB VPS boxes.

	m.xdo = newXdoPipe(env)
	m.running = true
	m.note = fmt.Sprintf("full desktop live on %s (%dx%d, %s)", disp, m.cfg.Width, m.cfg.Height, m.wmName)

	go m.warmInput()
	// Prime /frame.jpg so the first viewer never sees an empty screen.
	go func() {
		time.Sleep(600 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_, _ = m.CaptureFrame(ctx, 78)
	}()
	return nil
}

// runtimeDir creates the session's own private directory for generated session
// files, the D-Bus socket and xdg/ (the session's XDG_RUNTIME_DIR). It is new on
// every Start, mode 0700, never under /run/user, and removed on Stop.
func runtimeDir() (string, error) {
	dir, err := runtimedir.New("karpat-desktop")
	if err != nil {
		return "", fmt.Errorf("desktop runtime dir: %w", err)
	}
	xdg := filepath.Join(dir, "xdg")
	if err := os.Mkdir(xdg, 0o700); err != nil {
		_ = runtimedir.Remove(dir)
		return "", fmt.Errorf("desktop runtime dir: %w", err)
	}
	if err := runtimedir.Check(xdg); err != nil {
		_ = runtimedir.Remove(dir)
		return "", err
	}
	return dir, nil
}

func x11Socket(disp string) string {
	n := strings.TrimPrefix(disp, ":")
	if i := strings.IndexByte(n, '.'); i >= 0 {
		n = n[:i]
	}
	return "/tmp/.X11-unix/X" + n
}

// pickDisplay keeps the wanted display when it is free, else the next free one.
func pickDisplay(want string) string {
	taken := func(n string) bool {
		if _, err := os.Stat("/tmp/.X" + n + "-lock"); err == nil {
			return true
		}
		_, err := os.Stat("/tmp/.X11-unix/X" + n)
		return err == nil
	}
	if n := strings.TrimPrefix(want, ":"); n != "" && !taken(n) {
		return want
	}
	for n := 91; n <= 130; n++ {
		if !taken(fmt.Sprint(n)) {
			return fmt.Sprintf(":%d", n)
		}
	}
	return want
}

func waitForPath(path string, timeout time.Duration, exited <-chan struct{}) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case <-exited:
			return errors.New("process exited")
		default:
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startDBus runs a private session bus so GTK apps (xfce4-terminal, Thunar) and
// Chrome get a working D-Bus without touching any other session.
func startDBus(rt string, env []string) (*proc, string) {
	bin, err := exec.LookPath("dbus-daemon")
	if err != nil {
		return nil, ""
	}
	sock := filepath.Join(rt, "bus")
	_ = os.Remove(sock)
	addr := "unix:path=" + sock
	p, err := spawn(env, bin, "--session", "--nofork", "--nopidfile", "--address="+addr)
	if err != nil {
		return nil, ""
	}
	if err := waitForPath(sock, 3*time.Second, p.exited); err != nil {
		p.stop(time.Second)
		return nil, ""
	}
	return p, addr
}

// sessionEnv lists the variables every desktop process gets on top of os.Environ.
func (m *Manager) sessionEnv(disp, busAddr string) []string {
	env := []string{
		"DISPLAY=" + disp,
		"XDG_SESSION_TYPE=x11",
		"GDK_BACKEND=x11",
		"QT_QPA_PLATFORM=xcb",
		"XCURSOR_THEME=Adwaita",
		"XCURSOR_SIZE=24",
		"NO_AT_BRIDGE=1",
		"BROWSER=" + filepath.Join(m.rt, "bin", "karpat-chrome"),
	}
	if m.cfg.Workspace != "" {
		env = append(env, "KC_WORKSPACE="+m.cfg.Workspace)
	}
	env = append(env, m.privateHomeEnv()...)
	// Always the session's own runtime dir and buses, never the caller's: with an
	// inherited /run/user/<uid> the private bus started an AT-SPI bus in the user's
	// real session (ROOT-FIXES.md, 2026-12-12).
	return append(env, runtimedir.Env(filepath.Join(m.rt, "xdg"), busAddr)...)
}

// strippedEnv are inherited variables that would leak desktop apps into another
// session (a developer's Wayland screen, their session bus or session manager).
var strippedEnv = []string{
	"DISPLAY", "WAYLAND_DISPLAY", "WAYLAND_SOCKET", "DBUS_SESSION_BUS_ADDRESS", "SESSION_MANAGER",
	"XDG_CURRENT_DESKTOP", "XDG_SESSION_DESKTOP", "DESKTOP_SESSION", "GTK_THEME",
	"XDG_RUNTIME_DIR", "AT_SPI_BUS_ADDRESS",
}

// mergeEnv returns base without the stripped keys and the keys set in extra, then extra.
func mergeEnv(base, extra []string, strip []string) []string {
	drop := map[string]bool{}
	for _, k := range strip {
		drop[k] = true
	}
	for _, kv := range extra {
		if i := strings.IndexByte(kv, '='); i > 0 {
			drop[kv[:i]] = true
		}
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		if i := strings.IndexByte(kv, '='); i > 0 && drop[kv[:i]] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

func (m *Manager) baseEnvLocked() []string {
	extra := append(append([]string(nil), m.env...), "GTK_THEME=Adwaita:dark")
	return mergeEnv(runtimedir.Scrub(os.Environ()), extra, strippedEnv)
}

func (m *Manager) baseEnv() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.baseEnvLocked()
}

// Env returns the session variables (DISPLAY, D-Bus, cursor theme, BROWSER, ...)
// that the browser should share with the desktop. Empty until Start succeeds.
func (m *Manager) Env() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return nil
	}
	return append([]string(nil), m.env...)
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Status{
		Enabled:   m.cfg.Enabled,
		Running:   m.running,
		Display:   m.cfg.Display,
		Width:     m.cfg.Width,
		Height:    m.cfg.Height,
		VNCPort:   m.cfg.VNCPort,
		WM:        m.wmName,
		Panel:     m.panel,
		Workspace: m.cfg.Workspace,
		Available: HasDesktopBinaries(),
		Note:      m.note,
	}
}

func (m *Manager) Viewport() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.Width, m.cfg.Height
}

func (m *Manager) DisplayEnv() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return ""
	}
	return m.cfg.Display
}

func (m *Manager) isRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// SetBrowserCommand records how the agent's browser is launched (same binary,
// profile and DevTools port), so the dock, the root menu and $BROWSER open that
// browser instead of a second, unattached one.
func (m *Manager) SetBrowserCommand(argv []string) {
	m.mu.Lock()
	m.browserArgv = append([]string(nil), argv...)
	rt := m.rt
	m.mu.Unlock()
	if rt != "" {
		if err := writeBrowserWrapper(rt, argv); err != nil {
			fmt.Fprintf(os.Stderr, "karpat-computer: desktop: %v\n", err)
		}
	}
}

// SetBrowserOpener installs the hook LaunchApp("chrome") uses to raise the
// agent's browser window (and open a URL in a new tab).
func (m *Manager) SetBrowserOpener(fn BrowserOpener) {
	m.mu.Lock()
	m.opener = fn
	m.mu.Unlock()
}

// launchPlan is what LaunchApp will run for a command line.
type launchPlan struct {
	browser bool     // raise the agent's browser (url optional)
	url     string   // for browser plans
	argv    []string // otherwise: program and arguments
}

var (
	browserAliases  = map[string]bool{"chrome": true, "browser": true, "web": true, "google-chrome": true, "google-chrome-stable": true, "chromium": true, "chromium-browser": true}
	terminalAliases = map[string]bool{"terminal": true, "term": true, "shell": true, "xfce4-terminal": true, "x-terminal-emulator": true}
	filesAliases    = map[string]bool{"files": true, "file-manager": true, "filemanager": true, "thunar": true}
)

// planLaunch maps the dock names (chrome, terminal, files) to the session
// launchers; anything else runs through /bin/sh.
func planLaunch(rt, cmdLine string) launchPlan {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return launchPlan{}
	}
	name := strings.ToLower(fields[0])
	plain := !shellish(fields)
	switch {
	case browserAliases[name] && plain:
		url := ""
		for _, f := range fields[1:] {
			if !strings.HasPrefix(f, "-") {
				url = f
				break
			}
		}
		return launchPlan{browser: true, url: url}
	case terminalAliases[name] && len(fields) == 1:
		return launchPlan{argv: []string{filepath.Join(rt, "bin", "karpat-terminal")}}
	case filesAliases[name] && plain && !strings.ContainsAny(cmdLine, `'"\`):
		return launchPlan{argv: append([]string{filepath.Join(rt, "bin", "karpat-files")}, fields[1:]...)}
	}
	return launchPlan{argv: []string{"/bin/sh", "-c", cmdLine}}
}

// shellish reports whether a command line needs a shell (operators, expansions).
func shellish(fields []string) bool {
	for _, f := range fields {
		switch f {
		case "|", "||", "&", "&&", ";", ">", ">>", "<", "2>&1":
			return true
		}
		if strings.ContainsAny(f, "`$") || strings.HasSuffix(f, ";") {
			return true
		}
	}
	return false
}

// LaunchApp opens an app on the desktop. "chrome", "terminal" and "files" open
// the agent's browser, a terminal in the workspace and the file manager in the
// workspace; any other command line runs through /bin/sh in the workspace.
func (m *Manager) LaunchApp(cmdLine string) error {
	m.mu.Lock()
	running, rt, opener := m.running, m.rt, m.opener
	m.mu.Unlock()
	if !running {
		return fmt.Errorf("desktop mode is not running (start daemon with --mode desktop)")
	}
	cmdLine = strings.TrimSpace(cmdLine)
	if cmdLine == "" {
		return fmt.Errorf("app command required")
	}
	plan := planLaunch(rt, cmdLine)
	if plan.browser {
		if opener != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			return opener(ctx, plan.url)
		}
		plan.argv = []string{filepath.Join(rt, "bin", "karpat-chrome")}
		if plan.url != "" {
			plan.argv = append(plan.argv, plan.url)
		}
	}
	return m.spawnApp(plan.argv)
}

// spawnApp starts a desktop app detached from the daemon's lifetime and reaps it.
func (m *Manager) spawnApp(argv []string) error {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = m.baseEnv()
	if ws := m.Status().Workspace; ws != "" && isDir(ws) {
		cmd.Dir = ws
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// ensureVNC lazily starts x11vnc on demand and increments the active client count.
func (m *Manager) ensureVNC(disp string, port int) error {
	m.vncMu.Lock()
	defer m.vncMu.Unlock()
	if m.vncIdleTimer != nil {
		m.vncIdleTimer.Stop()
		m.vncIdleTimer = nil
	}
	if !m.vncProc.alive() {
		p, err := exec.LookPath("x11vnc")
		if err != nil {
			return fmt.Errorf("x11vnc not installed")
		}
		vnc, err := spawn(m.baseEnv(), p, "-display", disp, "-localhost",
			"-rfbport", fmt.Sprint(port),
			"-forever", "-shared", "-nopw", "-noxdamage", "-quiet")
		if err != nil {
			return err
		}
		m.vncProc = vnc
		// Wait briefly for x11vnc to bind its localhost TCP port.
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		deadline := time.Now().Add(2500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if c, derr := net.DialTimeout("tcp", addr, 150*time.Millisecond); derr == nil {
				_ = c.Close()
				break
			}
			time.Sleep(60 * time.Millisecond)
		}
	}
	m.vncClients++
	return nil
}

func (m *Manager) releaseVNC() {
	m.vncMu.Lock()
	defer m.vncMu.Unlock()
	if m.vncClients > 0 {
		m.vncClients--
	}
	if m.vncClients == 0 && m.vncProc.alive() {
		if m.vncIdleTimer != nil {
			m.vncIdleTimer.Stop()
		}
		m.vncIdleTimer = time.AfterFunc(45*time.Second, func() {
			m.vncMu.Lock()
			if m.vncClients == 0 && m.vncProc.alive() {
				p := m.vncProc
				m.vncProc = nil
				m.vncMu.Unlock()
				p.stop(1500 * time.Millisecond)
				return
			}
			m.vncMu.Unlock()
		})
	}
}

func (m *Manager) stopVNC() {
	m.vncMu.Lock()
	if m.vncIdleTimer != nil {
		m.vncIdleTimer.Stop()
		m.vncIdleTimer = nil
	}
	p := m.vncProc
	m.vncProc = nil
	m.vncClients = 0
	m.vncMu.Unlock()
	if p != nil {
		p.stop(1500 * time.Millisecond)
	}
}

// HandleWebsockify bridges an authenticated browser WebSocket to the localhost x11vnc port.
func (m *Manager) HandleWebsockify(w http.ResponseWriter, r *http.Request) {
	st := m.Status()
	if !st.Running {
		http.Error(w, "desktop mode not active", http.StatusServiceUnavailable)
		return
	}
	if err := m.ensureVNC(st.Display, st.VNCPort); err != nil {
		http.Error(w, "vnc backend unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer m.releaseVNC()

	tcpConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", st.VNCPort), 3*time.Second)
	if err != nil {
		http.Error(w, "vnc backend unavailable", http.StatusBadGateway)
		return
	}
	wsConn, err := ws.Accept(w, r, "binary")
	if err != nil {
		_ = tcpConn.Close()
		return
	}
	defer func() {
		_ = wsConn.Close()
		_ = tcpConn.Close()
	}()

	done := make(chan struct{}, 2)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := tcpConn.Read(buf)
			if n > 0 {
				if werr := wsConn.WriteBinary(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	go func() {
		for {
			msg, err := wsConn.ReadMessage()
			if err != nil {
				break
			}
			if len(msg) > 0 {
				if _, werr := tcpConn.Write(msg); werr != nil {
					break
				}
			}
		}
		done <- struct{}{}
	}()
	<-done
}

// Stop ends the stream, the input pipe and every session process (Xvfb last).
// Stop the browser first: Chrome that loses its X server mid-run reports a crash.
func (m *Manager) Stop() {
	m.frameMu.Lock()
	if m.grabCancel != nil {
		m.grabCancel()
		m.grabCancel = nil
	}
	m.frameMu.Unlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}

func (m *Manager) stopLocked() {
	defer m.removeRuntimeLocked() // after every session process is gone
	m.stopVNC()
	if m.xdo != nil {
		m.xdo.close()
		m.xdo = nil
	}
	procs := m.procs
	m.procs = nil
	m.running = false
	if len(procs) == 0 {
		return
	}
	// Everything above the X server stops in parallel, then the X server.
	var wg sync.WaitGroup
	for _, p := range procs[1:] {
		wg.Add(1)
		go func(p *proc) {
			defer wg.Done()
			p.stop(1500 * time.Millisecond)
		}(p)
	}
	wg.Wait()
	procs[0].stop(time.Second)
}

// removeRuntimeLocked deletes the session's private runtime dir.
func (m *Manager) removeRuntimeLocked() {
	if m.rt == "" {
		return
	}
	if err := runtimedir.Remove(m.rt); err != nil {
		fmt.Fprintf(os.Stderr, "karpat-computer: desktop: %v\n", err)
	}
	m.rt = ""
}

// proc is a supervised child process.
type proc struct {
	cmd    *exec.Cmd
	exited chan struct{}
}

// spawn starts a session process with stdio on /dev/null (a pipe would make Wait
// hang on grandchildren that inherit it).
func spawn(env []string, bin string, args ...string) (*proc, error) {
	// Refuse a child that would share the user's runtime dir or buses (nil env inherits them).
	if err := runtimedir.CheckEnv(env); err != nil {
		return nil, fmt.Errorf("refusing to start %s: %w", filepath.Base(bin), err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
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

// stop sends SIGTERM, waits up to grace, then kills.
func (p *proc) stop(grace time.Duration) {
	if !p.alive() {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited:
		return
	case <-time.After(grace):
	}
	_ = p.cmd.Process.Kill()
	select {
	case <-p.exited:
	case <-time.After(2 * time.Second):
	}
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}
