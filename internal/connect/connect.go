// Package connect provides ultra-fast 1-command harness wiring for OpenCode
// (including its native embedded Desktop GUI panel), Claude Code, Codex, Cursor,
// and Gemini CLI.
package connect

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed opencode_plugin/*
var opencodePluginFS embed.FS

//go:embed skill.md
var defaultSkillMD string

// Options configures how a harness is wired to a karpat-computer daemon.
type Options struct {
	URL         string // Daemon base URL, e.g. http://127.0.0.1:7700
	Token       string // 256-bit Bearer token
	SSHHost     string // Optional SSH target (reads remote token + installs persistent tunnel)
	HomeDir     string // Override home dir (defaults to os.UserHomeDir)
	SkillMD     string // Embedded SKILL.md content to install alongside MCP config
	SkipReload  bool   // Skip calling `opencode reload`
	SkipVerify  bool   // Skip live /healthz verification
	SkipTunnel  bool   // Skip installing systemd SSH tunnel when SSHHost is set
	RemotePort  int    // Remote daemon port on VPS (default 7700)
	LocalPort   int    // Local forwarded port (default 7700)
}

// Result describes one harness connection outcome.
type Result struct {
	Harness string
	OK      bool
	Summary string
	Files   []string
	Err     error
}

// SupportedHarnesses lists every supported target in auto-detect order.
var SupportedHarnesses = []string{"opencode", "claude", "codex", "cursor", "gemini"}

// Run connects one named harness (or "all" to auto-detect every installed harness).
func Run(ctx context.Context, target string, opts Options) ([]Result, error) {
	if opts.HomeDir == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home directory: %w", err)
		}
		opts.HomeDir = h
	}
	if opts.RemotePort <= 0 {
		opts.RemotePort = 7700
	}
	if opts.LocalPort <= 0 {
		opts.LocalPort = 7700
	}
	if opts.URL == "" {
		opts.URL = fmt.Sprintf("http://127.0.0.1:%d", opts.LocalPort)
	}
	if opts.SkillMD == "" {
		opts.SkillMD = defaultSkillMD
	}
	opts.URL = strings.TrimRight(strings.TrimSpace(opts.URL), "/")

	if opts.SSHHost != "" {
		if opts.Token == "" {
			tok, err := readRemoteToken(ctx, opts.SSHHost)
			if err != nil {
				return nil, fmt.Errorf("read token from %s: %w", opts.SSHHost, err)
			}
			opts.Token = tok
		}
		if !opts.SkipTunnel {
			_ = ensureSSHTunnel(ctx, opts.HomeDir, opts.SSHHost, opts.LocalPort, opts.RemotePort)
		}
	}
	if opts.Token == "" {
		// Try reading local /etc/karpat-computer/token if running directly on the VPS.
		if b, err := os.ReadFile("/etc/karpat-computer/token"); err == nil {
			opts.Token = strings.TrimSpace(string(b))
		}
	}
	if opts.Token == "" {
		return nil, fmt.Errorf("bearer token required (pass --token <TOKEN>, --token-file <PATH>, or --ssh <HOST>)")
	}

	target = strings.ToLower(strings.TrimSpace(target))
	if target == "" {
		target = "all"
	}

	var targets []string
	if target == "all" {
		targets = DetectInstalled(opts.HomeDir)
		if len(targets) == 0 {
			return nil, fmt.Errorf("no supported AI harness detected; specify one explicitly (opencode, claude, codex, cursor, gemini)")
		}
	} else {
		targets = []string{target}
	}

	var results []Result
	for _, h := range targets {
		var r Result
		switch h {
		case "opencode":
			r = connectOpenCode(ctx, opts)
		case "claude", "claude-code":
			r = connectClaude(opts)
		case "codex":
			r = connectCodex(opts)
		case "cursor":
			r = connectCursor(opts)
		case "gemini", "gemini-cli":
			r = connectGemini(opts)
		default:
			r = Result{Harness: h, Err: fmt.Errorf("unknown harness %q (supported: opencode, claude, codex, cursor, gemini, all)", h)}
		}
		results = append(results, r)
	}

	if !opts.SkipVerify {
		if err := verifyDaemon(ctx, opts.URL, opts.Token); err != nil {
			results = append(results, Result{
				Harness: "daemon-health",
				OK:      false,
				Summary: fmt.Sprintf("daemon not reachable at %s (%v) — start your SSH tunnel or daemon", opts.URL, err),
				Err:     err,
			})
		} else {
			results = append(results, Result{
				Harness: "daemon-health",
				OK:      true,
				Summary: fmt.Sprintf("verified live at %s", opts.URL),
			})
		}
	}
	return results, nil
}

// DetectInstalled returns all supported harnesses present on this machine.
func DetectInstalled(home string) []string {
	var found []string
	has := func(bin, dir string) bool {
		if bin != "" {
			if _, err := exec.LookPath(bin); err == nil {
				return true
			}
		}
		if dir != "" {
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				return true
			}
		}
		return false
	}
	if has("opencode", filepath.Join(home, ".config", "opencode")) || has("opencode-desktop", "") {
		found = append(found, "opencode")
	}
	if has("claude", filepath.Join(home, ".claude")) {
		found = append(found, "claude")
	}
	if has("codex", filepath.Join(home, ".codex")) {
		found = append(found, "codex")
	}
	if has("cursor", filepath.Join(home, ".cursor")) {
		found = append(found, "cursor")
	}
	if has("gemini", filepath.Join(home, ".gemini")) {
		found = append(found, "gemini")
	}
	return found
}

// connectOpenCode wires OpenCode MCP + SKILL.md + native embedded Desktop GUI plugin
// into ~/.config/opencode and triggers a live `opencode reload`.
func connectOpenCode(ctx context.Context, opts Options) Result {
	cfgDir := filepath.Join(opts.HomeDir, ".config", "opencode")
	cfgPath := filepath.Join(cfgDir, "opencode.json")
	pluginDir := filepath.Join(cfgDir, "plugins", "karpat-computer")
	skillPath := filepath.Join(cfgDir, "skills", "karpat-computer", "SKILL.md")

	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		return Result{Harness: "opencode", Err: err}
	}
	// Write embedded OpenCode Desktop GUI plugin files.
	entries, err := fs.ReadDir(opencodePluginFS, "opencode_plugin")
	if err != nil {
		return Result{Harness: "opencode", Err: err}
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := opencodePluginFS.ReadFile("opencode_plugin/" + e.Name())
		if err != nil {
			return Result{Harness: "opencode", Err: err}
		}
		if err := writeAtomic(filepath.Join(pluginDir, e.Name()), data, 0o644); err != nil {
			return Result{Harness: "opencode", Err: err}
		}
	}

	// Merge MCP (OpenCode v2 schema: mcp.servers) + plugins non-destructively into ~/.config/opencode/opencode.json.
	doc, err := readJSONObject(cfgPath)
	if err != nil {
		return Result{Harness: "opencode", Err: err}
	}
	if _, ok := doc["$schema"]; !ok {
		doc["$schema"] = "https://opencode.ai/config.json"
	}
	mcpMap := ensureObject(doc, "mcp")
	servers := ensureObject(mcpMap, "servers")
	// Migrate any legacy OpenCode v1 top-level MCP entries cleanly into mcp.servers
	// so the v2 config schema remains valid alongside "plugins".
	for k, v := range mcpMap {
		if k == "servers" || k == "timeout" {
			continue
		}
		if srv, ok := v.(map[string]any); ok {
			migrated := map[string]any{}
			for sk, sv := range srv {
				if sk == "enabled" {
					if b, ok := sv.(bool); ok && !b {
						migrated["disabled"] = true
					}
					continue
				}
				migrated[sk] = sv
			}
			if _, exists := servers[k]; !exists {
				servers[k] = migrated
			}
		}
		delete(mcpMap, k)
	}
	servers["karpat-computer"] = map[string]any{
		"type":    "remote",
		"url":     opts.URL + "/mcp",
		"headers": map[string]any{"Authorization": "Bearer " + opts.Token},
		"pool":    true,
	}

	// Register the native OpenCode Desktop embedded Computer Panel plugin.
	var plugins []any
	if existing, ok := doc["plugins"].([]any); ok {
		for _, item := range existing {
			if isKarpatPluginEntry(item, pluginDir) {
				continue
			}
			plugins = append(plugins, item)
		}
	}
	plugins = append(plugins, map[string]any{
		"package": pluginDir,
		"options": map[string]any{
			"url":   opts.URL,
			"token": opts.Token,
		},
	})
	doc["plugins"] = plugins

	if err := writeJSONAtomic(cfgPath, doc, 0o600); err != nil {
		return Result{Harness: "opencode", Err: err}
	}

	files := []string{cfgPath, pluginDir}
	if opts.SkillMD != "" {
		if err := writeAtomic(skillPath, []byte(opts.SkillMD), 0o644); err != nil {
			return Result{Harness: "opencode", Err: err}
		}
		files = append(files, skillPath)
	}

	reloaded := ""
	if !opts.SkipReload {
		if bin, err := exec.LookPath("opencode"); err == nil {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := exec.CommandContext(rctx, bin, "reload").Run(); err == nil {
				reloaded = " + live reloaded"
			}
		}
	}
	return Result{
		Harness: "opencode",
		OK:      true,
		Summary: "MCP + native Desktop side panel plugin + SKILL.md wired" + reloaded,
		Files:   files,
	}
}

func isKarpatPluginEntry(item any, pluginDir string) bool {
	switch v := item.(type) {
	case string:
		return v == pluginDir || v == "karpat-computer" || strings.HasSuffix(v, "/karpat-computer")
	case map[string]any:
		pkg, _ := v["package"].(string)
		return pkg == pluginDir || pkg == "karpat-computer" || strings.HasSuffix(pkg, "/karpat-computer")
	}
	return false
}

func connectClaude(opts Options) Result {
	cfgPath := filepath.Join(opts.HomeDir, ".claude.json")
	skillPath := filepath.Join(opts.HomeDir, ".claude", "skills", "karpat-computer", "SKILL.md")

	doc, err := readJSONObject(cfgPath)
	if err != nil {
		return Result{Harness: "claude", Err: err}
	}
	servers := ensureObject(doc, "mcpServers")
	servers["karpat-computer"] = map[string]any{
		"type":    "http",
		"url":     opts.URL + "/mcp",
		"headers": map[string]any{"Authorization": "Bearer " + opts.Token},
	}
	if err := writeJSONAtomic(cfgPath, doc, 0o600); err != nil {
		return Result{Harness: "claude", Err: err}
	}
	files := []string{cfgPath}
	if opts.SkillMD != "" {
		if err := writeAtomic(skillPath, []byte(opts.SkillMD), 0o644); err != nil {
			return Result{Harness: "claude", Err: err}
		}
		files = append(files, skillPath)
	}
	return Result{
		Harness: "claude",
		OK:      true,
		Summary: "HTTP MCP (~/.claude.json) + SKILL.md wired",
		Files:   files,
	}
}

func connectCursor(opts Options) Result {
	cfgPath := filepath.Join(opts.HomeDir, ".cursor", "mcp.json")
	skillPath := filepath.Join(opts.HomeDir, ".cursor", "skills", "karpat-computer", "SKILL.md")

	doc, err := readJSONObject(cfgPath)
	if err != nil {
		return Result{Harness: "cursor", Err: err}
	}
	servers := ensureObject(doc, "mcpServers")
	servers["karpat-computer"] = map[string]any{
		"url":     opts.URL + "/mcp",
		"headers": map[string]any{"Authorization": "Bearer " + opts.Token},
	}
	if err := writeJSONAtomic(cfgPath, doc, 0o600); err != nil {
		return Result{Harness: "cursor", Err: err}
	}
	files := []string{cfgPath}
	if opts.SkillMD != "" {
		if err := writeAtomic(skillPath, []byte(opts.SkillMD), 0o644); err != nil {
			return Result{Harness: "cursor", Err: err}
		}
		files = append(files, skillPath)
	}
	return Result{
		Harness: "cursor",
		OK:      true,
		Summary: "HTTP MCP (~/.cursor/mcp.json) + SKILL.md wired",
		Files:   files,
	}
}

func connectGemini(opts Options) Result {
	cfgPath := filepath.Join(opts.HomeDir, ".gemini", "settings.json")
	skillPath := filepath.Join(opts.HomeDir, ".gemini", "skills", "karpat-computer", "SKILL.md")

	doc, err := readJSONObject(cfgPath)
	if err != nil {
		return Result{Harness: "gemini", Err: err}
	}
	servers := ensureObject(doc, "mcpServers")
	servers["karpat-computer"] = map[string]any{
		"httpUrl": opts.URL + "/mcp",
		"headers": map[string]any{"Authorization": "Bearer " + opts.Token},
	}
	if err := writeJSONAtomic(cfgPath, doc, 0o600); err != nil {
		return Result{Harness: "gemini", Err: err}
	}
	files := []string{cfgPath}
	if opts.SkillMD != "" {
		if err := writeAtomic(skillPath, []byte(opts.SkillMD), 0o644); err != nil {
			return Result{Harness: "gemini", Err: err}
		}
		files = append(files, skillPath)
	}
	return Result{
		Harness: "gemini",
		OK:      true,
		Summary: "HTTP MCP (~/.gemini/settings.json) + SKILL.md wired",
		Files:   files,
	}
}

func connectCodex(opts Options) Result {
	cfgPath := filepath.Join(opts.HomeDir, ".codex", "config.toml")
	skillPath := filepath.Join(opts.HomeDir, ".codex", "skills", "karpat-computer", "SKILL.md")

	var existing string
	if b, err := os.ReadFile(cfgPath); err == nil {
		existing = string(b)
	}
	section := fmt.Sprintf("[mcp_servers.karpat-computer]\nurl = %q\nhttp_headers = { Authorization = %q }\n",
		opts.URL+"/mcp", "Bearer "+opts.Token)
	updated := upsertTOMLSection(existing, "[mcp_servers.karpat-computer]", section)
	if err := writeAtomic(cfgPath, []byte(updated), 0o600); err != nil {
		return Result{Harness: "codex", Err: err}
	}
	files := []string{cfgPath}
	if opts.SkillMD != "" {
		if err := writeAtomic(skillPath, []byte(opts.SkillMD), 0o644); err != nil {
			return Result{Harness: "codex", Err: err}
		}
		files = append(files, skillPath)
	}
	return Result{
		Harness: "codex",
		OK:      true,
		Summary: "HTTP MCP (~/.codex/config.toml) + SKILL.md wired",
		Files:   files,
	}
}

func upsertTOMLSection(src, header, block string) string {
	lines := strings.Split(src, "\n")
	var out []string
	inSection := false
	replaced := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "[") && strings.HasSuffix(trim, "]") {
			if trim == header {
				inSection = true
				if !replaced {
					out = append(out, strings.TrimRight(block, "\n"))
					replaced = true
				}
				continue
			}
			inSection = false
		}
		if !inSection {
			out = append(out, line)
		}
	}
	res := strings.TrimRight(strings.Join(out, "\n"), "\n")
	if !replaced {
		if res != "" {
			res += "\n\n"
		}
		res += strings.TrimRight(block, "\n")
	}
	return res + "\n"
}

func readJSONObject(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func ensureObject(parent map[string]any, key string) map[string]any {
	if existing, ok := parent[key].(map[string]any); ok && existing != nil {
		return existing
	}
	m := map[string]any{}
	parent[key] = m
	return m
}

func writeJSONAtomic(path string, v any, mode os.FileMode) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return writeAtomic(path, buf.Bytes(), mode)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".karpat-tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	_ = os.Chmod(tmp, mode)
	return os.Rename(tmp, path)
}

func readRemoteToken(ctx context.Context, sshHost string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "ssh", "-n", "-o", "BatchMode=yes", sshHost,
		"cat /etc/karpat-computer/token 2>/dev/null || sudo cat /etc/karpat-computer/token").Output()
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", fmt.Errorf("empty token on %s", sshHost)
	}
	return tok, nil
}

func ensureSSHTunnel(ctx context.Context, home, sshHost string, localPort, remotePort int) error {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("systemctl"); err == nil {
			unitPath := filepath.Join(home, ".config", "systemd", "user", "karpat-computer-tunnel.service")
			unit := fmt.Sprintf(`[Unit]
Description=Karpat Computer SSH Tunnel (%s)
After=network-online.target

[Service]
Type=simple
ExecStart=/usr/bin/ssh -NT -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -L 127.0.0.1:%d:127.0.0.1:%d %s
Restart=always
RestartSec=3

[Install]
WantedBy=default.target
`, sshHost, localPort, remotePort, sshHost)
			if err := writeAtomic(unitPath, []byte(unit), 0o644); err == nil {
				cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				_ = exec.CommandContext(cctx, "systemctl", "--user", "daemon-reload").Run()
				_ = exec.CommandContext(cctx, "systemctl", "--user", "enable", "--now", "karpat-computer-tunnel.service").Run()
				_ = exec.CommandContext(cctx, "systemctl", "--user", "restart", "karpat-computer-tunnel.service").Run()
				return nil
			}
		}
	}
	return nil
}

func verifyDaemon(ctx context.Context, baseURL, token string) error {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
