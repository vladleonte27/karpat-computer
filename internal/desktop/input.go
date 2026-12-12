package desktop

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// OS-level input through xdotool. One long-lived `xdotool -` reads commands from
// a pipe, so a pointer move or key press costs a pipe write instead of a fork and
// an X connection (~0.05 ms vs ~5-10 ms). Anything that cannot go through the
// pipe safely (free text, odd key names) runs as its own xdotool process.

// xdoPipe is a persistent `xdotool -` script reader.
type xdoPipe struct {
	mu     sync.Mutex
	env    []string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string
	exited chan struct{}

	probed   bool // the pipe was checked to run commands line by line
	noSync   bool // xdotool buffers its output: no getmouselocation barrier
	disabled bool // the pipe does not work here: always exec
	closed   bool
	fails    int
}

const (
	xdoSyncTimeout = 400 * time.Millisecond
	xdoMaxFails    = 3
)

func newXdoPipe(env []string) *xdoPipe {
	return &xdoPipe{env: append([]string(nil), env...)}
}

func (p *xdoPipe) aliveLocked() bool {
	if p.cmd == nil {
		return false
	}
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func (p *xdoPipe) startLocked() error {
	bin, err := exec.LookPath("xdotool")
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, "-")
	cmd.Env = p.env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	lines := make(chan string, 64)
	exited := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			default: // nobody is waiting for it
			}
		}
		_ = cmd.Wait()
		close(exited)
	}()
	p.cmd, p.stdin, p.lines, p.exited = cmd, stdin, lines, exited
	if !p.probed {
		p.probed = true
		p.probeLocked()
	}
	return nil
}

func (p *xdoPipe) killLocked() {
	if p.cmd == nil {
		return
	}
	_ = p.stdin.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.exited:
	case <-time.After(time.Second):
	}
	p.cmd = nil
}

// probeLocked checks once that this xdotool runs piped commands as they arrive
// (some builds read the whole script first) and flushes their output (else the
// getmouselocation barrier cannot work). It nudges the pointer by one pixel.
func (p *xdoPipe) probeLocked() {
	x, y, ok := xdoPointer(p.env)
	if !ok {
		return // no exec either; leave the pipe on
	}
	nx := x + 1
	if x > 0 {
		nx = x - 1
	}
	if _, err := fmt.Fprintf(p.stdin, "mousemove %d %d\ngetmouselocation\n", nx, y); err != nil {
		return
	}
	select {
	case <-p.lines:
	case <-time.After(300 * time.Millisecond):
		p.noSync = true
		deadline := time.Now().Add(400 * time.Millisecond)
		moved := false
		for time.Now().Before(deadline) {
			if cx, _, ok := xdoPointer(p.env); ok && cx == nx {
				moved = true
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !moved {
			p.disabled = true
			p.killLocked()
			return
		}
	}
	_, _ = fmt.Fprintf(p.stdin, "mousemove %d %d\n", x, y)
}

// xdoPointer reads the pointer position with a one-shot xdotool.
func xdoPointer(env []string) (int, int, bool) {
	c := exec.Command("xdotool", "getmouselocation", "--shell")
	c.Env = env
	out, err := c.Output()
	if err != nil {
		return 0, 0, false
	}
	var x, y int
	gotX, gotY := false, false
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "X="); ok {
			x, err = strconv.Atoi(strings.TrimSpace(v))
			gotX = err == nil
		} else if v, ok := strings.CutPrefix(line, "Y="); ok {
			y, err = strconv.Atoi(strings.TrimSpace(v))
			gotY = err == nil
		}
	}
	return x, y, gotX && gotY
}

