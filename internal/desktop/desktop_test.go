package desktop

import (
	"bytes"
	"encoding/xml"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestXdoCombo(t *testing.T) {
	cases := []struct {
		key  string
		mods int
		want string
	}{
		{"Enter", 0, "Return"},
		{"a", 2, "ctrl+a"},
		{"T", 2 | 8, "ctrl+shift+T"},
		{"ArrowLeft", 1, "alt+Left"},
		{"F5", 0, "F5"},
		{"f12", 4, "super+F12"},
		{"ctrl+shift+t", 0, "ctrl+shift+t"},
		{"Control+L", 0, "ctrl+L"},
		{"ctrl++", 0, "ctrl+plus"},
		{"ctrl+c", 2, "ctrl+c"}, // no duplicate modifier
		{"?", 0, "question"},
		{"Shift", 8, "Shift_L"}, // a lone modifier is pressed bare
		{"PageDown", 0, "Page_Down"},
		{"XF86AudioMute", 0, "XF86AudioMute"},
	}
	for _, c := range cases {
		got, ok := xdoCombo(c.key, c.mods)
		if !ok || got != c.want {
			t.Errorf("xdoCombo(%q, %d) = %q, %v; want %q", c.key, c.mods, got, ok, c.want)
		}
	}
	for _, bad := range []string{"", "é", "hyper+x", "a b", "rm -rf"} {
		if got, ok := xdoCombo(bad, 0); ok {
			t.Errorf("xdoCombo(%q) = %q, want rejected", bad, got)
		}
	}
}

func TestTextKeysyms(t *testing.T) {
	got, ok := textKeysyms("Hi, you!\r\n\t~")
	want := []string{"H", "i", "comma", "space", "y", "o", "u", "exclam", "Return", "Tab", "asciitilde"}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("textKeysyms = %v, %v; want %v", got, ok, want)
	}
	for _, s := range []string{"", "café", strings.Repeat("a", 65), "a\x01"} {
		if _, ok := textKeysyms(s); ok {
			t.Errorf("textKeysyms(%q) should fall back to xdotool type", s)
		}
	}
	// Every pipe keysym must be pipe-safe (no spaces, printable ASCII).
	all, _ := textKeysyms(" !\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~")
	if !pipeSafe(all) {
		t.Fatalf("punctuation keysyms not pipe-safe: %v", all)
	}
}

func TestPipeSafe(t *testing.T) {
	if !pipeSafe([]string{"mousemove", "10", "20", "click", "1"}) {
		t.Fatal("plain args rejected")
	}
	for _, args := range [][]string{{""}, {"a b"}, {"a\nb"}, {"é"}, {"x\x7f"}} {
		if pipeSafe(args) {
			t.Errorf("pipeSafe(%q) = true", args)
		}
	}
}

func TestPointClamp(t *testing.T) {
	m := &Manager{}
	for _, c := range []struct {
		x, y   float64
		wx, wy string
	}{
		{10.4, 20.6, "10", "21"},
		{-5, math.NaN(), "0", "0"},
		{5000, math.Inf(1), "1439", "899"},
		{math.Inf(-1), 899.7, "0", "899"},
	} {
		x, y := m.point(c.x, c.y, 1440, 900)
		if x != c.wx || y != c.wy {
			t.Errorf("point(%v,%v) = %s,%s; want %s,%s", c.x, c.y, x, y, c.wx, c.wy)
		}
	}
}

