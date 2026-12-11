package daemon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"karpat.cloud/karpat-computer/internal/cdp"
	"karpat.cloud/karpat-computer/internal/hold"
)

//go:embed viewer.html
var viewerHTML []byte

// ActionLogEntry records one timestamped event in the live viewer & replay audit log.
type ActionLogEntry struct {
	Timestamp  float64  `json:"t"`
	Cmd        string   `json:"cmd"`
	Text       string   `json:"text"`
	Box        *cdp.Box `json:"box,omitempty"`
	StopClass  string   `json:"stop_class,omitempty"`
	StopReason string   `json:"stop_reason,omitempty"`
}

// Config configures the HTTP daemon + embedded viewer + MCP server.
type Config struct {
	ListenAddr   string
	Token        string
	AllowExec    bool
	HoldWait     time.Duration
	SessionName  string
	Browser      *cdp.Browser
}

// Server exposes Ghost's /cmd contract, /mcp JSON-RPC 2.0, and the interactive /view UI.
type Server struct {
	cfg     Config
	browser *cdp.Browser
	hold    *hold.State

	cmdMu sync.Mutex // serializes agent browser mutations; control/input endpoints never block on this

	logMu       sync.RWMutex
	actions     []ActionLogEntry
	lastStopCls string
	lastStopRsn string
	lastURL     string
	lastTitle   string

	sseMu      sync.Mutex
	sseClients map[chan ActionLogEntry]struct{}
}

func New(cfg Config) (*Server, error) {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:7700"
	}
	if cfg.Token == "" {
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		cfg.Token = hex.EncodeToString(b)
	}
	if cfg.HoldWait <= 0 {
		cfg.HoldWait = 60 * time.Second
	}
	if cfg.SessionName == "" {
		cfg.SessionName = "default"
	}
	return &Server{
		cfg:        cfg,
		browser:    cfg.Browser,
		hold:       hold.New(),
		sseClients: make(map[chan ActionLogEntry]struct{}),
	}, nil
}

func (s *Server) Token() string { return s.cfg.Token }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/auth", s.handleAuth)
	mux.HandleFunc("/view", s.requireAuth(s.handleView))
	mux.HandleFunc("/stream", s.requireAuth(s.handleStream))
	mux.HandleFunc("/frame.jpg", s.requireAuth(s.handleFrame))
	mux.HandleFunc("/log", s.requireAuth(s.handleLog))
	mux.HandleFunc("/events", s.requireAuth(s.handleEvents))
	mux.HandleFunc("/cmd", s.requireAuth(s.handleCmd))
	mux.HandleFunc("/input", s.requireAuth(s.handleInput))
	mux.HandleFunc("/mcp", s.requireAuth(s.handleMCP))
	return mux
}

func (s *Server) checkToken(candidate string) bool {
	if candidate == "" || len(candidate) != len(s.cfg.Token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.cfg.Token)) == 1
}

func (s *Server) extractToken(r *http.Request) string {
	if h := strings.TrimSpace(r.Header.Get("X-Karpat-Token")); h != "" {
		return h
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if c, err := r.Cookie("kc_viewer_session"); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !s.checkToken(s.extractToken(r)) {
			// Allow one-step browser handoff via /view?t=<token> -> sets HttpOnly cookie and strips token from URL!
			if r.URL.Path == "/view" {
				if q := r.URL.Query().Get("t"); s.checkToken(q) {
					s.setSessionCookie(w, r, q)
					http.Redirect(w, r, "/view", http.StatusFound)
					return
				}
			}
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, tok string) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     "kc_viewer_session",
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   60 * 60 * 12,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": s.cfg.SessionName,
		"rss_mb":  currentRSSMB(),
	})
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	if !s.checkToken(req.Token) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "invalid token"})
		return
	}
	s.setSessionCookie(w, r, req.Token)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "redirect": "/view"})
}

func (s *Server) handleView(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(viewerHTML)
}

func (s *Server) handleFrame(w http.ResponseWriter, r *http.Request) {
	if s.browser == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "browser unavailable"})
		return
	}
	jpeg, _, _ := s.browser.LatestFrame()
	if len(jpeg) == 0 {
		var err error
		jpeg, err = s.browser.CaptureFrame(r.Context(), 70)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(jpeg)
}

