package daemon

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Server-Side Code Mode (computer_run_script).
//
// One tool call runs a whole multi-step Python (default) or bash program on the VPS
// with a pre-injected, pre-authenticated `kc` helper that talks to this daemon's own
// /cmd endpoint over loopback. Ten observe -> filter -> click round-trips through the
// LLM collapse into one call whose only output is what the script prints.
//
// Concurrency: run_script is dispatched in ExecuteCmd's control switch, i.e. OUTSIDE
// s.cmdMu. Every kc.* call the script makes re-enters /cmd as its own request and takes
// cmdMu (plus hold + policy checks) per command, so scripts can never deadlock on the
// lock their own parent call would otherwise hold.

const (
	scriptDefaultTimeout = 60 * time.Second
	scriptMaxTimeout     = 300 * time.Second
	scriptOutputCap      = 16 * 1024
	scriptMaxCodeBytes   = 128 * 1024
	scriptRedacted       = "[REDACTED_TOKEN]"
)

//go:embed kc_helper.py
var kcHelperPy []byte

// scriptLoopbackURL is where the script's kc helper reaches this daemon.
func (s *Server) scriptLoopbackURL() string {
	if s.scriptBaseURL != "" {
		return strings.TrimRight(s.scriptBaseURL, "/")
	}
	host, port, err := net.SplitHostPort(s.cfg.ListenAddr)
	if err != nil || port == "" {
		return "http://127.0.0.1:7700"
	}
	host = strings.Trim(host, "[]")
	switch host {
	case "", "0.0.0.0", "::", "localhost":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func (s *Server) execRunScript(ctx context.Context, args []string, opts map[string]any) CmdResponse {
	if !s.cfg.AllowExec {
		return CmdResponse{OK: false, Out: "error: shell exec disabled (start daemon with --allow-exec to enable computer_run_script)"}
	}
	code, _ := opts["code"].(string)
	if code == "" && len(args) > 0 {
		code = strings.Join(args, "\n")
	}
	if strings.TrimSpace(code) == "" {
		return CmdResponse{OK: false, Out: "error: run_script requires code"}
	}
	if len(code) > scriptMaxCodeBytes {
		return CmdResponse{OK: false, Out: fmt.Sprintf("error: script too large (%d bytes, max %d)", len(code), scriptMaxCodeBytes)}
	}
	lang := strings.ToLower(strings.TrimSpace(fmt.Sprint(valueOr(opts["lang"], ""))))
	switch lang {
	case "", "python", "python3", "py":
		lang = "python"
	case "bash", "sh", "shell":
		lang = "bash"
	default:
		return CmdResponse{OK: false, Out: fmt.Sprintf("error: unsupported script lang %q (use python or bash)", lang)}
	}

	timeout := scriptDefaultTimeout
	if secs, ok := opts["timeout_sec"].(float64); ok && secs > 0 {
		timeout = time.Duration(secs * float64(time.Second))
		if timeout > scriptMaxTimeout {
			timeout = scriptMaxTimeout
		}
	}

	// Same policy gate as a shell exec, evaluated against the script source.
	if resp, blocked := s.approvalGate(ctx, "exec", "", code, s.cfg.HoldWait); blocked {
		return resp
	}

	tmp, err := os.MkdirTemp("", "kc-script-")
	if err != nil {
		return CmdResponse{OK: false, Out: "error: " + err.Error()}
	}
	defer os.RemoveAll(tmp)

	helperPath := filepath.Join(tmp, "kc.py")
	if err := os.WriteFile(helperPath, kcHelperPy, 0o600); err != nil {
		return CmdResponse{OK: false, Out: "error: " + err.Error()}
	}
	py := findPython()

	var argv []string
	switch lang {
	case "python":
		if py == "" {
			return CmdResponse{OK: false, Out: "error: python3 not found on PATH (use lang=bash)"}
		}
		scriptPath := filepath.Join(tmp, "script.py")
		if err := os.WriteFile(scriptPath, []byte(code), 0o600); err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		// -u: unbuffered so partial output survives a timeout kill.
		argv = []string{py, "-u", helperPath, "--run", scriptPath}
	case "bash":
		binDir := filepath.Join(tmp, "bin")
		_ = os.MkdirAll(binDir, 0o700)
		if py != "" {
			wrapper := fmt.Sprintf("#!/bin/sh\nexec %q %q \"$@\"\n", py, helperPath)
			_ = os.WriteFile(filepath.Join(binDir, "kc"), []byte(wrapper), 0o700)
		}
		scriptPath := filepath.Join(tmp, "script.sh")
		if err := os.WriteFile(scriptPath, []byte(code), 0o600); err != nil {
			return CmdResponse{OK: false, Out: "error: " + err.Error()}
		}
		sh := "bash"
		if _, err := exec.LookPath(sh); err != nil {
			sh = "/bin/sh"
		}
		argv = []string{sh, scriptPath}
	}

	workdir, _ := opts["workdir"].(string)
	if workdir == "" {
		workdir = s.cfg.WorkspaceDir
	}
	if workdir != "" {
		_ = os.MkdirAll(workdir, 0o755)
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.CommandContext(execCtx, argv[0], argv[1:]...)
	c.Dir = workdir
	c.Env = s.scriptEnv(tmp, timeout)
	setScriptProcGroup(c)
	c.Cancel = func() error { killScriptProcGroup(c); return nil }
	c.WaitDelay = 3 * time.Second // never hang on grandchildren holding the pipe

	tok := s.cfg.Token
	buf := &cappedBuffer{limit: scriptOutputCap + len(tok) + 1}
	c.Stdout = buf
	c.Stderr = buf

	start := time.Now()
	runErr := c.Run()
	elapsed := time.Since(start)

	const truncMarker = "\n... (output truncated at 16KB)"
	output, truncated := scrubAndCap(buf.Bytes(), tok, scriptOutputCap-len(truncMarker))
	if truncated {
		output += truncMarker
	}

	exitCode := 0
	timedOut := errors.Is(execCtx.Err(), context.DeadlineExceeded)
	if runErr != nil {
		var ee *exec.ExitError
		switch {
		case timedOut:
			exitCode = -1
		case errors.As(runErr, &ee):
			exitCode = ee.ExitCode()
		default:
			msg := strings.ReplaceAll(runErr.Error(), tok, scriptRedacted)
			return CmdResponse{
				OK:   false,
				Out:  fmt.Sprintf("run_script error: %s\n%s", msg, output),
				Data: map[string]any{"exit_code": -1, "output": output},
			}
		}
	}
	s.recordAction("run_script", fmt.Sprintf("run_script %s (exit=%d, %.1fs, %d bytes of code)", lang, exitCode, elapsed.Seconds(), len(code)), nil, "", "", "", "")

	data := map[string]any{
		"exit_code":   exitCode,
		"output":      output,
		"lang":        lang,
		"elapsed_sec": elapsed.Seconds(),
	}
	if timedOut {
		data["timed_out"] = true
		data["structured_error"] = true
		data["code"] = "timeout"
		data["error"] = fmt.Sprintf("script timed out after %.0fs and was killed", timeout.Seconds())
		return CmdResponse{
			OK:   false,
			Out:  fmt.Sprintf("[timeout after %.0fs — script killed]\n%s", timeout.Seconds(), output),
			Data: data,
		}
	}
	formatted := output
	if exitCode != 0 {
		if strings.TrimSpace(formatted) == "" {
			formatted = fmt.Sprintf("[exit_code=%d] (no output)", exitCode)
		} else {
			formatted = fmt.Sprintf("[exit_code=%d]\n%s", exitCode, formatted)
		}
	} else if strings.TrimSpace(formatted) == "" {
		formatted = "(script finished with no output)"
	}
	// The script actually ran: OK=true even on non-zero exit so its output is never swallowed.
	return CmdResponse{OK: true, Out: formatted, Data: data}
}

// scriptEnv builds the child environment: inherited env minus any daemon secrets,
// plus KC_URL / KC_TOKEN for the helper and PATH with the bash `kc` wrapper first.
func (s *Server) scriptEnv(tmp string, timeout time.Duration) []string {
	env := make([]string, 0, len(os.Environ())+6)
	for _, kv := range os.Environ() {
		k := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			k = kv[:i]
		}
		switch strings.ToUpper(k) {
		case "KC_TOKEN", "KC_TOKEN_FILE", "KC_URL", "PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME", "PATH":
			continue
		}
		env = append(env, kv)
	}
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	env = append(env,
		"PATH="+filepath.Join(tmp, "bin")+string(os.PathListSeparator)+path,
		"KC_URL="+s.scriptLoopbackURL(),
		"KC_TOKEN="+s.cfg.Token,
		"KC_IN_SCRIPT=1",
		fmt.Sprintf("KC_SCRIPT_TIMEOUT=%d", int(timeout.Seconds())),
		"PYTHONIOENCODING=utf-8",
		"PYTHONDONTWRITEBYTECODE=1",
	)
	if disp := s.effectiveDisplay(); disp != "" {
		env = setEnvVar(env, "DISPLAY", disp)
	}
	return env
}

func findPython() string {
	cands := []string{"python3", "python"}
	if runtime.GOOS == "windows" {
		cands = []string{"python", "python3", "py"}
	}
	for _, c := range cands {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

func valueOr(v any, def any) any {
	if v == nil {
		return def
	}
	return v
}

// scrubAndCap removes every occurrence of token from raw and caps it at limit bytes.
// raw should hold at least limit+len(token) bytes when available so a token straddling
// the cut point is detected and cut before it instead of leaking a prefix.
func scrubAndCap(raw []byte, token string, limit int) (string, bool) {
	truncated := false
	if len(raw) > limit {
		truncated = true
		cut := limit
		if token != "" {
			tb := []byte(token)
			lo := limit - len(tb) + 1
			if lo < 0 {
				lo = 0
			}
			for i := lo; i < limit; i++ {
				tail := raw[i:]
				if len(tail) >= len(tb) {
					tail = tail[:len(tb)]
				}
				if bytes.HasPrefix(tb, tail) {
					cut = i
					break
				}
			}
		}
		raw = raw[:cut]
	}
	text := string(raw)
	if token != "" {
		text = strings.ReplaceAll(text, token, scriptRedacted)
		// A redaction marker longer than the token can push past the cap again.
		if len(text) > limit {
			text = text[:limit]
			truncated = true
		}
	}
	return strings.ToValidUTF8(text, ""), truncated
}

// cappedBuffer is a goroutine-safe writer that keeps the first `limit` bytes and
// silently discards the rest (so a chatty script can't exhaust daemon memory or block).
type cappedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	room := b.limit - b.buf.Len()
	if room <= 0 {
		return len(p), nil
	}
	if len(p) > room {
		b.buf.Write(p[:room])
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *cappedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}