func TestXdoButton(t *testing.T) {
	for in, want := range map[string]string{"left": "1", "": "1", "middle": "2", "right": "3", "back": "8", "forward": "9", "RIGHT": "3"} {
		if got := xdoButton(in); got != want {
			t.Errorf("xdoButton(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestWheelAccumulator(t *testing.T) {
	var w wheelAccumulator
	now := time.Unix(1000, 0)
	if n := w.steps(4, now); n != 1 {
		t.Fatalf("first small delta of a gesture must scroll once, got %d", n)
	}
	if n := w.steps(4, now.Add(10*time.Millisecond)); n != 0 {
		t.Fatalf("tiny follow-up deltas accumulate, got %d", n)
	}
	if n := w.steps(100, now.Add(20*time.Millisecond)); n != 2 {
		t.Fatalf("100px = 2 clicks, got %d", n)
	}
	if n := w.steps(-120, now.Add(30*time.Millisecond)); n != -2 {
		t.Fatalf("direction change: got %d, want -2", n)
	}
	if n := w.steps(-100000, now.Add(40*time.Millisecond)); n != -wheelMaxSteps {
		t.Fatalf("huge delta must cap, got %d", n)
	}
	if n := w.steps(math.NaN(), now); n != 0 {
		t.Fatalf("NaN scrolls %d", n)
	}
	if n := w.steps(4, now.Add(2*time.Second)); n != 1 {
		t.Fatalf("a new gesture after a pause scrolls once, got %d", n)
	}
}

func TestPlanLaunch(t *testing.T) {
	rt := "/rt"
	cases := []struct {
		in   string
		want launchPlan
	}{
		{"chrome", launchPlan{browser: true}},
		{"Chrome https://karpat.cloud", launchPlan{browser: true, url: "https://karpat.cloud"}},
		{"google-chrome --new-window https://a.b/?q=1&x=2", launchPlan{browser: true, url: "https://a.b/?q=1&x=2"}},
		{"terminal", launchPlan{argv: []string{"/rt/bin/karpat-terminal"}}},
		{"files", launchPlan{argv: []string{"/rt/bin/karpat-files"}}},
		{"thunar /tmp", launchPlan{argv: []string{"/rt/bin/karpat-files", "/tmp"}}},
		{"xfce4-terminal || xterm", launchPlan{argv: []string{"/bin/sh", "-c", "xfce4-terminal || xterm"}}},
		{"chrome; rm -rf x", launchPlan{argv: []string{"/bin/sh", "-c", "chrome; rm -rf x"}}},
		{"gimp", launchPlan{argv: []string{"/bin/sh", "-c", "gimp"}}},
	}
	for _, c := range cases {
		if got := planLaunch(rt, c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("planLaunch(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
	if got := planLaunch(rt, "   "); got.browser || got.argv != nil {
		t.Errorf("blank command planned %+v", got)
	}
}

func TestMergeEnv(t *testing.T) {
	got := mergeEnv(
		[]string{"PATH=/bin", "DISPLAY=:0", "WAYLAND_DISPLAY=wayland-0", "HOME=/h", "LANG=C"},
		[]string{"DISPLAY=:90", "LANG=en_US.UTF-8"},
		strippedEnv,
	)
	want := []string{"PATH=/bin", "HOME=/h", "DISPLAY=:90", "LANG=en_US.UTF-8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeEnv = %v, want %v", got, want)
	}
}

func TestShQuote(t *testing.T) {
	in := `it's a "test" $HOME`
	if got := shQuote(in); got != `'it'\''s a "test" $HOME'` {
		t.Fatalf("shQuote = %s", got)
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		out, err := exec.Command(sh, "-c", "printf %s "+shQuote(in)).Output()
		if err != nil || string(out) != in {
			t.Fatalf("shell round trip = %q, %v", out, err)
		}
	}
}

func TestWriteSessionFiles(t *testing.T) {
	rt := t.TempDir()
	cfg := Config{Width: 320, Height: 200, Workspace: "/home/karpat/work space"}
	argv := []string{"/opt/google/chrome/chrome", "--user-data-dir=/var/lib/karpat computer/profile", "--remote-debugging-port=9222"}
	if err := writeSessionFiles(rt, cfg, argv); err != nil {
		t.Fatalf("writeSessionFiles: %v", err)
	}

	for _, name := range []string{"openbox/rc.xml", "openbox/menu.xml"} {
		raw, err := os.ReadFile(filepath.Join(rt, name))
		if err != nil {
			t.Fatal(err)
		}
		dec := xml.NewDecoder(bytes.NewReader(raw))
		for {
			if _, err := dec.Token(); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s is not valid XML: %v", name, err)
			}
		}
	}

	wrapper, err := os.ReadFile(filepath.Join(rt, "bin", "karpat-chrome"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wrapper), `'--user-data-dir=/var/lib/karpat computer/profile'`) || strings.Contains(string(wrapper), "--no-sandbox") {
		t.Fatalf("browser wrapper:\n%s", wrapper)
	}
	for _, exe := range []string{"karpat-chrome", "karpat-terminal", "karpat-files"} {
		st, err := os.Stat(filepath.Join(rt, "bin", exe))
		if err != nil || st.Mode().Perm()&0o111 == 0 {
			t.Fatalf("%s not executable: %v", exe, err)
		}
		if sh, err := exec.LookPath("sh"); err == nil {
			if out, err := exec.Command(sh, "-n", filepath.Join(rt, "bin", exe)).CombinedOutput(); err != nil {
				t.Fatalf("%s has a shell syntax error: %v %s", exe, err, out)
			}
		}
	}
	term, _ := os.ReadFile(filepath.Join(rt, "bin", "karpat-terminal"))
	if !strings.Contains(string(term), shQuote(cfg.Workspace)) {
		t.Fatalf("terminal does not open in the workspace:\n%s", term)
	}

	tint, _ := os.ReadFile(filepath.Join(rt, "tint2rc"))
	for _, want := range []string{"launcher_item_app = " + filepath.Join(rt, "apps", "karpat-chrome.desktop"), "panel_items"} {
		if !strings.Contains(string(tint), want) {
			t.Errorf("tint2rc missing %q", want)
		}
	}
	for _, f := range []string{"theme/Karpat/openbox-3/themerc", "apps/karpat-terminal.desktop", "apps/karpat-files.desktop"} {
		if _, err := os.Stat(filepath.Join(rt, f)); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	matches, _ := filepath.Glob(filepath.Join(rt, "theme/Karpat/openbox-3/*.xbm"))
	if len(matches) == 0 {
		t.Error("no titlebar button bitmaps")
	}

	f, err := os.Open(filepath.Join(rt, wallpaperName(320, 200)))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("wallpaper: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 320 || b.Dy() != 200 {
		t.Fatalf("wallpaper size %v", b)
	}
	// Dark, not black: the carbon gradient sits in the low range.
	r, g, bl, _ := img.At(160, 100).RGBA()
	if lum := (r + g + bl) / 3 >> 8; lum < 8 || lum > 90 {
		t.Fatalf("wallpaper centre luminance %d out of the dark range", lum)
	}
}

func TestXBM(t *testing.T) {
	out := xbm("close", []string{"#..", ".#.", "..#"})
	for _, want := range []string{"#define close_width 3", "#define close_height 3", "0x01", "0x02", "0x04"} {
		if !strings.Contains(out, want) {
			t.Fatalf("xbm missing %q:\n%s", want, out)
		}
	}
}

func TestWriteHomeDefaultsRespectsUserFiles(t *testing.T) {
	home := t.TempDir()
	rt := t.TempDir()
	if err := writeHomeDefaults(home, rt); err != nil {
		t.Fatalf("writeHomeDefaults: %v", err)
	}
	termrc := filepath.Join(home, ".config", "xfce4", "terminal", "terminalrc")
	xfconf := filepath.Join(home, ".config", "xfce4", "xfconf", "xfce-perchannel-xml", "xfce4-terminal.xml")
	gtk := filepath.Join(home, ".config", "gtk-3.0", "settings.ini")
	for _, p := range []string{termrc, xfconf, gtk, filepath.Join(home, ".config", "mimeapps.list"), filepath.Join(home, ".local", "share", "applications", "karpat-chrome.desktop")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("missing default %s", p)
		}
	}
	// The user (or xfce4-terminal itself) rewrote these: never touch them again.
	custom := []byte("[Configuration]\nColorBackground=#ffffff\n")
	if err := os.WriteFile(termrc, custom, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gtk, custom, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeHomeDefaults(home, rt); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{termrc, gtk} {
		if got, _ := os.ReadFile(p); !bytes.Equal(got, custom) {
			t.Fatalf("%s was overwritten:\n%s", p, got)
		}
	}
	// A file still carrying our marker is refreshed.
	if err := os.WriteFile(xfconf, []byte("<!-- "+managedMark+" old -->"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeHomeDefaults(home, rt); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(xfconf); string(got) != terminalXfconf {
		t.Fatal("managed default was not refreshed")
	}
}

func TestReadMJPEGStream(t *testing.T) {
	f1 := []byte{0xFF, 0xD8, 1, 2, 0xFF, 0x00, 3, 0xFF, 0xD9}
	f2 := []byte{0xFF, 0xD8, 9, 9, 9, 0xFF, 0xD9}
	stream := append(append(append([]byte{0x00, 0xFF}, f1...), 0x13, 0x37), f2...)
	for _, chunk := range []int{1, 2, 3, 7, 1 << 10} {
		var got [][]byte
		readMJPEGStream(&chunkReader{data: stream, n: chunk}, func(b []byte) { got = append(got, b) })
		if len(got) != 2 || !bytes.Equal(got[0], f1) || !bytes.Equal(got[1], f2) {
			t.Fatalf("chunk %d: got %d frames %x", chunk, len(got), got)
		}
	}
}

type chunkReader struct {
	data []byte
	n    int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := c.n
	if n > len(p) {
		n = len(p)
	}
	if n > len(c.data) {
		n = len(c.data)
	}
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func TestGrabArgs(t *testing.T) {
	for v := range grabVariants {
		args := grabArgs(":90", 1440, 900, v)
		joined := strings.Join(args, " ")
		for _, want := range []string{"-f x11grab", "-video_size 1440x900", "-i :90", "-c:v mjpeg", "-f image2pipe", "-flush_packets 1"} {
			if !strings.Contains(joined, want) {
				t.Errorf("variant %d missing %q: %s", v, want, joined)
			}
		}
		if args[len(args)-1] != "-" {
			t.Errorf("variant %d must write to stdout", v)
		}
	}
}

func TestPublishFrameDedupes(t *testing.T) {
	m := New(Config{Width: 10, Height: 10})
	m.publishFrame([]byte{0xFF, 0xD8, 1, 0xFF, 0xD9})
	_, seq1, _ := m.LatestFrame()
	m.publishFrame([]byte{0xFF, 0xD8, 1, 0xFF, 0xD9})
	_, seq2, _ := m.LatestFrame()
	m.publishFrame([]byte{0xFF, 0xD8, 2, 0xFF, 0xD9})
	frame, seq3, _ := m.LatestFrame()
	if seq2 != seq1 || seq3 == seq2 || frame[2] != 2 {
		t.Fatalf("seq %d %d %d frame %x", seq1, seq2, seq3, frame)
	}
}