// handleStream serves adaptive MJPEG only while viewers are connected (0% CPU when idle).
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if s.browser == nil {
		http.Error(w, "browser unavailable", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	s.browser.ViewerAttach()
	defer s.browser.ViewerDetach()

	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=kcframe")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Connection", "keep-alive")

	var lastVer uint64
	ctx := r.Context()
	keepalive := time.NewTicker(4 * time.Second)
	defer keepalive.Stop()

	for {
		jpeg, ver, ch := s.browser.LatestFrame()
		if len(jpeg) > 0 && ver != lastVer {
			lastVer = ver
			if _, err := fmt.Fprintf(w, "--kcframe\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(jpeg)); err != nil {
				return
			}
			if _, err := w.Write(jpeg); err != nil {
				return
			}
			if _, err := w.Write([]byte("\r\n")); err != nil {
				return
			}
			flusher.Flush()
		}

		select {
		case <-ctx.Done():
			return
		case <-ch:
		case <-keepalive.C:
			// Refresh a single keepalive frame if stream was quiet so browser stays connected.
			if len(jpeg) > 0 {
				if _, err := fmt.Fprintf(w, "--kcframe\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(jpeg)); err != nil {
					return
				}
				if _, err := w.Write(jpeg); err != nil {
					return
				}
				if _, err := w.Write([]byte("\r\n")); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handleLog(w http.ResponseWriter, _ *http.Request) {
	held, who, _ := s.hold.Snapshot()
	vw, vh := 1280, 800
	viewers := 0
	if s.browser != nil {
		vw, vh = s.browser.Viewport()
		viewers = s.browser.ViewerCount()
	}
	s.logMu.RLock()
	actions := append([]ActionLogEntry(nil), s.actions...)
	stopCls, stopRsn := s.lastStopCls, s.lastStopRsn
	u, t := s.lastURL, s.lastTitle
	s.logMu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"session":     s.cfg.SessionName,
		"held":        held,
		"held_by":     who,
		"url":         u,
		"title":       t,
		"vw":          vw,
		"vh":          vh,
		"viewers":     viewers,
		"rss_mb":      currentRSSMB(),
		"stop_class":  stopCls,
		"stop_reason": stopRsn,
		"actions":     actions,
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")

	ch := make(chan ActionLogEntry, 32)
	s.sseMu.Lock()
	s.sseClients[ch] = struct{}{}
	s.sseMu.Unlock()
	defer func() {
		s.sseMu.Lock()
		delete(s.sseClients, ch)
		s.sseMu.Unlock()
	}()

	_, _ = fmt.Fprintf(w, ": connected\n\n")
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case entry := <-ch:
			raw, _ := json.Marshal(entry)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			flusher.Flush()
		}
	}
}

func (s *Server) recordAction(cmd, text string, box *cdp.Box, url, title, stopCls, stopRsn string) {
	entry := ActionLogEntry{
		Timestamp:  float64(time.Now().UnixMilli()) / 1000.0,
		Cmd:        cmd,
		Text:       text,
		Box:        box,
		StopClass:  stopCls,
		StopReason: stopRsn,
	}
	s.logMu.Lock()
	s.actions = append(s.actions, entry)
	if len(s.actions) > 120 {
		s.actions = s.actions[len(s.actions)-120:]
	}
	if url != "" {
		s.lastURL = url
	}
	if title != "" {
		s.lastTitle = title
	}
	s.lastStopCls = stopCls
	s.lastStopRsn = stopRsn
	s.logMu.Unlock()

	s.sseMu.Lock()
	for ch := range s.sseClients {
		select {
		case ch <- entry:
		default:
		}
	}
	s.sseMu.Unlock()
}

// CmdRequest is Ghost's universal JSON command envelope.
type CmdRequest struct {
	Cmd  string         `json:"cmd"`
	Args []string       `json:"args,omitempty"`
	Opts map[string]any `json:"opts,omitempty"`
}

// CmdResponse is Ghost's structured command response.
type CmdResponse struct {
	OK   bool           `json:"ok"`
	Out  string         `json:"out"`
	Data map[string]any `json:"data,omitempty"`
}

func (s *Server) handleCmd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, CmdResponse{OK: false, Out: "method not allowed"})
		return
	}
	var req CmdRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, CmdResponse{OK: false, Out: "invalid JSON"})
		return
	}
	resp := s.ExecuteCmd(r.Context(), req)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

