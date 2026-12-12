package desktop

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"karpat.cloud/karpat-computer/internal/ws"
)

// Config configures the optional Full Linux Desktop runtime (Xvfb + WM + x11vnc + built-in Go websockify).
type Config struct {
	Enabled bool
	Display string // e.g. ":99"
	Width   int    // e.g. 1920
	Height  int    // e.g. 1200
	VNCPort int    // e.g. 5900 (localhost only)
}

// Status reports the live state of the optional full desktop stack.
type Status struct {
	Enabled   bool   `json:"enabled"`
	Running   bool   `json:"running"`
	Display   string `json:"display,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	VNCPort   int    `json:"vnc_port,omitempty"`
	WM        string `json:"wm,omitempty"`
	Available bool   `json:"available"` // true when Xvfb + x11vnc binaries are installed on host
	Note      string `json:"note,omitempty"`
}

// Manager supervises an isolated Linux Xvfb + XFCE/Openbox + x11vnc desktop session and bridges
// raw RFB traffic over WebSocket (/vnc) without needing Python websockify.
type Manager struct {
	mu      sync.Mutex
	cfg     Config
	running bool
	wmName  string
	note    string
	procs   []*exec.Cmd
}

func New(cfg Config) *Manager {
	if cfg.Display == "" {
		cfg.Display = ":99"
	}
	if cfg.Width <= 0 {
		cfg.Width = 1280
	}
	if cfg.Height <= 0 {
		cfg.Height = 800
	}
	if cfg.VNCPort <= 0 {
		cfg.VNCPort = 5900
	}
	return &Manager{cfg: cfg}
}

func HasDesktopBinaries() bool {
	_, errX := exec.LookPath("Xvfb")
	_, errV := exec.LookPath("x11vnc")
	return errX == nil && errV == nil
}

// Start launches Xvfb + lightweight window manager + localhost-only x11vnc if desktop mode is enabled.
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		return nil
	}
	if !m.cfg.Enabled {
		m.note = "browser-only mode (start with --mode desktop for full X11/XFCE desktop)"
		return nil
	}
	xvfbPath, err := exec.LookPath("Xvfb")
	if err != nil {
		m.note = "Xvfb not installed — staying in lightweight browser mode"
		return fmt.Errorf("Xvfb not found: %w", err)
	}
	x11vncPath, err := exec.LookPath("x11vnc")
	if err != nil {
		m.note = "x11vnc not installed — staying in lightweight browser mode"
		return fmt.Errorf("x11vnc not found: %w", err)
	}

	screenSpec := fmt.Sprintf("%dx%dx24", m.cfg.Width, m.cfg.Height)
	xvfb := exec.Command(xvfbPath, m.cfg.Display, "-screen", "0", screenSpec, "-nolisten", "tcp", "-ac")
	xvfb.Stdout = io.Discard
	xvfb.Stderr = io.Discard
	if err := xvfb.Start(); err != nil {
		return fmt.Errorf("start Xvfb: %w", err)
	}
	m.procs = append(m.procs, xvfb)
	time.Sleep(600 * time.Millisecond)

	env := append(os.Environ(), "DISPLAY="+m.cfg.Display)

	// Start the lightest available window manager (XFCE -> Openbox -> Fluxbox)
	for _, cand := range []struct {
		bin  string
		args []string
		name string
	}{
		{"startxfce4", nil, "xfce4"},
		{"openbox", nil, "openbox"},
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
				break
			}
		}
	}

	vnc := exec.Command(
		x11vncPath,
		"-display", m.cfg.Display,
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
	if err := vnc.Start(); err != nil {
		m.stopLocked()
		return fmt.Errorf("start x11vnc: %w", err)
	}
	m.procs = append(m.procs, vnc)

	// Wait briefly for localhost VNC TCP socket
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", m.cfg.VNCPort), 200*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	m.running = true
	m.note = fmt.Sprintf("desktop live on %s (%dx%d, %s, localhost:%d)", m.cfg.Display, m.cfg.Width, m.cfg.Height, m.wmName, m.cfg.VNCPort)
	return nil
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

func (m *Manager) DisplayEnv() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return ""
	}
	return m.cfg.Display
}

// LaunchApp opens a Linux GUI app (e.g. xfce4-terminal, thunar, code) inside the isolated Xvfb display.
func (m *Manager) LaunchApp(cmdLine string) error {
	m.mu.Lock()
	running := m.running
	disp := m.cfg.Display
	m.mu.Unlock()
	if !running {
		return fmt.Errorf("desktop mode is not running (start daemon with --mode desktop)")
	}
	cmdLine = strings.TrimSpace(cmdLine)
	if cmdLine == "" {
		return fmt.Errorf("app command required")
	}
	c := exec.Command("/bin/sh", "-c", cmdLine)
	c.Env = append(os.Environ(), "DISPLAY="+disp)
	c.Stdout = io.Discard
	c.Stderr = io.Discard
	return c.Start()
}

// HandleWebsockify bridges an authenticated browser WebSocket directly to the localhost x11vnc TCP port.
// Zero Python/websockify dependencies — works natively with noVNC or any RFB canvas client.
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
	// TCP -> WebSocket (binary frames)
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
	// WebSocket -> TCP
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