// send writes one command line. With wait, it returns once xdotool has run it
// (barrier: getmouselocation echoes after the command). sent=false means the
// pipe is unavailable and the caller should exec instead; sent=true with an
// error never falls back, so an action is never applied twice.
func (p *xdoPipe) send(ctx context.Context, line string, wait bool) (sent bool, err error) {
	if p == nil {
		return false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		if p.closed || p.disabled {
			return false, nil
		}
		if !p.aliveLocked() {
			if err := p.startLocked(); err != nil {
				p.fails++
				if p.fails >= xdoMaxFails {
					p.disabled = true
				}
				return false, nil
			}
			if p.disabled {
				return false, nil
			}
		}
	drain:
		for {
			select {
			case <-p.lines:
			default:
				break drain
			}
		}
		var payload string
		if line != "" {
			payload = line + "\n"
		}
		barrier := wait && !p.noSync
		if barrier {
			payload += "getmouselocation\n"
		}
		if payload == "" {
			return true, nil
		}
		if _, err := io.WriteString(p.stdin, payload); err != nil {
			p.killLocked()
			p.fails++
			if p.fails >= xdoMaxFails {
				p.disabled = true
			}
			continue
		}
		if !barrier {
			return true, nil
		}
		select {
		case <-p.lines:
			return true, nil
		case <-p.exited:
			return true, errors.New("xdotool exited")
		case <-ctx.Done():
			return true, ctx.Err()
		case <-time.After(xdoSyncTimeout):
			return true, nil // slow X server: the command is queued, carry on
		}
	}
	return false, nil
}

func (p *xdoPipe) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.killLocked()
}

// --- Manager input API (all of it serialised by inputMu) ---

func (m *Manager) inputTarget() (*xdoPipe, []string, int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return nil, nil, 0, 0, errors.New("desktop not running")
	}
	return m.xdo, m.baseEnvLocked(), m.cfg.Width, m.cfg.Height, nil
}

// warmInput starts the xdotool pipe (and its one-time probe) before the first
// real input arrives.
func (m *Manager) warmInput() {
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	x, _, _, _, err := m.inputTarget()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = x.send(ctx, "", false)
}

// runXdo runs one xdotool command through the pipe, or as its own process when the
// pipe is unavailable or the arguments cannot travel through it.
func (m *Manager) runXdo(ctx context.Context, wait bool, args ...string) error {
	x, env, _, _, err := m.inputTarget()
	if err != nil {
		return err
	}
	if pipeSafe(args) {
		if sent, err := x.send(ctx, strings.Join(args, " "), wait); sent {
			return err
		}
	}
	return execXdo(ctx, env, args...)
}

// barrier waits until every piped command so far has been applied, so an
// exec'd xdotool that follows cannot overtake them.
func (m *Manager) barrier(ctx context.Context) {
	x, _, _, _, err := m.inputTarget()
	if err != nil || x == nil {
		return
	}
	x.mu.Lock()
	noSync := x.noSync
	x.mu.Unlock()
	if noSync {
		time.Sleep(12 * time.Millisecond)
		return
	}
	_, _ = x.send(ctx, "", true)
}

func execXdo(ctx context.Context, env []string, args ...string) error {
	c := exec.CommandContext(ctx, "xdotool", args...)
	c.Env = env
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("xdotool %s: %s", args[0], msg)
		}
		return fmt.Errorf("xdotool %s: %w", args[0], err)
	}
	return nil
}

// pipeSafe reports whether args can be written as one script line: xdotool
// splits script lines on whitespace and has no quoting.
func pipeSafe(args []string) bool {
	for _, a := range args {
		if a == "" {
			return false
		}
		for _, r := range a {
			if r <= ' ' || r == 0x7f || r > '~' {
				return false
			}
		}
	}
	return true
}

func (m *Manager) point(x, y float64, w, h int) (string, string) {
	clamp := func(v float64, size int) int {
		switch {
		case math.IsNaN(v) || v <= 0 || size <= 1:
			return 0
		case v >= float64(size-1):
			return size - 1
		}
		return int(math.Round(v))
	}
	return strconv.Itoa(clamp(x, w)), strconv.Itoa(clamp(y, h))
}

func (m *Manager) pointArgs(x, y float64) ([]string, error) {
	_, _, w, h, err := m.inputTarget()
	if err != nil {
		return nil, err
	}
	px, py := m.point(x, y, w, h)
	return []string{"mousemove", px, py}, nil
}