// ExecuteCmd runs one Ghost verb with Take Over / Hand Back hold enforcement.
func (s *Server) ExecuteCmd(ctx context.Context, req CmdRequest) CmdResponse {
	cmd := strings.ToLower(strings.TrimSpace(req.Cmd))
	args := req.Args
	opts := req.Opts
	if opts == nil {
		opts = map[string]any{}
	}

	// Control commands never wait on agent lock or human hold (exact Ghost hold.py rule).
	switch cmd {
	case "ping":
		return CmdResponse{OK: true, Out: "pong", Data: map[string]any{"session": s.cfg.SessionName}}
	case "status":
		held, who, since := s.hold.Snapshot()
		s.logMu.RLock()
		u, t, sc := s.lastURL, s.lastTitle, s.lastStopCls
		s.logMu.RUnlock()
		return CmdResponse{
			OK:  true,
			Out: fmt.Sprintf("session=%s held=%v url=%s rss_mb=%d", s.cfg.SessionName, held, u, currentRSSMB()),
			Data: map[string]any{
				"session":    s.cfg.SessionName,
				"held":       held,
				"held_by":    who,
				"held_since": since,
				"url":        u,
				"title":      t,
				"stop_class": sc,
				"rss_mb":     currentRSSMB(),
			},
		}
	case "takeover":
		who := "human"
		if len(args) > 0 && args[0] != "" {
			who = args[0]
		}
		already := s.hold.TakeOver(who)
		msg := fmt.Sprintf("%s took control — agent paused", who)
		if already {
			msg = fmt.Sprintf("%s already has control", who)
		}
		s.recordAction("takeover", msg, nil, "", "", "", "")
		return CmdResponse{OK: true, Out: msg, Data: map[string]any{"held": true, "held_by": who}}
	case "handback":
		wasHeld, dur := s.hold.HandBack()
		if s.browser != nil {
			s.browser.InvalidateRefs()
		}
		msg := "handed control back to agent (refs invalidated)"
		if !wasHeld {
			msg = "agent already had control"
		}
		s.recordAction("handback", fmt.Sprintf("%s (held %.1fs)", msg, dur.Seconds()), nil, "", "", "", "")
		return CmdResponse{OK: true, Out: msg, Data: map[string]any{"held": false, "held_seconds": dur.Seconds()}}
	case "steer":
		note := strings.TrimSpace(strings.Join(args, " "))
		if note == "" {
			return CmdResponse{OK: false, Out: "error: steer requires a note"}
		}
		s.hold.AddSteer(note)
		s.recordAction("steer", "human steer: "+note, nil, "", "", "", "")
		return CmdResponse{OK: true, Out: "steer note queued for agent", Data: map[string]any{"note": note}}
	}

	// Wait outside cmdMu if human currently holds control (never fight the human!).
	waitDur := s.cfg.HoldWait
	if v, ok := opts["hold_wait"]; ok {
		switch x := v.(type) {
		case float64:
			if x >= 0 && x <= 300 {
				waitDur = time.Duration(x * float64(time.Second))
			}
		case int:
			if x >= 0 && x <= 300 {
				waitDur = time.Duration(x) * time.Second
			}
		}
	}

	waited, stillHeld, heldBy := s.hold.WaitIfHeld(ctx, waitDur)
	if stillHeld {
		return CmdResponse{
			OK: false,
			Out: fmt.Sprintf("error: %s has control of the computer; waited %.0fs and did nothing. Retry after handback.", heldBy, waited.Seconds()),
			Data: map[string]any{
				"human_has_control": true,
				"held_by":           heldBy,
				"waited_seconds":    waited.Seconds(),
			},
		}
	}

	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	// Re-check right after acquiring lock in case human clicked Take Over while queued.
	if held, who, _ := s.hold.Snapshot(); held {
		return CmdResponse{
			OK:   false,
			Out:  fmt.Sprintf("error: %s took control; command skipped.", who),
			Data: map[string]any{"human_has_control": true, "held_by": who},
		}
	}

	resp := s.dispatchLocked(ctx, cmd, args, opts)
	if waited > 250*time.Millisecond && resp.OK {
		resp.Out = fmt.Sprintf("(waited %.0fs: human had control, then handed back; re-snapshot before reusing old refs)\n%s", waited.Seconds(), resp.Out)
	}
	if notes := s.hold.DrainSteer(); len(notes) > 0 {
		if resp.Data == nil {
			resp.Data = map[string]any{}
		}
		resp.Data["steer_notes"] = notes
		resp.Out += "\n[human steer note]: " + strings.Join(notes, " | ")
	}
	return resp
}

