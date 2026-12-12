package desktop

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"karpat.cloud/karpat-computer/internal/ws"
)

// Config configures the Full Linux Desktop runtime (Xvfb + WM/Panel + x11vnc + ffmpeg x11grab + xdotool).
type Config struct {
	Enabled bool
	Display string // e.g. ":90"
	Width   int    // e.g. 1440
	Height  int    // e.g. 900
	VNCPort int    // e.g. 5900 (localhost only)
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
	Available bool   `json:"available"`
	Note      string `json:"note,omitempty"`
}

// Manager supervises an isolated full Linux desktop (Xvfb + xfwm4/openbox + tint2/panel + x11vnc),
// streams adaptive on-demand full-desktop MJPEG frames (0% idle CPU), dispatches genuine OS-level
// X11 mouse/keyboard/clipboard input (xdotool + xclip), and proxies /vnc WebSocket traffic.
type Manager struct {
	mu      sync.Mutex
	cfg     Config
	running bool
	wmName  string
	note    string
	procs   []*exec.Cmd

	frameMu      sync.RWMutex
	latestJPEG   []byte
	frameVersion uint64
	frameCond    chan struct{}
	viewerCount  int
	grabCancel   context.CancelFunc

	inputMu sync.Mutex
}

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
	return &Manager{
		cfg:       cfg,
		frameCond: make(chan struct{}),
	}
}

func HasDesktopBinaries() bool {
	_, errX := exec.LookPath("Xvfb")
	_, errT := exec.LookPath("xdotool")
	return errX == nil && errT == nil
}

func (m *Manager) baseEnv() []string {
	return append(os.Environ(),
		"DISPLAY="+m.cfg.Display,
		"XDG_CURRENT_DESKTOP=XFCE",
		"NO_AT_BRIDGE=1",
	)
}

// Start launches Xvfb + sleek dark desktop backdrop + lightweight window manager + taskbar + x11vnc.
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

	// Pick a free display if the configured one already has a lock file
	disp := m.cfg.Display
	if lockNum := strings.TrimPrefix(disp, ":"); lockNum != "" {
		if _, err := os.Stat("/tmp/.X" + lockNum + "-lock"); err == nil {
			for n := 91; n <= 115; n++ {
				if _, err := os.Stat(fmt.Sprintf("/tmp/.X%d-lock", n)); os.IsNotExist(err) {
					disp = fmt.Sprintf(":%d", n)
					break
				}
			}
		}
	}
	m.cfg.Display = disp

	screenSpec := fmt.Sprintf("%dx%dx24", m.cfg.Width, m.cfg.Height)
	xvfb := exec.Command(xvfbPath, disp, "-screen", "0", screenSpec, "-nolisten", "tcp", "-ac")
	xvfb.Stdout = io.Discard
	xvfb.Stderr = io.Discard
	if err := xvfb.Start(); err != nil {
		return fmt.Errorf("start Xvfb: %w", err)
	}
	m.procs = append(m.procs, xvfb)

	// Wait for X11 socket
	sock := "/tmp/.X11-unix/X" + strings.TrimPrefix(disp, ":")
	for i := 0; i < 30; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	env := m.baseEnv()

	// Set a clean dark slate studio wallpaper (never ugly X11 grey mesh!)
	if p, err := exec.LookPath("xsetroot"); err == nil {
		c := exec.Command(p, "-solid", "#14161b")
		c.Env = env
		_ = c.Run()
	}

	// Start clean window manager (openbox or xfwm4 — zero first-run popups!)
	for _, cand := range []struct {
		bin  string
		args []string
		name string
	}{
		{"openbox", nil, "openbox"},
		{"xfwm4", []string{"--compositor=off"}, "xfwm4"},
		{"fluxbox", nil, "fluxbox"},
	} {
		if p, err := exec.LookPath(cand.bin); err == nil {
			wm := exec.Command(p, cand.args...)
			wm.Env = env
			wm.Stdout = io.Discard
			wm.Stderr = io.Discard
			if err := wm.Start(); err == nil {
				m.wmName = cand.name
				m.procs = append(m.procs, wm)
				time.Sleep(350 * time.Millisecond)
				break
			}
		}
	}

	// Start sleek bottom taskbar (tint2 with clean config, or xfce4-panel)
	if tint2Path, err := exec.LookPath("tint2"); err == nil {
		cfgPath := writeSleekTint2Config()
		panel := exec.Command(tint2Path, "-c", cfgPath)
		panel.Env = env
		panel.Stdout = io.Discard
		panel.Stderr = io.Discard
		if err := panel.Start(); err == nil {
			m.procs = append(m.procs, panel)
		}
	} else if panelPath, err := exec.LookPath("xfce4-panel"); err == nil {
		panel := exec.Command(panelPath)
		panel.Env = env
		panel.Stdout = io.Discard
		panel.Stderr = io.Discard
		if err := panel.Start(); err == nil {
			m.procs = append(m.procs, panel)
		}
	}

	// Optional x11vnc on localhost for /vnc WebSocket bridge
	if x11vncPath, err := exec.LookPath("x11vnc"); err == nil {
		vnc := exec.Command(
			x11vncPath,
			"-display", disp,
			"-localhost",
			"-rfbport", fmt.Sprintf("%d", m.cfg.VNCPort),
			"-forever",
			"-shared",
			"-nopw",
			"-noxdamage",
			"-quiet",
		)
		vnc.Env = env
		vnc.Stdout = io.Discard
		vnc.Stderr = io.Discard
		if err := vnc.Start(); err == nil {
			m.procs = append(m.procs, vnc)
		}
	}

	m.running = true
	m.note = fmt.Sprintf("full desktop live on %s (%dx%d, %s)", disp, m.cfg.Width, m.cfg.Height, m.wmName)

	// Capture an initial desktop frame immediately so /frame.jpg is never empty
	go func() {
		time.Sleep(500 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_, _ = m.CaptureFrame(ctx, 78)
	}()
	return nil
}

