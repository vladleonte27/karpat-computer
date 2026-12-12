package daemon

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestInputBatchParsing(t *testing.T) {
	srv, err := New(Config{Token: "test-secret-token-1234567890"})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	h := srv.Handler()
	post := func(body string) (int, string) {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7700/input", bytes.NewBufferString(body))
		r.Header.Set("Authorization", "Bearer test-secret-token-1234567890")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}

	tooMany := "[" + strings.TrimSuffix(strings.Repeat(`{"kind":"mousemove","x":1,"y":1},`, maxInputBatch+1), ",") + "]"
	cases := []struct {
		name, body string
		code       int
		errText    string
	}{
		{"garbage", `{"kind":`, http.StatusBadRequest, "invalid JSON"},
		{"empty body", ``, http.StatusBadRequest, "invalid JSON"},
		{"bad array", `[{"kind":"key"},`, http.StatusBadRequest, "invalid JSON"},
		{"too many", tooMany, http.StatusBadRequest, "too many events"},
		{"empty batch is a no-op", `[]`, http.StatusOK, ""},
		// No browser and no desktop in a unit test: parsed fine, then 503.
		{"single event", `{"kind":"click","x":5,"y":5}`, http.StatusServiceUnavailable, "browser unavailable"},
		{"batch", ` [{"kind":"mousedown","x":5,"y":5},{"kind":"mouseup","x":5,"y":5}]`, http.StatusServiceUnavailable, "browser unavailable"},
	}
	for _, c := range cases {
		code, body := post(c.body)
		if code != c.code || !strings.Contains(body, c.errText) {
			t.Errorf("%s: got %d %s; want %d containing %q", c.name, code, body, c.code, c.errText)
		}
	}

	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7700/input", nil)
	r.Header.Set("Authorization", "Bearer test-secret-token-1234567890")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /input = %d", w.Code)
	}
}

func TestMCPTabTools(t *testing.T) {
	names := map[string]map[string]any{}
	for _, tool := range MCPTools() {
		name, _ := tool["name"].(string)
		schema, _ := tool["inputSchema"].(map[string]any)
		names[name] = schema
	}
	for _, want := range []string{"computer_tabs", "computer_tab_new", "computer_tab_switch", "computer_tab_close"} {
		if _, ok := names[want]; !ok {
			t.Errorf("MCP tool %s missing", want)
		}
	}
	if req, _ := names["computer_tab_switch"]["required"].([]string); !reflect.DeepEqual(req, []string{"tab"}) {
		t.Errorf("computer_tab_switch must require tab, got %v", names["computer_tab_switch"]["required"])
	}

	cases := []struct {
		tool string
		args map[string]any
		want CmdRequest
	}{
		{"computer_tab_new", nil, CmdRequest{Cmd: "tab_new"}},
		{"computer_tab_new", map[string]any{"url": "https://karpat.cloud"}, CmdRequest{Cmd: "tab_new", Args: []string{"https://karpat.cloud"}}},
		{"computer_tab_switch", map[string]any{"tab": 2.0}, CmdRequest{Cmd: "tab_switch", Args: []string{"2"}}},
		{"computer_tab_switch", map[string]any{"tab": "last"}, CmdRequest{Cmd: "tab_switch", Args: []string{"last"}}},
		{"computer_tab_close", map[string]any{}, CmdRequest{Cmd: "tab_close"}},
		{"computer_tab_close", map[string]any{"tab": "github"}, CmdRequest{Cmd: "tab_close", Args: []string{"github"}}},
	}
	for _, c := range cases {
		got, ok := mapMCPToolToCmd(c.tool, c.args)
		if !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("mapMCPToolToCmd(%s, %v) = %+v, %v; want %+v", c.tool, c.args, got, ok, c.want)
		}
	}
}