func (s *Server) dispatchLocked(ctx context.Context, cmd string, args []string, opts map[string]any) CmdResponse {
	if cmd == "exec" {
		return s.runShellExec(ctx, args)
	}
	if s.browser == nil {
		return CmdResponse{OK: false, Out: "error: browser backend not initialized"}
	}

	switch cmd {
	case "open":
		if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
			return CmdResponse{OK: false, Out: "error: open requires a URL"}
		}
		out, err := s.browser.Open(ctx, args[0])
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		s.recordAction("open", out.Summary, nil, out.URL, out.Title, out.StopClass, out.StopReason)
		return outcomeToResp(out)

	case "snapshot":
		interactive := true
		if v, ok := opts["interactive"].(bool); ok {
			interactive = v
		}
		for _, a := range args {
			if a == "--full" || a == "-f" {
				interactive = false
			}
			if a == "-i" || a == "--interactive" {
				interactive = true
			}
		}
		maxLines := 150
		if !interactive {
			maxLines = 300
		}
		res, u, t, err := s.browser.Snapshot(ctx, interactive, maxLines)
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "URL: %s\nTitle: %s\n", u, t)
		if res.StopClass != "" {
			fmt.Fprintf(&sb, "STOP [%s]: %s\n", res.StopClass, res.StopReason)
		}
		if len(res.Lines) == 0 {
			sb.WriteString("(no interactive controls found)\n")
		} else {
			sb.WriteString(strings.Join(res.Lines, "\n"))
			if res.Truncated > 0 {
				fmt.Fprintf(&sb, "\n... (+%d more lines truncated)", res.Truncated)
			}
		}
		s.recordAction("snapshot", fmt.Sprintf("snapshot (%d controls) on %s", len(res.Refs), u), nil, u, t, res.StopClass, res.StopReason)
		return CmdResponse{
			OK:  true,
			Out: sb.String(),
			Data: map[string]any{
				"url":         u,
				"title":       t,
				"ref_count":   len(res.Refs),
				"truncated":   res.Truncated,
				"stop_class":  res.StopClass,
				"stop_reason": res.StopReason,
			},
		}

	case "click", "dblclick", "rclick":
		if len(args) == 0 {
			return CmdResponse{OK: false, Out: fmt.Sprintf("error: %s requires a ref (e.g. e4)", cmd)}
		}
		button := "left"
		clicks := 1
		if cmd == "dblclick" {
			clicks = 2
		} else if cmd == "rclick" {
			button = "right"
		}
		out, err := s.browser.ClickRef(ctx, args[0], button, clicks)
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		s.recordAction(cmd, out.Summary, out.Box, out.URL, out.Title, out.StopClass, out.StopReason)
		return outcomeToResp(out)

	case "fill":
		if len(args) < 2 {
			return CmdResponse{OK: false, Out: "error: fill requires <ref> <text>"}
		}
		enter, _ := opts["enter"].(bool)
		out, err := s.browser.FillRef(ctx, args[0], args[1], enter)
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		s.recordAction("fill", out.Summary, out.Box, out.URL, out.Title, out.StopClass, out.StopReason)
		return outcomeToResp(out)

	case "type":
		if len(args) == 0 {
			return CmdResponse{OK: false, Out: "error: type requires text"}
		}
		out, err := s.browser.TypeText(ctx, strings.Join(args, " "))
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		s.recordAction("type", out.Summary, nil, out.URL, out.Title, "", "")
		return outcomeToResp(out)

	case "press":
		if len(args) == 0 {
			return CmdResponse{OK: false, Out: "error: press requires key (e.g. Enter, Escape, Control+a)"}
		}
		out, err := s.browser.PressKey(ctx, args[0])
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		s.recordAction("press", out.Summary, nil, out.URL, out.Title, "", "")
		return outcomeToResp(out)

	case "scroll":
		dir := "down"
		if len(args) > 0 && args[0] != "" {
			dir = args[0]
		}
		px := 520
		if len(args) > 1 {
			px = cdp.ParseInt(args[1], 520)
		}
		out, err := s.browser.Scroll(ctx, dir, px)
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		s.recordAction("scroll", out.Summary, nil, out.URL, out.Title, "", "")
		return outcomeToResp(out)

	case "read":
		maxChars := 4000
		if len(args) > 0 {
			maxChars = cdp.ParseInt(args[0], 4000)
		}
		txt, u, t := s.browser.ReadText(ctx, maxChars)
		s.recordAction("read", fmt.Sprintf("read %d chars from %s", len(txt), u), nil, u, t, "", "")
		return CmdResponse{
			OK:   true,
			Out:  txt,
			Data: map[string]any{"url": u, "title": t, "chars": len(txt)},
		}

	case "wait":
		needle := strings.TrimSpace(strings.Join(args, " "))
		if needle == "" {
			return CmdResponse{OK: false, Out: "error: wait requires text to wait for"}
		}
		found, u, t := s.browser.WaitText(ctx, needle, 10*time.Second)
		if !found {
			return CmdResponse{OK: false, Out: fmt.Sprintf("timeout waiting for %q on %s", needle, u), Data: map[string]any{"url": u, "found": false}}
		}
		s.recordAction("wait", fmt.Sprintf("matched %q on %s", needle, u), nil, u, t, "", "")
		return CmdResponse{OK: true, Out: fmt.Sprintf("matched %q on %s", needle, u), Data: map[string]any{"url": u, "found": true}}

	case "back":
		out, err := s.browser.Back(ctx)
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		s.recordAction("back", out.Summary, nil, out.URL, out.Title, "", "")
		return outcomeToResp(out)

	case "reload":
		out, err := s.browser.Reload(ctx)
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		s.recordAction("reload", out.Summary, nil, out.URL, out.Title, "", "")
		return outcomeToResp(out)

	case "shot":
		jpeg, err := s.browser.CaptureFrame(ctx, 80)
		if err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		u, t := s.browser.PageInfo(ctx)
		s.recordAction("shot", fmt.Sprintf("screenshot (%d KB) on %s", len(jpeg)/1024, u), nil, u, t, "", "")
		return CmdResponse{
			OK:  true,
			Out: fmt.Sprintf("captured JPEG screenshot (%d bytes) of %s", len(jpeg), u),
			Data: map[string]any{
				"mime":       "image/jpeg",
				"bytes":      len(jpeg),
				"image_b64":  base64.StdEncoding.EncodeToString(jpeg),
				"url":        u,
				"title":      t,
			},
		}

	case "get":
		u, t := s.browser.PageInfo(ctx)
		what := "url"
		if len(args) > 0 {
			what = strings.ToLower(args[0])
		}
		if what == "title" {
			return CmdResponse{OK: true, Out: t, Data: map[string]any{"title": t, "url": u}}
		}
		return CmdResponse{OK: true, Out: u, Data: map[string]any{"url": u, "title": t}}

	default:
		return CmdResponse{OK: false, Out: fmt.Sprintf("error: unknown command %q", cmd)}
	}
}