func xdoButton(btn string) string {
	switch strings.ToLower(strings.TrimSpace(btn)) {
	case "right", "2":
		return "3"
	case "middle", "1":
		return "2"
	case "back", "3":
		return "8"
	case "forward", "4":
		return "9"
	default:
		return "1"
	}
}

// MouseMove moves the pointer (fire-and-forget: hover needs no barrier).
func (m *Manager) MouseMove(ctx context.Context, x, y float64) error {
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	args, err := m.pointArgs(x, y)
	if err != nil {
		return err
	}
	return m.runXdo(ctx, false, args...)
}

func (m *Manager) MouseDown(ctx context.Context, x, y float64, button string) error {
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	args, err := m.pointArgs(x, y)
	if err != nil {
		return err
	}
	return m.runXdo(ctx, true, append(args, "mousedown", xdoButton(button))...)
}

func (m *Manager) MouseUp(ctx context.Context, x, y float64, button string) error {
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	args, err := m.pointArgs(x, y)
	if err != nil {
		return err
	}
	return m.runXdo(ctx, true, append(args, "mouseup", xdoButton(button))...)
}

func (m *Manager) MouseClick(ctx context.Context, x, y float64, button string, count int) error {
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	args, err := m.pointArgs(x, y)
	if err != nil {
		return err
	}
	if count < 1 {
		count = 1
	}
	if count > 3 {
		count = 3
	}
	args = append(args, "click")
	if count > 1 {
		args = append(args, "--repeat", strconv.Itoa(count), "--delay", "60")
	}
	return m.runXdo(ctx, true, append(args, xdoButton(button))...)
}

// Wheel scrolls at (x, y). deltaY is in CSS pixels (one notch is ~100); X has
// no smooth scrolling, so it is turned into wheel clicks of ~50 px each.
func (m *Manager) Wheel(ctx context.Context, x, y, deltaX, deltaY float64) error {
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	now := time.Now()
	ny := m.wheel.steps(deltaY, now)
	nx := m.hwheel.steps(deltaX, now)
	if nx == 0 && ny == 0 {
		return nil
	}
	args, err := m.pointArgs(x, y)
	if err != nil {
		return err
	}
	// X11 wheel buttons: 4 up, 5 down, 6 left, 7 right.
	for _, axis := range [2]struct {
		n        int
		neg, pos string
	}{{ny, "4", "5"}, {nx, "6", "7"}} {
		n, btn := axis.n, axis.pos
		if n == 0 {
			continue
		}
		if n < 0 {
			btn, n = axis.neg, -n
		}
		args = append(args, "click")
		if n > 1 {
			args = append(args, "--repeat", strconv.Itoa(n), "--delay", "8")
		}
		args = append(args, btn)
	}
	return m.runXdo(ctx, false, args...)
}

// wheelAccumulator turns pixel deltas into wheel clicks. The first event of a
// gesture always scrolls, so small trackpad deltas never feel dead.
type wheelAccumulator struct {
	last time.Time
	dir  int
	rest float64
}

const (
	wheelUnit     = 50.0
	wheelGap      = 350 * time.Millisecond
	wheelMaxSteps = 10
)

// steps returns signed wheel clicks for dy (negative = up).
func (w *wheelAccumulator) steps(dy float64, now time.Time) int {
	if dy == 0 || math.IsNaN(dy) || math.IsInf(dy, 0) {
		return 0
	}
	dir := 1
	if dy < 0 {
		dir = -1
	}
	fresh := w.last.IsZero() || now.Sub(w.last) > wheelGap || dir != w.dir
	w.last = now
	if fresh {
		w.dir, w.rest = dir, 0
	}
	w.rest += math.Abs(dy)
	n := int(w.rest / wheelUnit)
	w.rest -= float64(n) * wheelUnit
	if n == 0 && fresh {
		n, w.rest = 1, 0
	}
	if n > wheelMaxSteps {
		n, w.rest = wheelMaxSteps, 0
	}
	return n * dir
}

