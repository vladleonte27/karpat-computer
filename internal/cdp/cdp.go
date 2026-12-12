package cdp

import (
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	DisplayEnv    string // If non-empty (Full Desktop mode), launch visible Chrome inside Xvfb display
	BlockTracking bool   // Block ad pixels & analytics trackers (Ghost notrack rule)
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
type Browser struct {
	cfg Config

	cmd     *exec.Cmd
	xvfbCmd *exec.Cmd
	cdpPort int
	conn    *ws.Conn
	nextID  atomic.Int64

	pendMu  sync.Mutex
	pending map[int64]chan rpcMsg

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

	closed atomic.Bool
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

	port, err := pickFreePort()
	if err != nil {
		return nil, err
	}

	// Prefer real headful Chrome inside an isolated Xvfb display (like a real desktop VM)
	// whenever Xvfb is installed on Linux. Real headful Chrome provides authentic window metrics,
	// WebGL, and frame pacing so human verification & interactive web apps work seamlessly.
	var ownXvfb *exec.Cmd
	displayEnv := cfg.DisplayEnv
	if displayEnv == "" {
		if xvfbBin, err := exec.LookPath("Xvfb"); err == nil {
			if disp, proc, err := startInternalXvfb(xvfbBin, cfg.Width, cfg.Height); err == nil {
				displayEnv = disp
				ownXvfb = proc
			}
		}
	}

	winW, winH := cfg.Width, cfg.Height
	if cfg.DisplayEnv != "" {
		// Leave room for the 38px bottom taskbar so desktop icons & window list stay visible.
		if winW > 24 {
			winW -= 24
		}
		if winH > 54 {
			winH -= 54
		}
	}
	args := []string{
		"--mute-audio",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--disable-blink-features=AutomationControlled",
		"--disable-features=AutomationControlled,CalculateNativeWinOcclusion",
		"--disable-client-side-phishing-detection",
		"--disable-default-apps",
		"--disable-dev-shm-usage",
		"--disable-popup-blocking",
		"--disable-sync",
		"--metrics-recording-only",
		"--password-store=basic",
		"--use-mock-keychain",
		fmt.Sprintf("--window-size=%d,%d", winW, winH),
		"--remote-debugging-address=127.0.0.1",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + cfg.ProfileDir,
		"about:blank",
	}
	if displayEnv == "" {
		args = append([]string{"--headless=new", "--disable-gpu"}, args...)
	} else {
		args = append([]string{"--ozone-platform=x11", "--window-position=12,8"}, args...)
	}
	if os.Geteuid() == 0 {
		args = append([]string{"--no-sandbox"}, args...)
	}

	cmd := exec.Command(chromeBin, args...)
	if displayEnv != "" {
		cmd.Env = append(os.Environ(), "DISPLAY="+displayEnv)
	}
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		if ownXvfb != nil && ownXvfb.Process != nil {
			_ = ownXvfb.Process.Kill()
		}
		return nil, fmt.Errorf("failed to start chrome (%s): %w", chromeBin, err)
	}

	wsURL, err := waitForPageTarget(port, 15*time.Second)
	if err != nil {
		_ = cmd.Process.Kill()
		if ownXvfb != nil && ownXvfb.Process != nil {
			_ = ownXvfb.Process.Kill()
		}
		return nil, err
	}

	conn, err := ws.Dial(wsURL, 10*time.Second)
	if err != nil {
		_ = cmd.Process.Kill()
		if ownXvfb != nil && ownXvfb.Process != nil {
			_ = ownXvfb.Process.Kill()
		}
		return nil, fmt.Errorf("cdp ws dial: %w", err)
	}

	b := &Browser{
		cfg:       cfg,
		cmd:       cmd,
		xvfbCmd:   ownXvfb,
		cdpPort:   port,
		conn:      conn,
		pending:   make(map[int64]chan rpcMsg),
		refs:      make(map[string]snap.RefEntry),
		frameCond: make(chan struct{}),
	}
	go b.readLoop()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, domain := range []string{"Page.enable", "DOM.enable", "Runtime.enable", "Accessibility.enable", "Network.enable"} {
		if _, err := b.Call(ctx, domain, nil); err != nil {
			b.Close()
			return nil, fmt.Errorf("%s failed: %w", domain, err)
		}
	}
	if cfg.DisplayEnv == "" {
		_, _ = b.Call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width":             cfg.Width,
			"height":            cfg.Height,
			"deviceScaleFactor": 1,
			"mobile":            false,
		})
	}
	if cfg.BlockTracking {
		b.EnableTrackingBlock(ctx)
	}
	// Capture an initial blank frame so the viewer always has something immediately.
	_, _ = b.CaptureFrame(ctx, 65)
	return b, nil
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

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func waitForPageTarget(port int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	listURL := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	for time.Now().Before(deadline) {
		resp, err := client.Get(listURL)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var targets []struct {
				Type                 string `json:"type"`
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			if json.Unmarshal(body, &targets) == nil {
				for _, t := range targets {
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						return t.WebSocketDebuggerURL, nil
					}
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return "", errors.New("timed out waiting for Chromium CDP target")
}

func (b *Browser) readLoop() {
	for {
		raw, err := b.conn.ReadMessage()
		if err != nil {
			b.pendMu.Lock()
			for id, ch := range b.pending {
				close(ch)
				delete(b.pending, id)
			}
			b.pendMu.Unlock()
			return
		}
		var msg rpcMsg
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			b.pendMu.Lock()
			ch := b.pending[msg.ID]
			delete(b.pending, msg.ID)
			b.pendMu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}
		if msg.Method == "Page.screencastFrame" {
			var ev struct {
				Data      string `json:"data"`
				SessionID int    `json:"sessionId"`
			}
			if json.Unmarshal(msg.Params, &ev) == nil && ev.Data != "" {
				if jpegBytes, err := base64.StdEncoding.DecodeString(ev.Data); err == nil {
					b.publishFrame(jpegBytes)
				}
				go func(sid int) {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_, _ = b.Call(ctx, "Page.screencastFrameAck", map[string]any{"sessionId": sid})
				}(ev.SessionID)
			}
		}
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

// Call executes a synchronous CDP method with timeout context.
func (b *Browser) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if b.closed.Load() {
		return nil, errors.New("browser is closed")
	}
	id := b.nextID.Add(1)
	ch := make(chan rpcMsg, 1)
	b.pendMu.Lock()
	b.pending[id] = ch
	b.pendMu.Unlock()

	payload, err := json.Marshal(rpcReq{ID: id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	if err := b.conn.WriteText(payload); err != nil {
		b.pendMu.Lock()
		delete(b.pending, id)
		b.pendMu.Unlock()
		return nil, err
	}

	select {
	case msg, ok := <-ch:
		if !ok {
			return nil, errors.New("cdp connection closed")
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("cdp %s error %d: %s", method, msg.Error.Code, msg.Error.Message)
		}
		return msg.Result, nil
	case <-ctx.Done():
		b.pendMu.Lock()
		delete(b.pending, id)
		b.pendMu.Unlock()
		return nil, ctx.Err()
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
		_, _ = b.Call(ctx, "Page.startScreencast", map[string]any{
			"format":        "jpeg",
			"quality":       68,
			"maxWidth":      b.cfg.Width,
			"maxHeight":     b.cfg.Height,
			"everyNthFrame": 1,
		})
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

// Open navigates to targetURL, waits for settle, invalidates stale refs, and checks stop classes.
func (b *Browser) Open(ctx context.Context, targetURL string) (ActionOutcome, error) {
	if !strings.Contains(targetURL, "://") && !strings.HasPrefix(targetURL, "about:") {
		targetURL = "https://" + targetURL
	}
	if _, err := b.Call(ctx, "Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return ActionOutcome{}, err
	}
	b.waitSettle(ctx, 10*time.Second)
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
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
func (b *Browser) Snapshot(ctx context.Context, interactive bool, maxLines int) (snap.Result, string, string, error) {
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
	res := snap.Build(payload.Nodes, interactive, maxLines)
	u, t := b.PageInfo(ctx)
	if res.StopClass == "" {
		res.StopClass, res.StopReason = snap.DetectStopClass(u, t, res.Lines)
	}

	b.stateMu.Lock()
	b.refs = res.Refs
	b.refGen++
	b.lastLines = res.Lines
	b.stateMu.Unlock()

	return res, u, t, nil
}

func (b *Browser) resolveRefBox(ctx context.Context, ref string) (snap.RefEntry, Box, error) {
	b.stateMu.Lock()
	entry, ok := b.refs[ref]
	b.stateMu.Unlock()
	if !ok {
		return snap.RefEntry{}, Box{}, fmt.Errorf("unknown or stale ref %q — run `snapshot -i` to refresh refs", ref)
	}

	// Scroll element into view first so off-screen elements become clickable cleanly.
	_, _ = b.Call(ctx, "DOM.scrollIntoViewIfNeeded", map[string]any{
		"backendNodeId": entry.BackendDOMNodeID,
	})

	raw, err := b.Call(ctx, "DOM.getBoxModel", map[string]any{
		"backendNodeId": entry.BackendDOMNodeID,
	})
	if err != nil {
		return entry, Box{}, fmt.Errorf("element %s (%s %q) is no longer attached or visible — run `snapshot -i`", ref, entry.Role, entry.Name)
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
	b.ShowPointer(ctx, cx, cy)
	_ = b.DispatchMouse(ctx, "mouseMoved", cx, cy, "none", 0, 0, 0)
	_ = b.DispatchMouse(ctx, "mousePressed", cx, cy, button, clickCount, 0, 0)
	_ = b.DispatchMouse(ctx, "mouseReleased", cx, cy, button, clickCount, 0, 0)

	b.waitSettle(ctx, 4*time.Second)
	_, _ = b.CaptureFrame(ctx, 68)
	afterURL, afterTitle := b.PageInfo(ctx)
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
		Box:        &box,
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
		_ = b.DispatchKey(ctx, "keyDown", "Enter", "\r", 0)
		_ = b.DispatchKey(ctx, "keyUp", "Enter", "", 0)
		b.waitSettle(ctx, 4*time.Second)
	}
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	stopClass, stopReason := snap.DetectStopClass(u, t, nil)
	return ActionOutcome{
		Summary:    fmt.Sprintf("filled %s (%s %q) with %d chars", target, entry.Role, entry.Name, len(text)),
		Changed:    true,
		URL:        u,
		Title:      t,
		Box:        &box,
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

// ReadText extracts clean visible body text (capped for token efficiency).
func (b *Browser) ReadText(ctx context.Context, maxChars int) (string, string, string) {
	if maxChars <= 0 {
		maxChars = 4000
	}
	txt := b.evalString(ctx, fmt.Sprintf("(document.body ? document.body.innerText : '').replace(/\\n{3,}/g, '\\n\\n').slice(0, %d)", maxChars))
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
	if b.cmd != nil && b.cmd.Process != nil {
		return b.cmd.Process.Pid
	}
	return 0
}

// Close shuts down the CDP connection and Chromium process cleanly.
func (b *Browser) Close() {
	if b.closed.Swap(true) {
		return
	}
	if b.conn != nil {
		_ = b.conn.Close()
	}
	if b.cmd != nil && b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
		_, _ = b.cmd.Process.Wait()
	}
	if b.xvfbCmd != nil && b.xvfbCmd.Process != nil {
		_ = b.xvfbCmd.Process.Kill()
		_, _ = b.xvfbCmd.Process.Wait()
	}
	if strings.HasPrefix(filepath.Base(b.cfg.ProfileDir), "karpat-computer-profile-") {
		_ = os.RemoveAll(b.cfg.ProfileDir)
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