func outcomeToResp(out cdp.ActionOutcome) CmdResponse {
	msg := out.Summary
	if out.StopClass != "" {
		msg += fmt.Sprintf("\nSTOP [%s]: %s", out.StopClass, out.StopReason)
	}
	return CmdResponse{
		OK:  true,
		Out: msg,
		Data: map[string]any{
			"changed":     out.Changed,
			"url":         out.URL,
			"title":       out.Title,
			"stop_class":  out.StopClass,
			"stop_reason": out.StopReason,
		},
	}
}

func (s *Server) runShellExec(ctx context.Context, args []string) CmdResponse {
	if !s.cfg.AllowExec {
		return CmdResponse{OK: false, Out: "error: shell exec disabled (start daemon with --allow-exec to enable)"}
	}
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return CmdResponse{OK: false, Out: "error: exec requires a command string"}
	}
	execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := exec.CommandContext(execCtx, "/bin/sh", "-c", strings.Join(args, " "))
	out, err := c.CombinedOutput()
	text := string(out)
	if len(text) > 16000 {
		text = text[:16000] + "\n... (truncated)"
	}
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	s.recordAction("exec", fmt.Sprintf("exec (exit=%d): %s", exitCode, strings.Join(args, " ")), nil, "", "", "", "")
	return CmdResponse{
		OK:   err == nil,
		Out:  text,
		Data: map[string]any{"exit_code": exitCode},
	}
}

