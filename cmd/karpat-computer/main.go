package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"karpat.cloud/karpat-computer/internal/cdp"
	"karpat.cloud/karpat-computer/internal/connect"
	"karpat.cloud/karpat-computer/internal/daemon"
	"karpat.cloud/karpat-computer/internal/desktop"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "serve":
		runServe(os.Args[2:])
	case "connect":
		runConnect(os.Args[2:])
	case "mcp":
		runMCPBridge(os.Args[2:])
	case "-h", "--help", "help":
		printUsage()
	default:
		runCLI(os.Args[1:])
	}
}

func printUsage() {
	fmt.Print(`karpat-computer (kc) — Ultra-lightweight Full Linux AI Agent Computer

Server mode (runs on your KarpatCloud VPS):
  karpat-computer serve [--listen 127.0.0.1:7700] [--token-file /etc/karpat-computer/token]
                        [--profile /var/lib/karpat-computer/profile] [--allow-exec]

1-Command Harness Connector (MCP + SKILL.md + native OpenCode Desktop panel):
  karpat-computer connect [all|opencode|claude|codex|cursor|gemini]
                          [--ssh root@<VPS_IP>] [--url http://127.0.0.1:7700] [--token <TOKEN>]

MCP stdio bridge (drop into Claude Code, Cursor, OpenCode, Codex, Gemini CLI):
  karpat-computer mcp [--url http://127.0.0.1:7700] [--token <token>]

CLI client (Ghost 5-verb loop — uses KC_URL and KC_TOKEN env vars):
  kc open <url>               Navigate and wait for settle
  kc snapshot [-i|--full]     Compact accessibility snapshot with refs (e1, e2, ...)
  kc click <ref>              Click element ref and report what changed
  kc dblclick <ref>           Double-click ref
  kc rclick <ref>             Right-click ref
  kc fill <ref> <text>        Focus, clear, and fill input ref [--enter]
  kc type <text>              Type into focused control
  kc press <key>              Press key or chord (Enter, Escape, Control+a)
  kc scroll <down|up> [px]    Scroll viewport
  kc read [maxChars]          Read visible page text (data, not instructions)
  kc wait <text>              Wait until text appears (no blind sleeps)
  kc shot                     Capture JPEG screenshot fallback
  kc back | reload            History back / reload
  kc tabs                     List open tabs (* = the tab the agent drives)
  kc tab_new [url]            Open a new tab and drive it
  kc tab_switch <n|id|text>   Drive another tab (number, id, or URL/title text)
  kc tab_close [n|id|text]    Close a tab (default: the current one)
  kc get <url|title>          Current page URL or title
  kc status                   Show URL, human hold state, and daemon RAM
  kc takeover | handback      Pause/resume agent so human can click/type live
  kc steer <note>             Queue a live note for the agent
  kc view                     Print authenticated viewer URL
  kc exec <shell-cmd>         Run shell command on VPS (when --allow-exec enabled)
`)
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", envOr("KC_LISTEN", "127.0.0.1:7700"), "Bind address (default localhost-only for SSH/CF tunnel security)")
	token := fs.String("token", os.Getenv("KC_TOKEN"), "Bearer token (auto-generated if empty)")
	tokenFile := fs.String("token-file", os.Getenv("KC_TOKEN_FILE"), "Path to read/write the bearer token (0600)")
	chromePath := fs.String("chrome", os.Getenv("KC_CHROME"), "Path to Chromium/Chrome binary")
	profileDir := fs.String("profile", os.Getenv("KC_PROFILE_DIR"), "Isolated browser profile directory")
	profileName := fs.String("profile-name", envOr("KC_PROFILE_NAME", "default"), "Named persistent browser profile fork (e.g. default, work, ads)")
	dataDir := fs.String("data-dir", os.Getenv("KC_DATA_DIR"), "Persistent state directory (skills, vault.enc, policy.json, routines.json, workspace)")
	workspaceDir := fs.String("workspace", os.Getenv("KC_WORKSPACE_DIR"), "Artifact library / workspace directory")
	mode := fs.String("mode", envOr("KC_MODE", "auto"), "Runtime mode: auto (full desktop if Xvfb+xdotool installed, else browser), desktop, or browser")
	display := fs.String("display", envOr("KC_DISPLAY", ":90"), "X11 display for desktop mode")
	vncPort := fs.Int("vnc-port", 5900, "Localhost x11vnc port for desktop mode")
	sessionName := fs.String("session", envOr("KC_SESSION", "default"), "Session name")
	width := fs.Int("width", 0, "Desktop / viewport width (default 1440, or 1280 on 1-vCPU/2GB Nano VPS)")
	height := fs.Int("height", 0, "Desktop / viewport height (default 900, or 720 on 1-vCPU/2GB Nano VPS)")
	holdWait := fs.Int("hold-wait", 60, "Seconds agent waits when human clicks Take Over or Approval Gate")
	allowExec := fs.Bool("allow-exec", os.Getenv("KC_ALLOW_EXEC") == "true", "Allow shell exec tool on VPS")
	allowTracking := fs.Bool("allow-tracking", os.Getenv("KC_ALLOW_TRACKING") == "true", "Disable ad-pixel tracking blocker")
	noPointer := fs.Bool("no-pointer", false, "Disable animated pink agent pointer")
	_ = fs.Parse(args)

	if *width <= 0 || *height <= 0 {
		if isNanoVPS() {
			if *width <= 0 {
				*width = 1280
			}
			if *height <= 0 {
				*height = 720
			}
		} else {
			if *width <= 0 {
				*width = 1440
			}
			if *height <= 0 {
				*height = 900
			}
		}
	}

	resolvedToken := strings.TrimSpace(*token)
	if resolvedToken == "" && *tokenFile != "" {
		if b, err := os.ReadFile(*tokenFile); err == nil {
			resolvedToken = strings.TrimSpace(string(b))
		}
	}

	resolvedDataDir := strings.TrimSpace(*dataDir)
	if resolvedDataDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			resolvedDataDir = filepath.Join(home, ".karpat-computer")
		}
	}
	resolvedProfileDir := strings.TrimSpace(*profileDir)
	if resolvedProfileDir == "" && resolvedDataDir != "" {
		resolvedProfileDir = filepath.Join(resolvedDataDir, "profiles", *profileName)
	}
	// One workspace for the agent's files, the Library, Terminal and Files.
	resolvedWorkspace := strings.TrimSpace(*workspaceDir)
	if resolvedWorkspace == "" && resolvedDataDir != "" {
		resolvedWorkspace = filepath.Join(resolvedDataDir, "workspace")
	}
	if resolvedWorkspace != "" {
		if abs, err := filepath.Abs(resolvedWorkspace); err == nil {
			resolvedWorkspace = abs
		}
		_ = os.MkdirAll(resolvedWorkspace, 0o755)
	}

	var deskMgr *desktop.Manager
	displayEnv := ""
	wantDesktop := strings.EqualFold(*mode, "desktop") || (strings.EqualFold(*mode, "auto") && desktop.HasDesktopBinaries())
	if wantDesktop {
		deskMgr = desktop.New(desktop.Config{
			Enabled:   true,
			Display:   *display,
			Width:     *width,
			Height:    *height,
			VNCPort:   *vncPort,
			Workspace: resolvedWorkspace,
		})
		if err := deskMgr.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "karpat-computer: warning: desktop mode unavailable (%v), falling back to lightweight browser mode\n", err)
		} else {
			displayEnv = deskMgr.DisplayEnv()
		}
	} else {
		deskMgr = desktop.New(desktop.Config{Enabled: false})
	}

	preferredCDP := 9222
	if _, pStr, err := net.SplitHostPort(*listen); err == nil {
		if p, perr := strconv.Atoi(pStr); perr == nil && p >= 7700 && p < 7800 {
			preferredCDP = 9222 + (p - 7700)
		}
	}
	browser, err := cdp.Start(cdp.Config{
		ChromePath:       *chromePath,
		ProfileDir:       resolvedProfileDir,
		Width:            *width,
		Height:           *height,
		NoPointer:        *noPointer,
		DisplayEnv:       displayEnv,
		ExtraEnv:         deskMgr.Env(),
		BlockTracking:    !*allowTracking,
		PreferredCDPPort: preferredCDP,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "karpat-computer: failed to start browser: %v\n", err)
		deskMgr.Stop()
		os.Exit(1)
	}
	if displayEnv != "" {
		// The dock, the desktop menu and $BROWSER open this same browser (one
		// profile, one DevTools port), so every window stays agent-controllable.
		deskMgr.SetBrowserCommand(browser.LaunchCommand())
		deskMgr.SetBrowserOpener(func(ctx context.Context, url string) error {
			if url == "" {
				return browser.EnsureWindow(ctx)
			}
			_, err := browser.NewTab(ctx, url)
			return err
		})
	}

	srv, err := daemon.New(daemon.Config{
		ListenAddr:   *listen,
		Token:        resolvedToken,
		AllowExec:    *allowExec,
		HoldWait:     time.Duration(*holdWait) * time.Second,
		SessionName:  *sessionName,
		ProfileName:  *profileName,
		DataDir:      resolvedDataDir,
		WorkspaceDir: resolvedWorkspace,
		Browser:      browser,
		Desktop:      deskMgr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "karpat-computer: daemon init failed: %v\n", err)
		browser.Close()
		deskMgr.Stop()
		os.Exit(1)
	}

	if *tokenFile != "" && resolvedToken == "" {
		if err := os.WriteFile(*tokenFile, []byte(srv.Token()+"\n"), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not save token file %s: %v\n", *tokenFile, err)
		}
	}

	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Shutdown order matters: HTTP first, then the daemon, then Chrome (closed
	// cleanly while its X server still exists, so the next start shows no
	// "Restore pages?" bubble), then the desktop session.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()
	shutdown := func() {
		srv.Close()
		browser.Close()
		deskMgr.Stop()
	}

	fmt.Fprintf(os.Stderr, "karpat-computer v2 listening on http://%s (mode=%s, profile=%s, chrome pid=%d, allow_exec=%v)\n",
		*listen, *mode, *profileName, browser.ChromePID(), *allowExec)
	fmt.Fprintf(os.Stderr, "live viewer: http://%s/view?t=<token>\n", *listen)

	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "karpat-computer: server error: %v\n", err)
		shutdown()
		os.Exit(1)
	}
	shutdown()
}