// TypeText types text into the focused window. Short plain-ASCII text goes
// through the pipe as keysyms (ordered with clicks, no fork); anything else
// runs `xdotool type`.
func (m *Manager) TypeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	if syms, ok := textKeysyms(text); ok {
		return m.runXdo(ctx, len(syms) > 1, append([]string{"key", "--clearmodifiers", "--delay", "4"}, syms...)...)
	}
	_, env, _, _, err := m.inputTarget()
	if err != nil {
		return err
	}
	m.barrier(ctx)
	return execXdo(ctx, env, "type", "--clearmodifiers", "--delay", "4", "--", text)
}

// textKeysyms maps short printable-ASCII text (plus newline and tab) to keysyms.
func textKeysyms(text string) ([]string, bool) {
	if len(text) > 64 {
		return nil, false
	}
	syms := make([]string, 0, len(text))
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c == '\n':
			syms = append(syms, "Return")
		case c == '\r':
			if i+1 < len(text) && text[i+1] == '\n' {
				continue
			}
			syms = append(syms, "Return")
		case c == '\t':
			syms = append(syms, "Tab")
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			syms = append(syms, string(c))
		default:
			s, ok := punctKeysyms[c]
			if !ok {
				return nil, false
			}
			syms = append(syms, s)
		}
	}
	return syms, len(syms) > 0
}

var punctKeysyms = map[byte]string{
	' ': "space", '!': "exclam", '"': "quotedbl", '#': "numbersign", '$': "dollar", '%': "percent",
	'&': "ampersand", '\'': "apostrophe", '(': "parenleft", ')': "parenright", '*': "asterisk",
	'+': "plus", ',': "comma", '-': "minus", '.': "period", '/': "slash", ':': "colon",
	';': "semicolon", '<': "less", '=': "equal", '>': "greater", '?': "question", '@': "at",
	'[': "bracketleft", '\\': "backslash", ']': "bracketright", '^': "asciicircum",
	'_': "underscore", '`': "grave", '{': "braceleft", '|': "bar", '}': "braceright", '~': "asciitilde",
}

// browserKeys maps KeyboardEvent.key names (and common aliases) to X keysyms.
var browserKeys = map[string]string{
	"enter": "Return", "return": "Return", "backspace": "BackSpace", "escape": "Escape", "esc": "Escape",
	"tab": "Tab", "delete": "Delete", "del": "Delete", "insert": "Insert", "ins": "Insert",
	"home": "Home", "end": "End", "pageup": "Page_Up", "pagedown": "Page_Down", "page_up": "Page_Up", "page_down": "Page_Down",
	"arrowup": "Up", "arrowdown": "Down", "arrowleft": "Left", "arrowright": "Right",
	"up": "Up", "down": "Down", "left": "Left", "right": "Right",
	"space": "space", "spacebar": "space",
	"control": "Control_L", "ctrl": "Control_L", "shift": "Shift_L", "alt": "Alt_L", "altgraph": "ISO_Level3_Shift",
	"meta": "Super_L", "os": "Super_L", "super": "Super_L", "win": "Super_L", "cmd": "Super_L", "command": "Super_L",
	"capslock": "Caps_Lock", "numlock": "Num_Lock", "scrolllock": "Scroll_Lock",
	"contextmenu": "Menu", "menu": "Menu", "printscreen": "Print", "print": "Print", "pause": "Pause",
}

var comboModifiers = map[string]string{
	"ctrl": "ctrl", "control": "ctrl", "alt": "alt", "option": "alt", "shift": "shift",
	"super": "super", "meta": "super", "cmd": "super", "command": "super", "win": "super",
}

// keysym maps one key name to an X keysym; ok=false if it cannot be named safely.
func keysym(k string) (string, bool) {
	if k == "" {
		return "", false
	}
	if len(k) == 1 {
		c := k[0]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			return k, true
		}
		if s, ok := punctKeysyms[c]; ok {
			return s, true
		}
		return "", false
	}
	if s, ok := browserKeys[strings.ToLower(k)]; ok {
		return s, true
	}
	if (k[0] == 'F' || k[0] == 'f') && len(k) <= 3 {
		if n, err := strconv.Atoi(k[1:]); err == nil && n >= 1 && n <= 24 {
			return "F" + strconv.Itoa(n), true
		}
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return "", false
		}
	}
	return k, true // already an X keysym name (XF86AudioMute, KP_Enter, ...)
}

