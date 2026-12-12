package desktop

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeHome points HOME, XDG_CONFIG_HOME and XDG_DATA_HOME at a temp dir that
// stands in for the caller's real home.
func fakeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	return home
}

// noSession makes the test look like a VPS service: no session variables and no
// /run/user/<uid>.
func noSession(t *testing.T) {
	t.Helper()
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "AT_SPI_BUS_ADDRESS", "WAYLAND_DISPLAY", "DISPLAY"} {
		t.Setenv(k, "")
	}
	t.Setenv("TMPDIR", t.TempDir())
	old := userRuntimeRoot
	userRuntimeRoot = t.TempDir()
	t.Cleanup(func() { userRuntimeRoot = old })
}

func treeOf(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != dir {
			out = append(out, strings.TrimPrefix(p, dir+"/"))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mustContain(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("missing %s: %v", path, err)
	}
	if !strings.Contains(string(b), want) {
		t.Fatalf("%s lacks %q:\n%s", path, want, b)
	}
}

func TestDesktopDefaultsStayOutOfCallersHome(t *testing.T) {
	fakeUserSession(t)
	home := fakeHome(t)
	m := New(Config{Enabled: true}) // Home defaults to the caller's home
	if m.cfg.Home != home {
		t.Fatalf("cfg.Home = %q, want the fake home %q", m.cfg.Home, home)
	}
	rt, err := runtimeDir()
	if err != nil {
		t.Fatal(err)
	}
	m.rt = rt
	m.privHome = callerHasSession() // as Start does
	if !m.privHome {
		t.Fatal("a caller with a login session must get private XDG dirs")
	}
	if err := m.writeDesktopDefaults(rt); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, home); len(got) != 0 {
		t.Fatalf("desktop defaults were written into the caller's home: %v", got)
	}
	cfgDir, dataDir := privateHomeDirs(rt)
	mustContain(t, filepath.Join(cfgDir, "mimeapps.list"), "x-scheme-handler/https=karpat-chrome.desktop")
	mustContain(t, filepath.Join(dataDir, "applications", "karpat-chrome.desktop"),
		`Exec="`+filepath.Join(rt, "bin", "karpat-chrome")+`"`)
	mustContain(t, filepath.Join(cfgDir, "xfce4", "terminal", "terminalrc"), managedMark)

	// Every desktop child, and the Chrome that shares Env, reads the private dirs.
	m.env = m.sessionEnv(":95", "")
	for name, env := range map[string][]string{"child": m.baseEnvLocked(), "session": m.env} {
		for key, want := range map[string]string{"XDG_CONFIG_HOME": cfgDir, "XDG_DATA_HOME": dataDir} {
			if got := envValues(env, key); len(got) != 1 || got[0] != want {
				t.Fatalf("%s env %s = %v, want [%s]", name, key, got, want)
			}
		}
	}
	m.stopLocked()
	if _, err := os.Stat(rt); !os.IsNotExist(err) {
		t.Fatalf("private dirs outlived Stop: %v", err)
	}
	if got := treeOf(t, home); len(got) != 0 {
		t.Fatalf("caller's home changed: %v", got)
	}
}

func TestDesktopDefaultsWithoutSessionUseHomeAsBefore(t *testing.T) {
	noSession(t)
	home := fakeHome(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	m := New(Config{Enabled: true})
	rt, err := runtimeDir()
	if err != nil {
		t.Fatal(err)
	}
	m.rt = rt
	defer m.stopLocked()
	m.privHome = callerHasSession()
	if m.privHome {
		t.Fatal("a VPS service without a login session must keep its home defaults")
	}
	if err := m.writeDesktopDefaults(rt); err != nil {
		t.Fatal(err)
	}
	mustContain(t, filepath.Join(home, ".config", "mimeapps.list"), "karpat-chrome.desktop")
	mustContain(t, filepath.Join(home, ".local", "share", "applications", "karpat-chrome.desktop"),
		filepath.Join(rt, "bin", "karpat-chrome"))
	env := m.sessionEnv(":95", "")
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		if got := envValues(env, key); len(got) != 0 {
			t.Fatalf("VPS session env sets %s=%v", key, got)
		}
	}
}

func TestCallerHasSession(t *testing.T) {
	noSession(t)
	if callerHasSession() {
		t.Fatal("no session variables and no /run/user/<uid>: want false")
	}
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "WAYLAND_DISPLAY", "DISPLAY"} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, "x")
			if !callerHasSession() {
				t.Fatalf("%s set: want true", k)
			}
		})
	}
	// A daemon started as a service of a user who is logged in elsewhere.
	if err := os.Mkdir(filepath.Join(userRuntimeRoot, strconv.Itoa(os.Getuid())), 0o700); err != nil {
		t.Fatal(err)
	}
	if !callerHasSession() {
		t.Fatal("/run/user/<uid> exists: want true")
	}
}