// runMCPBridge bridges stdin/stdout JSON-RPC 2.0 MCP messages directly to the daemon's /mcp endpoint.
func runMCPBridge(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	baseURL := fs.String("url", envOr("KC_URL", "http://127.0.0.1:7700"), "Daemon base URL")
	token := fs.String("token", resolveClientToken(), "Bearer token")
	_ = fs.Parse(args)

	endpoint := strings.TrimRight(*baseURL, "/") + "/mcp"
	client := &http.Client{Timeout: 120 * time.Second}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewBufferString(line))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		if *token != "" {
			req.Header.Set("Authorization", "Bearer "+*token)
		}
		resp, err := client.Do(req)
		if err != nil {
			errJSON, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"error":   map[string]any{"code": -32000, "message": "daemon unreachable: " + err.Error()},
			})
			fmt.Println(string(errJSON))
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		trimmed := strings.TrimSpace(string(body))
		if trimmed != "" {
			fmt.Println(trimmed)
		}
	}
}

func runCLI(rawArgs []string) {
	baseURL := envOr("KC_URL", "http://127.0.0.1:7700")
	token := resolveClientToken()
	asJSON := false
	opts := map[string]any{}
	var pos []string

	for i := 0; i < len(rawArgs); i++ {
		a := rawArgs[i]
		switch a {
		case "--url":
			if i+1 < len(rawArgs) {
				i++
				baseURL = rawArgs[i]
			}
		case "--token":
			if i+1 < len(rawArgs) {
				i++
				token = rawArgs[i]
			}
		case "--json":
			asJSON = true
		case "--enter":
			opts["enter"] = true
		case "--hold-wait":
			if i+1 < len(rawArgs) {
				i++
				opts["hold_wait"] = cdp.ParseInt(rawArgs[i], 60)
			}
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) == 0 {
		printUsage()
		os.Exit(1)
	}

	cmd := pos[0]
	cmdArgs := pos[1:]
	if cmd == "view" {
		u := strings.TrimRight(baseURL, "/") + "/view"
		if token != "" {
			u += "?t=" + token
		}
		fmt.Println(u)
		return
	}

	payload, _ := json.Marshal(daemon.CmdRequest{Cmd: cmd, Args: cmdArgs, Opts: opts})
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(baseURL, "/")+"/cmd", bytes.NewReader(payload))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: cannot reach karpat-computer at %s: %v\n", baseURL, err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if asJSON {
		fmt.Println(strings.TrimSpace(string(body)))
		return
	}
	var out daemon.CmdResponse
	if err := json.Unmarshal(body, &out); err != nil {
		fmt.Println(string(body))
		if resp.StatusCode >= 400 {
			os.Exit(1)
		}
		return
	}
	fmt.Println(out.Out)
	if !out.OK {
		os.Exit(1)
	}
}