func writeSleekTint2Config() string {
	dir := "/tmp/karpat-desktop"
	_ = os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "tint2rc")
	cfg := `# Minimal Karpat Linux Desktop Bottom Bar
rounded = 0
border_width = 0
background_color = #0f1116 94
border_color = #262933 100

rounded = 6
border_width = 0
background_color = #232734 100

rounded = 6
border_width = 0
background_color = #1a1d26 100

panel_items = LTSC
panel_size = 100% 38
panel_margin = 0 0
panel_padding = 8 4 8
panel_background_id = 1
panel_position = bottom center horizontal
panel_layer = top
panel_monitor = all
strut_policy = follow_size

launcher_padding = 6 2 8
launcher_icon_size = 22
launcher_item_app = /usr/share/applications/google-chrome.desktop
launcher_item_app = /usr/share/applications/xfce4-terminal.desktop
launcher_item_app = /usr/share/applications/thunar.desktop

taskbar_mode = single_desktop
taskbar_padding = 6 2 6
task_maximum_size = 220 30
task_padding = 8 4 6
task_font = Sans 9.5
task_font_color = #b4bac8 100
task_active_font_color = #ffffff 100
task_background_id = 3
task_active_background_id = 2
task_icon = 1
task_text = 1
task_centered = 0
mouse_left = toggle_iconify
mouse_middle = close

time1_format = %a %b %d  %H:%M
time1_font = Sans 9.5
clock_font_color = #d8dce6 100
clock_padding = 10 0
`
	_ = os.WriteFile(p, []byte(cfg), 0o600)
	return p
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

// --- Full-Desktop Live Streaming (ffmpeg x11grab -> MJPEG, 0% CPU when no viewers connected!) ---

func (m *Manager) ViewerAttach() {
	m.frameMu.Lock()
	m.viewerCount++
	needStart := m.grabCancel == nil
	var ctx context.Context
	if needStart {
		ctx, m.grabCancel = context.WithCancel(context.Background())
	}
	m.frameMu.Unlock()

	if needStart {
		go m.runGrabLoop(ctx)
	}
}

func (m *Manager) ViewerDetach() {
	m.frameMu.Lock()
	if m.viewerCount > 0 {
		m.viewerCount--
	}
	var cancel context.CancelFunc
	if m.viewerCount == 0 && m.grabCancel != nil {
		cancel = m.grabCancel
		m.grabCancel = nil
	}
	m.frameMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) ViewerCount() int {
	m.frameMu.RLock()
	defer m.frameMu.RUnlock()
	return m.viewerCount
}

func (m *Manager) LatestFrame() ([]byte, uint64, <-chan struct{}) {
	m.frameMu.RLock()
	defer m.frameMu.RUnlock()
	return m.latestJPEG, m.frameVersion, m.frameCond
}

func (m *Manager) publishFrame(jpeg []byte) {
	m.frameMu.Lock()
	m.latestJPEG = jpeg
	m.frameVersion++
	close(m.frameCond)
	m.frameCond = make(chan struct{})
	m.frameMu.Unlock()
}

