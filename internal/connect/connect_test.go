package connect

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConnectOpenCodePreservesConfigAndEmbedsPlugin(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-populate existing user settings & another MCP server.
	initial := `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "other-server": { "type": "remote", "url": "http://localhost:9999/mcp", "enabled": true }
  },
  "plugins": [
    "some-existing-plugin"
  ]
}`
	cfgPath := filepath.Join(cfgDir, "opencode.json")
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		URL:        "http://127.0.0.1:7700",
		Token:      "test-token-123",
		HomeDir:    home,
		SkillMD:    "# karpat-computer skill\n",
		SkipReload: true,
		SkipVerify: true,
	}
	// Run twice to ensure idempotency (no duplicate plugin entries).
	for i := 0; i < 2; i++ {
		res, err := Run(context.Background(), "opencode", opts)
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if len(res) != 1 || !res[0].OK {
			t.Fatalf("unexpected result: %+v", res)
		}
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	mcp := doc["mcp"].(map[string]any)
	servers := mcp["servers"].(map[string]any)
	if _, ok := servers["other-server"]; !ok {
		t.Fatal("existing MCP server was not preserved/migrated into mcp.servers")
	}
	kc := servers["karpat-computer"].(map[string]any)
	if kc["url"] != "http://127.0.0.1:7700/mcp" || kc["pool"] != true {
		t.Fatalf("unexpected karpat-computer mcp config: %+v", kc)
	}
	plugins := doc["plugins"].([]any)
	if len(plugins) != 2 {
		t.Fatalf("expected 2 plugins (existing + karpat-computer), got %d: %+v", len(plugins), plugins)
	}
	for _, f := range []string{"package.json", "server.js", "gui-experimental.cjs"} {
		if _, err := os.Stat(filepath.Join(cfgDir, "plugins", "karpat-computer", f)); err != nil {
			t.Fatalf("missing embedded plugin file %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "skills", "karpat-computer", "SKILL.md")); err != nil {
		t.Fatalf("missing SKILL.md: %v", err)
	}
}

func TestConnectAllHarnesses(t *testing.T) {
	home := t.TempDir()
	for _, h := range []string{"claude", "codex", "cursor", "gemini"} {
		res, err := Run(context.Background(), h, Options{
			URL:        "http://127.0.0.1:7700",
			Token:      "tok-xyz",
			HomeDir:    home,
			SkillMD:    "# skill\n",
			SkipReload: true,
			SkipVerify: true,
		})
		if err != nil || len(res) != 1 || !res[0].OK {
			t.Fatalf("connect %s failed: %+v, %v", h, res, err)
		}
	}
	// Verify Codex TOML upsert preserves existing content and doesn't duplicate section.
	codexPath := filepath.Join(home, ".codex", "config.toml")
	b, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), "[mcp_servers.karpat-computer]") != 1 {
		t.Fatalf("bad codex config:\n%s", string(b))
	}
}