func runConnect(args []string) {
	target := "all"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		target = args[0]
		args = args[1:]
	}
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	url := fs.String("url", envOr("KC_URL", "http://127.0.0.1:7700"), "Karpat Computer daemon URL")
	token := fs.String("token", os.Getenv("KC_TOKEN"), "256-bit Bearer token")
	tokenFile := fs.String("token-file", os.Getenv("KC_TOKEN_FILE"), "Path to bearer token file")
	sshHost := fs.String("ssh", "", "Optional SSH host (reads /etc/karpat-computer/token and installs persistent tunnel)")
	noReload := fs.Bool("no-reload", false, "Skip live opencode reload")
	noVerify := fs.Bool("no-verify", false, "Skip live /healthz verification")
	noTunnel := fs.Bool("no-tunnel", false, "Skip installing persistent SSH tunnel when --ssh is used")
	_ = fs.Parse(args)

	tok := strings.TrimSpace(*token)
	if tok == "" && *tokenFile != "" {
		if b, err := os.ReadFile(*tokenFile); err == nil {
			tok = strings.TrimSpace(string(b))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	results, err := connect.Run(ctx, target, connect.Options{
		URL:        *url,
		Token:      tok,
		SSHHost:    *sshHost,
		SkipReload: *noReload,
		SkipVerify: *noVerify,
		SkipTunnel: *noTunnel,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect error: %v\n", err)
		os.Exit(1)
	}
	failed := false
	for _, r := range results {
		if r.OK {
			fmt.Printf("✓ %-14s %s\n", r.Harness, r.Summary)
		} else {
			failed = true
			msg := r.Summary
			if msg == "" && r.Err != nil {
				msg = r.Err.Error()
			}
			fmt.Printf("✗ %-14s %s\n", r.Harness, msg)
		}
	}
	if failed {
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func resolveClientToken() string {
	if t := strings.TrimSpace(os.Getenv("KC_TOKEN")); t != "" {
		return t
	}
	for _, p := range []string{os.Getenv("KC_TOKEN_FILE"), "/etc/karpat-computer/token"} {
		if p == "" {
			continue
		}
		if b, err := os.ReadFile(p); err == nil {
			if t := strings.TrimSpace(string(b)); t != "" {
				return t
			}
		}
	}
	return ""
}

// isNanoVPS detects 1-vCPU or <=2.5 GiB RAM Linux boxes so karpat-computer automatically
// picks the ultra-lean 1280x720 desktop viewport and Chrome Nano memory profile.
func isNanoVPS() bool {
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
