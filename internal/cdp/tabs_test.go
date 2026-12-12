package cdp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestOrderTabsKeepsFirstSeenOrder(t *testing.T) {
	// /json/list is ordered by last activation (front tab first).
	pages := []rawTarget{{ID: "c"}, {ID: "b"}, {ID: "a"}}
	order, out := orderTabs([]string{"a", "b"}, pages)
	if want := []string{"a", "b", "c"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	if out[0].ID != "a" || out[2].ID != "c" {
		t.Fatalf("pages not in stable order: %+v", out)
	}

	// Closed tabs drop out; several new tabs are numbered oldest activation first.
	order, _ = orderTabs([]string{"a", "gone", "b"}, []rawTarget{{ID: "e"}, {ID: "d"}, {ID: "b"}, {ID: "a"}})
	if want := []string{"a", "b", "d", "e"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestResolveTab(t *testing.T) {
	tabs := []TabInfo{
		{Index: 1, ID: "AAAA1111", Title: "Inbox", URL: "https://mail.example.com/"},
		{Index: 2, ID: "BBBB2222", Title: "Docs", URL: "https://docs.example.com/a", Active: true},
		{Index: 3, ID: "BBBB3333", Title: "Docs 2", URL: "https://docs.example.com/b"},
	}
	cases := map[string]string{
		"1": "AAAA1111", "#2": "BBBB2222", "[3]": "BBBB3333", " 2 ": "BBBB2222",
		"last": "BBBB3333", "first": "AAAA1111", "current": "BBBB2222",
		"bbbb3333": "BBBB3333", "AAAA": "AAAA1111", "mail": "AAAA1111", "Docs 2": "BBBB3333",
	}
	for sel, want := range cases {
		got, err := resolveTab(sel, tabs)
		if err != nil || got.ID != want {
			t.Errorf("resolveTab(%q) = %q, %v; want %q", sel, got.ID, err, want)
		}
	}
	for _, sel := range []string{"", "0", "4", "docs.example", "BBBB", "nothing-like-this"} {
		if got, err := resolveTab(sel, tabs); err == nil {
			t.Errorf("resolveTab(%q) = %q, want an error", sel, got.ID)
		}
	}
	if _, err := resolveTab("1", nil); err == nil {
		t.Error("resolveTab with no tabs should fail")
	}
}

func TestChromeArgsSandboxAndRestoreBubble(t *testing.T) {
	cfg := Config{ProfileDir: "/p", Width: 1440, Height: 900, DisplayEnv: ":90"}
	user := chromeArgs(cfg, ":90", 9222, false)
	if hasArg(user, "--no-sandbox") {
		t.Fatal("non-root Chrome must keep its sandbox")
	}
	for _, want := range []string{"--disable-session-crashed-bubble", "--hide-crash-restore-bubble", "--start-maximized", "--ozone-platform=x11", "--user-data-dir=/p"} {
		if !hasArg(user, want) {
			t.Errorf("desktop args missing %s: %v", want, user)
		}
	}
	if !hasArg(chromeArgs(cfg, ":90", 9222, true), "--no-sandbox") {
		t.Fatal("root Chrome needs --no-sandbox")
	}
	headless := chromeArgs(Config{ProfileDir: "/p", Width: 1280, Height: 800}, "", 9222, false)
	if !hasArg(headless, "--headless=new") || hasArg(headless, "--start-maximized") {
		t.Fatalf("headless args wrong: %v", headless)
	}
}

func TestChromeEnvKeepsSitesLight(t *testing.T) {
	t.Setenv("GTK_THEME", "Adwaita:dark")
	t.Setenv("DISPLAY", ":0")
	env := chromeEnv(Config{ExtraEnv: []string{"GTK_THEME=Adwaita:dark", "DISPLAY=:5", "XCURSOR_SIZE=24"}}, ":90")
	joined := "\n" + strings.Join(env, "\n") + "\n"
	if strings.Contains(joined, "\nGTK_THEME=") {
		t.Error("GTK_THEME must not reach Chrome")
	}
	if strings.Count(joined, "\nDISPLAY=") != 1 || !strings.Contains(joined, "\nDISPLAY=:90\n") {
		t.Errorf("DISPLAY must be exactly :90: %v", env)
	}
	if !strings.Contains(joined, "\nXCURSOR_SIZE=24\n") {
		t.Error("extra env lost")
	}
}

func TestMarkCleanExit(t *testing.T) {
	dir := t.TempDir()
	if err := markCleanExit(dir); err != nil {
		t.Fatalf("missing Preferences should be fine: %v", err)
	}
	prefDir := filepath.Join(dir, "Default")
	if err := os.MkdirAll(prefDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(prefDir, "Preferences")
	in := `{"profile":{"exit_type":"Crashed","exited_cleanly":false,"name":"Karpat"},"big":13300000000000000001,"url":"https://a.b/?x=1&y=<2>"}`
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := markCleanExit(dir); err != nil {
		t.Fatalf("markCleanExit: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "13300000000000000001") || !strings.Contains(string(raw), "x=1&y=<2>") {
		t.Fatalf("other preferences were altered: %s", raw)
	}
	var got struct {
		Profile struct {
			ExitType      string `json:"exit_type"`
			ExitedCleanly bool   `json:"exited_cleanly"`
			Name          string `json:"name"`
		} `json:"profile"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Profile.ExitType != "Normal" || !got.Profile.ExitedCleanly || got.Profile.Name != "Karpat" {
		t.Fatalf("profile = %+v", got.Profile)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode changed to %v", st.Mode().Perm())
	}
	if _, err := os.Stat(path + ".karpat-tmp"); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
}