// xdoCombo turns a browser key plus modifier bits (alt=1, ctrl=2, meta=4,
// shift=8) or a "ctrl+shift+t" style combo into an xdotool key combo.
func xdoCombo(key string, modifiers int) (string, bool) {
	var mods []string
	add := func(mod string) {
		for _, m := range mods {
			if m == mod {
				return
			}
		}
		mods = append(mods, mod)
	}
	if modifiers&2 != 0 {
		add("ctrl")
	}
	if modifiers&1 != 0 {
		add("alt")
	}
	if modifiers&8 != 0 {
		add("shift")
	}
	if modifiers&4 != 0 {
		add("super")
	}
	base := key
	if len(key) > 1 && strings.Contains(key, "+") {
		parts := strings.Split(key, "+")
		if parts[len(parts)-1] == "" { // "ctrl++"
			parts = append(parts[:len(parts)-2], "+")
		}
		base = parts[len(parts)-1]
		for _, p := range parts[:len(parts)-1] {
			mod, ok := comboModifiers[strings.ToLower(strings.TrimSpace(p))]
			if !ok {
				return "", false
			}
			add(mod)
		}
	}
	sym, ok := keysym(base)
	if !ok {
		return "", false
	}
	switch sym {
	case "Control_L", "Shift_L", "Alt_L", "Super_L", "ISO_Level3_Shift":
		mods = nil // a lone modifier press
	}
	return strings.Join(append(mods, sym), "+"), true
}

// PressKey presses a key or combo in the focused window.
func (m *Manager) PressKey(ctx context.Context, key string, modifiers int) error {
	if combo, ok := xdoCombo(key, modifiers); ok {
		m.inputMu.Lock()
		defer m.inputMu.Unlock()
		return m.runXdo(ctx, true, "key", "--clearmodifiers", combo)
	}
	if utf8.RuneCountInString(key) == 1 && modifiers&(1|2|4) == 0 {
		return m.TypeText(ctx, key) // a non-ASCII character
	}
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("key required")
	}
	m.inputMu.Lock()
	defer m.inputMu.Unlock()
	_, env, _, _, err := m.inputTarget()
	if err != nil {
		return err
	}
	m.barrier(ctx)
	return execXdo(ctx, env, "key", "--clearmodifiers", key)
}

// PasteTextClipboard puts text on the X clipboard and presses Ctrl+V; without
// xclip it types the text.
func (m *Manager) PasteTextClipboard(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	if err := m.setClipboard(ctx, "", []byte(text)); err != nil {
		return m.TypeText(ctx, text)
	}
	return m.PressKey(ctx, "v", 2)
}

// PasteImageClipboard puts an image on the X clipboard and presses Ctrl+V in
// the focused app.
func (m *Manager) PasteImageClipboard(ctx context.Context, mime string, data []byte) error {
	if mime == "" {
		mime = "image/png"
	}
	if err := m.setClipboard(ctx, mime, data); err != nil {
		return err
	}
	return m.PressKey(ctx, "v", 2)
}

// setClipboard hands data to xclip, which forks a child that keeps serving the
// selection. Its stdio stays on /dev/null: a pipe would keep Run waiting on
// that child until the clipboard changes again.
func (m *Manager) setClipboard(ctx context.Context, mime string, data []byte) error {
	bin, err := exec.LookPath("xclip")
	if err != nil {
		return fmt.Errorf("xclip not installed")
	}
	_, env, _, _, err := m.inputTarget()
	if err != nil {
		return err
	}
	args := []string{"-selection", "clipboard", "-i"}
	if mime != "" {
		args = append(args, "-t", mime)
	}
	c := exec.CommandContext(ctx, bin, args...)
	c.Env = env
	c.Stdin = bytes.NewReader(data)
	if err := c.Run(); err != nil {
		return fmt.Errorf("xclip: %w", err)
	}
	time.Sleep(60 * time.Millisecond) // let the selection owner settle before Ctrl+V
	return nil
}
