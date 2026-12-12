package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const scriptTestToken = "script-test-token-0123456789abcdef"

func newScriptTestServer(t *testing.T, allowExec bool) (*Server, *httptest.Server) {
	t.Helper()
	srv, err := New(Config{
		Token:     scriptTestToken,
		AllowExec: allowExec,
		HoldWait:  50 * time.Millisecond,
		DataDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	srv.scriptBaseURL = ts.URL
	t.Cleanup(func() {
		ts.Close()
		srv.Close()
	})
	return srv, ts
}

func requirePython(t *testing.T) {
	t.Helper()
	if findPython() == "" {
		t.Skip("python3 not available")
	}
}

// runScriptWithDeadline fails the test instead of hanging forever if run_script deadlocks.
func runScriptWithDeadline(t *testing.T, srv *Server, opts map[string]any) CmdResponse {
	t.Helper()
	done := make(chan CmdResponse, 1)
	go func() { done <- srv.ExecuteCmd(context.Background(), CmdRequest{Cmd: "run_script", Opts: opts}) }()
	select {
	case res := <-done:
		return res
	case <-time.After(45 * time.Second):
		t.Fatal("run_script deadlocked (no response in 45s)")
		return CmdResponse{}
	}
}

func TestRunScriptKCPingAndCmdMuReentryNoDeadlock(t *testing.T) {
	requirePython(t)
	srv, _ := newScriptTestServer(t, true)

	code := `
r = kc.cmd('ping')
print('ping:', r.ok, r.out)
# exec takes s.cmdMu inside /cmd: must not deadlock with the parent run_script call.
e = kc.sh('echo from-exec')
print('exec:', e.ok, e.out.strip())
m = kc.memory_store('script-key', 'script-value')
print('mem:', m.ok)
print('recall:', kc.memory_recall('script-key').out)
`
	res := runScriptWithDeadline(t, srv, map[string]any{"code": code})
	if !res.OK {
		t.Fatalf("run_script failed: %s", res.Out)
	}
	for _, want := range []string{"ping: True pong", "exec: True from-exec", "mem: True", "script-value"} {
		if !strings.Contains(res.Out, want) {
			t.Fatalf("output missing %q:\n%s", want, res.Out)
		}
	}
	if ec, _ := res.Data["exit_code"].(int); ec != 0 {
		t.Fatalf("exit_code=%v", res.Data["exit_code"])
	}
}

func TestRunScriptScrubsTokenAndKeepsNonZeroExitOK(t *testing.T) {
	requirePython(t)
	srv, _ := newScriptTestServer(t, true)

	code := `
import os, sys
tok = os.environ['KC_TOKEN']
print('stdout token=' + tok)
sys.stderr.write('stderr token=' + tok + '\n')
sys.exit(3)
`
	res := runScriptWithDeadline(t, srv, map[string]any{"code": code})
	if !res.OK {
		t.Fatalf("non-zero exit must still be OK=true when script ran: %s", res.Out)
	}
	if strings.Contains(res.Out, scriptTestToken) || strings.Contains(res.Data["output"].(string), scriptTestToken) {
		t.Fatalf("token leaked in output: %s", res.Out)
	}
	if strings.Count(res.Out, scriptRedacted) != 2 {
		t.Fatalf("expected 2 redactions, got:\n%s", res.Out)
	}
	if res.Data["exit_code"] != 3 || !strings.HasPrefix(res.Out, "[exit_code=3]") {
		t.Fatalf("exit code not reported: %v / %s", res.Data["exit_code"], res.Out)
	}
}

func TestRunScriptOutputCapAndTimeout(t *testing.T) {
	requirePython(t)
	srv, _ := newScriptTestServer(t, true)

	res := runScriptWithDeadline(t, srv, map[string]any{"code": "import os\nprint('x' * 100000)\nprint(os.environ['KC_TOKEN'] * 50)"})
	if !res.OK || len(res.Data["output"].(string)) > scriptOutputCap {
		t.Fatalf("output not capped: ok=%v len=%d", res.OK, len(res.Data["output"].(string)))
	}
	if !strings.Contains(res.Out, "truncated") {
		t.Fatalf("expected truncation marker")
	}

	start := time.Now()
	res = runScriptWithDeadline(t, srv, map[string]any{"code": "import time\nprint('started', flush=True)\ntime.sleep(30)", "timeout_sec": 1.0})
	if res.OK || res.Data["timed_out"] != true || !strings.Contains(res.Out, "started") {
		t.Fatalf("expected timeout with partial output, got ok=%v %s", res.OK, res.Out)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("timeout took too long: %s", time.Since(start))
	}
}

func TestRunScriptBashKCCLI(t *testing.T) {
	requirePython(t)
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	srv, _ := newScriptTestServer(t, true)
	res := runScriptWithDeadline(t, srv, map[string]any{"lang": "bash", "code": "echo start; kc ping; echo \"tok=$KC_TOKEN\""})
	if !res.OK || !strings.Contains(res.Out, "pong") || strings.Contains(res.Out, scriptTestToken) || !strings.Contains(res.Out, "tok="+scriptRedacted) {
		t.Fatalf("bash kc CLI failed: %s", res.Out)
	}
}

func TestRunScriptRequiresAllowExec(t *testing.T) {
	srv, _ := newScriptTestServer(t, false)
	res := srv.ExecuteCmd(context.Background(), CmdRequest{Cmd: "run_script", Opts: map[string]any{"code": "print(1)"}})
	if res.OK || !strings.Contains(res.Out, "allow-exec") {
		t.Fatalf("expected allow-exec refusal, got %+v", res)
	}
}

func TestRunScriptPolicyGate(t *testing.T) {
	srv, _ := newScriptTestServer(t, true)
	// Destructive shell pattern in the script source -> approval gate -> timeout deny (HoldWait 50ms).
	res := srv.ExecuteCmd(context.Background(), CmdRequest{Cmd: "run_script", Opts: map[string]any{"lang": "bash", "code": "rm -rf / --no-preserve-root"}})
	if res.OK || !strings.Contains(res.Out, "STOP [approval_") {
		t.Fatalf("expected policy STOP, got %+v", res)
	}
}

func TestScrubAndCapStraddlingToken(t *testing.T) {
	tok := "SECRETTOKEN123"
	raw := []byte(strings.Repeat("a", 10) + tok + "tail")
	for limit := 1; limit < len(raw); limit++ {
		out, _ := scrubAndCap(raw, tok, limit)
		if strings.Contains(out, "SECRET") {
			t.Fatalf("limit=%d leaked token prefix: %q", limit, out)
		}
		if len(out) > limit {
			t.Fatalf("limit=%d output too long: %q", limit, out)
		}
	}
}

func mcpPost(t *testing.T, ts *httptest.Server, path string, body any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+scriptTestToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMCPCompactMode(t *testing.T) {
	_, ts := newScriptTestServer(t, true)
	list := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}

	full := mcpPost(t, ts, "/mcp", list)
	compact := mcpPost(t, ts, "/mcp?mode=compact", list)

	fullTools := full["result"].(map[string]any)["tools"].([]any)
	compactTools := compact["result"].(map[string]any)["tools"].([]any)
	if len(compactTools) != 6 {
		t.Fatalf("compact mode: want 6 tools, got %d", len(compactTools))
	}
	want := map[string]bool{"computer_observe": true, "computer_do": true, "computer_run_script": true, "computer_vault_request": true, "computer_ask_dialog": true, "computer_status": true}
	for _, tl := range compactTools {
		name := tl.(map[string]any)["name"].(string)
		if !want[name] {
			t.Fatalf("unexpected compact tool %q", name)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatalf("missing compact tools: %v", want)
	}
	if len(fullTools) <= 6 {
		t.Fatalf("standard /mcp must keep all tools, got %d", len(fullTools))
	}
	hasRunScript := false
	for _, tl := range fullTools {
		if tl.(map[string]any)["name"] == "computer_run_script" {
			hasRunScript = true
		}
	}
	if !hasRunScript {
		t.Fatal("standard /mcp is missing computer_run_script")
	}
	fullBytes, _ := json.Marshal(fullTools)
	compactBytes, _ := json.Marshal(compactTools)
	if len(compactBytes)*3 > len(fullBytes) {
		t.Fatalf("compact payload not lean enough: %d vs %d bytes", len(compactBytes), len(fullBytes))
	}
	t.Logf("tools/list payload: full=%d bytes, compact=%d bytes (%.0f%% smaller)", len(fullBytes), len(compactBytes), 100*(1-float64(len(compactBytes))/float64(len(fullBytes))))

	// initialize highlights computer_run_script.
	init := mcpPost(t, ts, "/mcp?mode=compact", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "initialize", "params": map[string]any{}})
	instr := init["result"].(map[string]any)["instructions"].(string)
	if !strings.Contains(instr, "computer_run_script") || !strings.Contains(instr, "COMPACT MODE") {
		t.Fatalf("compact instructions missing run_script / compact hint: %s", instr)
	}

	// tools/call still works for listed AND unlisted tools in compact mode.
	for _, name := range []string{"computer_status", "memory_list"} {
		call := mcpPost(t, ts, "/mcp?mode=compact", map[string]any{
			"jsonrpc": "2.0", "id": 3, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": map[string]any{}},
		})
		res, ok := call["result"].(map[string]any)
		if !ok || res["isError"] == true {
			t.Fatalf("compact tools/call %s failed: %v", name, call)
		}
	}
}

func TestMCPRunScriptToolCall(t *testing.T) {
	requirePython(t)
	_, ts := newScriptTestServer(t, true)
	call := mcpPost(t, ts, "/mcp?mode=compact", map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "computer_run_script", "arguments": map[string]any{
			"code": "print(sum(1 for _ in range(5)), kc.ping().out)",
		}},
	})
	res := call["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if res["isError"] == true || !strings.Contains(text, "5 pong") {
		t.Fatalf("run_script via MCP failed: %v", call)
	}
}

func TestSwarmCmdRespectsPrimaryPolicy(t *testing.T) {
	srv, _ := newScriptTestServer(t, true)
	res := srv.ExecuteCmd(context.Background(), CmdRequest{Cmd: "swarm_cmd", Opts: map[string]any{
		"name": "scout-1", "cmd": "exec", "args": []any{"rm -rf / --no-preserve-root"},
	}})
	if res.OK || !strings.Contains(res.Out, "STOP [approval_") {
		t.Fatalf("swarm_cmd must be gated by the primary policy before forwarding, got %+v", res)
	}
}