func (m *Manager) runGrabLoop(ctx context.Context) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		// Fallback to polling CaptureFrame if ffmpeg isn't installed
		ticker := time.NewTicker(350 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
				_, _ = m.CaptureFrame(cctx, 72)
				cancel()
			}
		}
	}

	for ctx.Err() == nil {
		st := m.Status()
		if !st.Running {
			return
		}
		cmd := exec.CommandContext(ctx, ffmpegBin,
			"-loglevel", "error",
			"-f", "x11grab",
			"-draw_mouse", "1",
			"-framerate", "14",
			"-video_size", fmt.Sprintf("%dx%d", st.Width, st.Height),
			"-i", st.Display,
			"-f", "image2pipe",
			"-vcodec", "mjpeg",
			"-q:v", "6",
			"-",
		)
		cmd.Env = m.baseEnv()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if err := cmd.Start(); err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		readMJPEGStream(stdout, m.publishFrame)
		_ = cmd.Wait()
		if ctx.Err() == nil {
			time.Sleep(300 * time.Millisecond)
		}
	}
}

// readMJPEGStream splits concatenated JPEG frames (SOI 0xFF 0xD8 .. EOI 0xFF 0xD9) from ffmpeg image2pipe.
func readMJPEGStream(r io.Reader, onFrame func([]byte)) {
	br := bufio.NewReaderSize(r, 256*1024)
	var buf bytes.Buffer
	inFrame := false
	prev := byte(0)

	chunk := make([]byte, 32*1024)
	for {
		n, err := br.Read(chunk)
		for i := 0; i < n; i++ {
			b := chunk[i]
			if !inFrame {
				if prev == 0xFF && b == 0xD8 {
					buf.Reset()
					buf.WriteByte(0xFF)
					buf.WriteByte(0xD8)
					inFrame = true
				}
			} else {
				buf.WriteByte(b)
				if prev == 0xFF && b == 0xD9 {
					frame := make([]byte, buf.Len())
					copy(frame, buf.Bytes())
					onFrame(frame)
					inFrame = false
					buf.Reset()
				} else if buf.Len() > 8*1024*1024 {
					inFrame = false
					buf.Reset()
				}
			}
			prev = b
		}
		if err != nil {
			return
		}
	}
}

// CaptureFrame captures one crisp JPEG of the entire X11 desktop.
func (m *Manager) CaptureFrame(ctx context.Context, quality int) ([]byte, error) {
	st := m.Status()
	if !st.Running {
		return nil, fmt.Errorf("desktop not running")
	}
	if ffmpegBin, err := exec.LookPath("ffmpeg"); err == nil {
		q := 5
		if quality > 0 && quality < 60 {
			q = 9
		}
		cmd := exec.CommandContext(ctx, ffmpegBin,
			"-loglevel", "error",
			"-f", "x11grab",
			"-draw_mouse", "1",
			"-video_size", fmt.Sprintf("%dx%d", st.Width, st.Height),
			"-i", st.Display,
			"-vframes", "1",
			"-f", "image2pipe",
			"-vcodec", "mjpeg",
			"-q:v", fmt.Sprintf("%d", q),
			"-",
		)
		cmd.Env = m.baseEnv()
		out, err := cmd.Output()
		if err == nil && len(out) > 100 {
			m.publishFrame(out)
			return out, nil
		}
	}
	return nil, fmt.Errorf("failed to capture desktop frame (ffmpeg required)")
}

// --- Genuine OS-Level X11 Input (works across Chrome tabs, Terminal, Files, and ANY Linux app!) ---

func (m *Manager) runXdo(ctx context.Context, args ...string) error {
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	if !m.Status().Running {
		return fmt.Errorf("desktop not running")
	}
	c := exec.CommandContext(ctx, "xdotool", args...)
	c.Env = m.baseEnv()
	return c.Run()
}

func xdoButton(btn string) string {
	switch strings.ToLower(btn) {
	case "right":
		return "3"
	case "middle":
		return "2"
	default:
		return "1"
	}
}

func (m *Manager) MouseMove(ctx context.Context, x, y float64) error {
	return m.runXdo(ctx, "mousemove", fmt.Sprintf("%d", int(x)), fmt.Sprintf("%d", int(y)))
}

func (m *Manager) MouseDown(ctx context.Context, x, y float64, button string) error {
	return m.runXdo(ctx, "mousemove", fmt.Sprintf("%d", int(x)), fmt.Sprintf("%d", int(y)), "mousedown", xdoButton(button))
}

func (m *Manager) MouseUp(ctx context.Context, x, y float64, button string) error {
	return m.runXdo(ctx, "mousemove", fmt.Sprintf("%d", int(x)), fmt.Sprintf("%d", int(y)), "mouseup", xdoButton(button))
}

func (m *Manager) MouseClick(ctx context.Context, x, y float64, button string, count int) error {
	if count <= 0 {
		count = 1
	}
	return m.runXdo(ctx, "mousemove", fmt.Sprintf("%d", int(x)), fmt.Sprintf("%d", int(y)), "click", "--repeat", fmt.Sprintf("%d", count), xdoButton(button))
}

