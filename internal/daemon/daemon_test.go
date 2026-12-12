package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAuthAndHoldAndMCP(t *testing.T) {
	srv, err := New(Config{
		Token:    "test-secret-token-1234567890",
		HoldWait: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Unauthenticated requests rejected with 401.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7700/cmd", bytes.NewBufferString(`{"cmd":"ping"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", rec.Code)
	}

	// 2. /view?t=<token> sets HttpOnly cookie and strips token via 302 redirect.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7700/view?t=test-secret-token-1234567890", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/view" {
		t.Fatalf("expected 302 redirect to /view, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly viewer session cookie, got %+v", cookies)
	}

	// 3. Take Over blocks agent command with human_has_control=true, Hand Back unblocks.
	postAuthed := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7700"+path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer test-secret-token-1234567890")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := postAuthed("/cmd", CmdRequest{Cmd: "takeover", Args: []string{"vlad"}})
	if w.Code != 200 {
		t.Fatalf("takeover failed: %d %s", w.Code, w.Body.String())
	}
	w = postAuthed("/cmd", CmdRequest{Cmd: "open", Args: []string{"https://karpat.cloud"}, Opts: map[string]any{"hold_wait": 0.05}})
	var blocked CmdResponse
	_ = json.Unmarshal(w.Body.Bytes(), &blocked)
	if blocked.OK || blocked.Data["human_has_control"] != true {
		t.Fatalf("expected human_has_control block, got %+v", blocked)
	}
	w = postAuthed("/cmd", CmdRequest{Cmd: "handback"})
	if w.Code != 200 {
		t.Fatalf("handback failed: %d", w.Code)
	}

	// 4. MCP initialize + tools/list + tools/call (computer_status).
	w = postAuthed("/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("karpat-computer")) {
		t.Fatalf("mcp initialize failed: %d %s", w.Code, w.Body.String())
	}
	w = postAuthed("/mcp", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("computer_snapshot")) {
		t.Fatalf("mcp tools/list failed: %d %s", w.Code, w.Body.String())
	}
	w = postAuthed("/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "computer_status", "arguments": map[string]any{}},
	})
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("session=default")) {
		t.Fatalf("mcp tools/call status failed: %d %s", w.Code, w.Body.String())
	}
}