// handleInput handles live human mouse/keyboard/navigation events from the /view UI.
func (s *Server) handleInput(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	if s.browser == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "browser unavailable"})
		return
	}
	var ev struct {
		Kind       string  `json:"kind"`
		X          float64 `json:"x"`
		Y          float64 `json:"y"`
		Button     string  `json:"button"`
		ClickCount int     `json:"clickCount"`
		DeltaX     float64 `json:"deltaX"`
		DeltaY     float64 `json:"deltaY"`
		Key        string  `json:"key"`
		Text       string  `json:"text"`
		Modifiers  int     `json:"modifiers"`
		URL        string  `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&ev); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	// Navigation/refresh buttons work anytime; interactive mouse/key require Take Over!
	if ev.Kind == "click" || ev.Kind == "wheel" || ev.Kind == "type" || ev.Kind == "key" {
		if held, _, _ := s.hold.Snapshot(); !held {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "click Take Over first to send input"})
			return
		}
	}

	switch ev.Kind {
	case "click":
		if ev.Button == "" {
			ev.Button = "left"
		}
		if ev.ClickCount <= 0 {
			ev.ClickCount = 1
		}
		_ = s.browser.DispatchMouse(ctx, "mouseMoved", ev.X, ev.Y, "none", 0, 0, 0)
		_ = s.browser.DispatchMouse(ctx, "mousePressed", ev.X, ev.Y, ev.Button, ev.ClickCount, 0, 0)
		_ = s.browser.DispatchMouse(ctx, "mouseReleased", ev.X, ev.Y, ev.Button, ev.ClickCount, 0, 0)
		_, _ = s.browser.CaptureFrame(ctx, 68)
	case "wheel":
		_ = s.browser.DispatchMouse(ctx, "mouseWheel", ev.X, ev.Y, "none", 0, ev.DeltaX, ev.DeltaY)
		_, _ = s.browser.CaptureFrame(ctx, 68)
	case "type":
		_, _ = s.browser.TypeText(ctx, ev.Text)
	case "key":
		txt := ""
		if ev.Key == "Enter" {
			txt = "\r"
		}
		_ = s.browser.DispatchKey(ctx, "keyDown", ev.Key, txt, ev.Modifiers)
		_ = s.browser.DispatchKey(ctx, "keyUp", ev.Key, "", ev.Modifiers)
		_, _ = s.browser.CaptureFrame(ctx, 68)
	case "navigate":
		out, err := s.browser.Open(ctx, ev.URL)
		if err == nil {
			s.recordAction("human.open", "human navigated to "+out.URL, nil, out.URL, out.Title, out.StopClass, out.StopReason)
		}
	case "back":
		out, err := s.browser.Back(ctx)
		if err == nil {
			s.recordAction("human.back", "human "+out.Summary, nil, out.URL, out.Title, "", "")
		}
	case "reload":
		out, err := s.browser.Reload(ctx)
		if err == nil {
			s.recordAction("human.reload", "human "+out.Summary, nil, out.URL, out.Title, "", "")
		}
	case "refresh_frame":
		_, _ = s.browser.CaptureFrame(ctx, 72)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown input kind"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func currentRSSMB() int {
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile("/proc/self/statm"); err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) >= 2 {
				if pages, err := strconv.Atoi(fields[1]); err == nil {
					return (pages * os.Getpagesize()) / (1024 * 1024)
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int(ms.Sys / (1024 * 1024))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
