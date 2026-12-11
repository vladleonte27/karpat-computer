package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"karpat.cloud/karpat-computer/internal/cdp"
	"karpat.cloud/karpat-computer/internal/daemon"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "serve":
		runServe(os.Args[2:])
	case "mcp":
		runMCPBridge(os.Args[2:])
	case "-h", "--help", "help":
		printUsage()
	default:
		runCLI(os.Args[1:])
	}
}

func printUsage() {
	fmt.Print(`karpat-computer (kc) — Ultra-lightweight Ghost-style AI Agent Computer

Server mode (runs on your KarpatCloud VPS):
  karpat-computer serve [--listen 127.0.0.1:7700] [--token-file /etc/karpat-computer/token]
                        [--profile /var/lib/karpat-computer/profile] [--allow-exec]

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
	sessionName := fs.String("session", envOr("KC_SESSION", "default"), "Session name")
	width := fs.Int("width", 1280, "Viewport width")
	height := fs.Int("height", 800, "Viewport height")
	holdWait := fs.Int("hold-wait", 60, "Seconds agent waits when human clicks Take Over")
	allowExec := fs.Bool("allow-exec", os.Getenv("KC_ALLOW_EXEC") == "true", "Allow shell exec tool on VPS")
	noPointer := fs.Bool("no-pointer", false, "Disable animated pink agent pointer")
	_ = fs.Parse(args)

	resolvedToken := strings.TrimSpace(*token)
	if resolvedToken == "" && *tokenFile != "" {
		if b, err := os.ReadFile(*tokenFile); err == nil {
			resolvedToken = strings.TrimSpace(string(b))
		}
	}

	browser, err := cdp.Start(cdp.Config{
		ChromePath: *chromePath,
		ProfileDir: *profileDir,
		Width:      *width,
		Height:     *height,
		NoPointer:  *noPointer,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "karpat-computer: failed to start browser: %v\n", err)
		os.Exit(1)
	}
	defer browser.Close()

	srv, err := daemon.New(daemon.Config{
		ListenAddr:  *listen,
		Token:       resolvedToken,
		AllowExec:   *allowExec,
		HoldWait:    time.Duration(*holdWait) * time.Second,
		SessionName: *sessionName,
		Browser:     browser,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "karpat-computer: daemon init failed: %v\n", err)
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

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		browser.Close()
	}()

	fmt.Fprintf(os.Stderr, "karpat-computer listening on http://%s (chrome pid=%d, allow_exec=%v)\n",
		*listen, browser.ChromePID(), *allowExec)
	fmt.Fprintf(os.Stderr, "live viewer: http://%s/view?t=<token>\n", *listen)

	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "karpat-computer: server error: %v\n", err)
		os.Exit(1)
	}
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
