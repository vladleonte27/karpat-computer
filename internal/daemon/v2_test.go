package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestV2Server(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	srv, err := New(Config{
		Token:        "test-token-v2-0123456789abcdef",
		AllowExec:    true,
		HoldWait:     2 * time.Second,
		SessionName:  "v2-test",
		ProfileName:  "work",
		DataDir:      dir,
		WorkspaceDir: filepath.Join(dir, "workspace"),
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func authReq(t *testing.T, ts *httptest.Server, method, path string, body any) *http.Response {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-token-v2-0123456789abcdef")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, path, err)
	}
	return resp
}

func TestV2TeachSkillVaultPolicyRoutinesLibraryAndMCP(t *testing.T) {
	srv, ts := newTestV2Server(t)

	// 1. Teach a Skill flow: start -> add note -> stop & compile SKILL.md
	r := authReq(t, ts, "POST", "/teach/start", nil)
	if r.StatusCode != 200 {
		t.Fatalf("/teach/start status %d", r.StatusCode)
	}
	r.Body.Close()

	r = authReq(t, ts, "POST", "/teach/note", map[string]string{"note": "Click export monthly CSV"})
	if r.StatusCode != 200 {
		t.Fatalf("/teach/note status %d", r.StatusCode)
	}
	r.Body.Close()

	r = authReq(t, ts, "POST", "/teach/stop", map[string]string{"name": "Export Invoices", "description": "Download monthly invoice CSV"})
	if r.StatusCode != 200 {
		t.Fatalf("/teach/stop status %d", r.StatusCode)
	}
	var stopOut struct {
		OK    bool `json:"ok"`
		Skill struct {
			Slug    string `json:"slug"`
			SkillMD string `json:"skill_md"`
		} `json:"skill"`
	}
	_ = json.NewDecoder(r.Body).Decode(&stopOut)
	r.Body.Close()
	if !stopOut.OK || stopOut.Skill.Slug != "export-invoices" || !strings.Contains(stopOut.Skill.SkillMD, "Click export monthly CSV") {
		t.Fatalf("unexpected stopOut: %+v", stopOut)
	}

	// 2. Vault: save login, confirm GET /vault NEVER leaks plaintext password
	r = authReq(t, ts, "POST", "/vault", map[string]string{
		"kind":     "login",
		"domain":   "dash.cloudflare.com",
		"label":    "Cloudflare",
		"username": "vlad@vlmedia.online",
		"password": "NeverLeakThisPassword42!",
	})
	if r.StatusCode != 200 {
		t.Fatalf("POST /vault status %d", r.StatusCode)
	}
	r.Body.Close()

	r = authReq(t, ts, "GET", "/vault", nil)
	var vBuf bytes.Buffer
	_, _ = vBuf.ReadFrom(r.Body)
	r.Body.Close()
	if strings.Contains(vBuf.String(), "NeverLeakThisPassword42!") {
		t.Fatalf("VAULT LEAKED PASSWORD in GET /vault: %s", vBuf.String())
	}

	// 3. Policy: set strict mode, trigger exec, approve asynchronously
	r = authReq(t, ts, "POST", "/policy/mode", map[string]string{"mode": "strict"})
	r.Body.Close()

	done := make(chan CmdResponse, 1)
	go func() {
		done <- srv.ExecuteCmd(context.Background(), CmdRequest{Cmd: "exec", Args: []string{"echo approved-v2"}})
	}()

	// Wait for pending approval to appear and approve it via HTTP
	var aprID string
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		pend := srv.policy.ListPending()
		if len(pend) > 0 {
			aprID = pend[0].ID
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if aprID == "" {
		t.Fatalf("expected pending approval in strict mode")
	}
	r = authReq(t, ts, "POST", "/approvals/"+aprID, map[string]string{"decision": "approve"})
	r.Body.Close()

	cmdRes := <-done
	if !cmdRes.OK || !strings.Contains(cmdRes.Out, "approved-v2") {
		t.Fatalf("expected approved exec result, got %+v", cmdRes)
	}

	// Reset to autonomous for routine test
	r = authReq(t, ts, "POST", "/policy/mode", map[string]string{"mode": "autonomous"})
	r.Body.Close()

	// 4. Routines: create + run now + toggle
	r = authReq(t, ts, "POST", "/routines", map[string]any{
		"name":     "Health Echo",
		"schedule": "0 9 * * 1-5",
		"command":  "echo routine-ok",
		"enabled":  true,
	})
	var rtOut struct {
		OK      bool `json:"ok"`
		Routine struct {
			ID string `json:"id"`
		} `json:"routine"`
	}
	_ = json.NewDecoder(r.Body).Decode(&rtOut)
	r.Body.Close()
	if !rtOut.OK || rtOut.Routine.ID == "" {
		t.Fatalf("routine create failed: %+v", rtOut)
	}
	r = authReq(t, ts, "POST", "/routines/"+rtOut.Routine.ID+"/run", nil)
	if r.StatusCode != 200 {
		t.Fatalf("routine run status %d", r.StatusCode)
	}
	r.Body.Close()

	// 5. Library: save file, list, block traversal
	_ = os.WriteFile(filepath.Join(srv.library.Root(), "report.md"), []byte("# Audit"), 0o600)
	r = authReq(t, ts, "GET", "/library?category=page", nil)
	var libOut struct {
		OK        bool `json:"ok"`
		Artifacts []struct {
			Name string `json:"name"`
		} `json:"artifacts"`
	}
	_ = json.NewDecoder(r.Body).Decode(&libOut)
	r.Body.Close()
	if !libOut.OK || len(libOut.Artifacts) != 1 || libOut.Artifacts[0].Name != "report.md" {
		t.Fatalf("unexpected library output: %+v", libOut)
	}
	r = authReq(t, ts, "GET", "/library/file?path=../../etc/passwd", nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on path traversal, got %d", r.StatusCode)
	}
	r.Body.Close()

	// 6. Clipboard image paste (saved to Library + Steer attachment)
	r = authReq(t, ts, "POST", "/input/paste-image", map[string]any{
		"filename":        "demo.png",
		"mime":            "image/png",
		"data_b64":        "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
		"attach_to_steer": true,
		"steer_note":      "Use this banner",
	})
	if r.StatusCode != 200 {
		t.Fatalf("paste-image status %d", r.StatusCode)
	}
	var pasteOut struct {
		OK      bool   `json:"ok"`
		RelPath string `json:"rel_path"`
	}
	_ = json.NewDecoder(r.Body).Decode(&pasteOut)
	r.Body.Close()
	if !pasteOut.OK || !strings.HasPrefix(pasteOut.RelPath, "uploads/") {
		t.Fatalf("unexpected pasteOut: %+v", pasteOut)
	}

	// 7. MCP tools/list exposes v2 tools
	r = authReq(t, ts, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	var mcpBuf bytes.Buffer
	_, _ = mcpBuf.ReadFrom(r.Body)
	r.Body.Close()
	for _, want := range []string{"computer_vault_fill", "skill_list", "skill_run", "routine_create", "library_list", "desktop_launch"} {
		if !strings.Contains(mcpBuf.String(), want) {
			t.Fatalf("MCP tools/list missing %q", want)
		}
	}
}