func (m *Manager) Wheel(ctx context.Context, x, y, deltaY float64) error {
	btn := "5" // scroll down
	if deltaY < 0 {
		btn = "4" // scroll up
	}
	steps := int(abs(deltaY) / 40)
	if steps < 1 {
		steps = 1
	}
	if steps > 8 {
		steps = 8
	}
	return m.runXdo(ctx, "mousemove", fmt.Sprintf("%d", int(x)), fmt.Sprintf("%d", int(y)), "click", "--repeat", fmt.Sprintf("%d", steps), btn)
}

func (m *Manager) TypeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	return m.runXdo(ctx, "type", "--clearmodifiers", "--delay", "4", "--", text)
}

func (m *Manager) PressKey(ctx context.Context, key string, modifiers int) error {
	sym := mapBrowserKeyToX11(key)
	var parts []string
	if modifiers&2 != 0 {
		parts = append(parts, "ctrl")
	}
	if modifiers&1 != 0 {
		parts = append(parts, "alt")
	}
	if modifiers&8 != 0 {
		parts = append(parts, "shift")
	}
	if modifiers&4 != 0 {
		parts = append(parts, "super")
	}
	parts = append(parts, sym)
	return m.runXdo(ctx, "key", "--clearmodifiers", strings.Join(parts, "+"))
}

// PasteTextClipboard writes text into the X11 clipboard (xclip) and dispatches Ctrl+V natively!
func (m *Manager) PasteTextClipboard(ctx context.Context, text string) error {
	if _, err := exec.LookPath("xclip"); err == nil {
		c := exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-i")
		c.Env = m.baseEnv()
		c.Stdin = strings.NewReader(text)
		if err := c.Run(); err == nil {
			return m.runXdo(ctx, "key", "--clearmodifiers", "ctrl+v")
		}
	}
	return m.TypeText(ctx, text)
}

// PasteImageClipboard puts an image on the real X11 clipboard and triggers Ctrl+V inside the focused app/tab!
func (m *Manager) PasteImageClipboard(ctx context.Context, mime string, data []byte) error {
	if _, err := exec.LookPath("xclip"); err != nil {
		return fmt.Errorf("xclip not installed")
	}
	if mime == "" {
		mime = "image/png"
	}
	// xclip forks to serve X11 clipboard selection requests; start it cleanly so it serves Ctrl+V
	c := exec.Command("xclip", "-selection", "clipboard", "-t", mime, "-i")
	c.Env = m.baseEnv()
	c.Stdin = bytes.NewReader(data)
	c.Stdout = io.Discard
	c.Stderr = io.Discard
	if err := c.Run(); err != nil {
		return err
	}
	time.Sleep(80 * time.Millisecond)
	return m.runXdo(ctx, "key", "--clearmodifiers", "ctrl+v")
}

func mapBrowserKeyToX11(k string) string {
	switch k {
	case "Enter":
		return "Return"
	case "Backspace":
		return "BackSpace"
	case "Escape":
		return "Escape"
	case "Tab":
		return "Tab"
	case "Delete":
		return "Delete"
	case "ArrowUp":
		return "Up"
	case "ArrowDown":
		return "Down"
	case "ArrowLeft":
		return "Left"
	case "ArrowRight":
		return "Right"
	case "Home":
		return "Home"
	case "End":
		return "End"
	case "PageUp":
		return "Page_Up"
	case "PageDown":
		return "Page_Down"
	case " ":
		return "space"
	}
	return k
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// LaunchApp opens any Linux GUI app (xfce4-terminal, thunar, google-chrome, code, etc.) on the desktop.
func (m *Manager) LaunchApp(cmdLine string) error {
	if !m.Status().Running {
		return fmt.Errorf("desktop mode is not running (start daemon with --mode desktop)")
	}
	cmdLine = strings.TrimSpace(cmdLine)
	if cmdLine == "" {
		return fmt.Errorf("app command required")
	}
	c := exec.Command("/bin/sh", "-c", cmdLine)
	c.Env = m.baseEnv()
	c.Stdout = io.Discard
	c.Stderr = io.Discard
	return c.Start()
}

// HandleWebsockify bridges an authenticated browser WebSocket directly to localhost x11vnc TCP port.
func (m *Manager) HandleWebsockify(w http.ResponseWriter, r *http.Request) {
	st := m.Status()
	if !st.Running {
		http.Error(w, "desktop mode not active", http.StatusServiceUnavailable)
		return
	}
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
	for i := len(m.procs) - 1; i >= 0; i-- {
		p := m.procs[i]
		if p != nil && p.Process != nil {
			_ = p.Process.Kill()
			_, _ = p.Process.Wait()
		}
	}
	m.procs = nil
	m.running = false
}
