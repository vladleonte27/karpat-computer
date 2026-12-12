package desktop

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"karpat.cloud/karpat-computer/internal/runtimedir"
)

// fakeUserSession makes the test look like it runs inside the logged-in session
// of uid 4242. Paths under /run/user are only compared as text, never opened.
func fakeUserSession(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/4242")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/4242/bus")
	t.Setenv("AT_SPI_BUS_ADDRESS", "unix:path=/run/user/4242/at-spi/bus_91")
	t.Setenv("XAUTHORITY", "/run/user/4242/xauth_test")
	t.Setenv("SSH_AUTH_SOCK", "/run/user/4242/gcr/ssh")
	t.Setenv("TMPDIR", t.TempDir())
}

func envValues(env []string, key string) []string {
	var out []string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			out = append(out, v)
		}
	}
	return out
}

func TestSessionEnvNeverCarriesCallerRuntimeDir(t *testing.T) {
	for name, callerDir := range map[string]string{
		"caller under /run/user": "/run/user/4242",
		"caller dir exists":      "", // a real dir: the case the old code inherited
	} {
		t.Run(name, func(t *testing.T) {
			fakeUserSession(t)
			if callerDir == "" {
				callerDir = t.TempDir()
			}
			t.Setenv("XDG_RUNTIME_DIR", callerDir)
			m := New(Config{Enabled: true, Home: t.TempDir()})
			rt, err := runtimeDir()
			if err != nil {
				t.Fatal(err)
			}
			m.rt = rt
			defer m.stopLocked()
			xdg := filepath.Join(rt, "xdg")
			for _, bus := range []string{"", "unix:path=" + filepath.Join(rt, "bus")} {
				m.env = m.sessionEnv(":95", bus)
				env := m.baseEnvLocked() // what every desktop child gets
				if err := runtimedir.CheckEnv(env); err != nil {
					t.Fatalf("bus %q: CheckEnv = %v", bus, err)
				}
				for _, kv := range env {
					if strings.Contains(kv, "/run/user/") || strings.Contains(kv, "="+callerDir) {
						t.Errorf("bus %q: child env carries %q", bus, kv)
					}
				}
				if got := envValues(env, "XDG_RUNTIME_DIR"); len(got) != 1 || got[0] != xdg {
					t.Errorf("bus %q: XDG_RUNTIME_DIR = %v, want [%s]", bus, got, xdg)
				}
				got := envValues(env, "DBUS_SESSION_BUS_ADDRESS")
				if len(got) != 1 || (bus != "" && got[0] != bus) || !strings.HasPrefix(got[0], "unix:path="+rt+"/") {
					t.Errorf("bus %q: DBUS_SESSION_BUS_ADDRESS = %v", bus, got)
				}
				if got := envValues(env, "AT_SPI_BUS_ADDRESS"); len(got) != 1 || !strings.HasPrefix(got[0], "unix:path="+rt+"/") {
					t.Errorf("bus %q: AT_SPI_BUS_ADDRESS = %v", bus, got)
				}
			}
		})
	}
}

func TestSpawnRefusesSharedRuntime(t *testing.T) {
	fakeUserSession(t)
	rt, err := runtimeDir()
	if err != nil {
		t.Fatal(err)
	}
	defer runtimedir.Remove(rt)
	bin := filepath.Join(t.TempDir(), "never-started")
	isolated := runtimedir.Isolate(os.Environ(), filepath.Join(rt, "xdg"))
	for name, env := range map[string][]string{
		"nil env (inherits the caller)": nil,
		"caller's env":                  os.Environ(),
		"caller's session bus":          append(isolated[:len(isolated):len(isolated)], "DBUS_SESSION_BUS_ADDRESS="+os.Getenv("DBUS_SESSION_BUS_ADDRESS")),
	} {
		if p, err := spawn(env, bin); p != nil || !errors.Is(err, runtimedir.ErrUserRuntime) {
			t.Errorf("%s: spawn = %v, %v; want refused with ErrUserRuntime", name, p, err)
		}
	}
	// A private env passes the guard; only the missing binary stops it.
	if p, err := spawn(isolated, bin); p != nil || err == nil || errors.Is(err, runtimedir.ErrUserRuntime) {
		t.Errorf("private env: spawn = %v, %v; want only an exec error", p, err)
	}
}

func TestRuntimeDirFreshPrivateAndRemovedOnStop(t *testing.T) {
	fakeUserSession(t)
	a, err := runtimeDir()
	if err != nil {
		t.Fatal(err)
	}
	b, err := runtimeDir()
	if err != nil {
		t.Fatal(err)
	}
	defer runtimedir.Remove(b)
	if a == b {
		t.Fatalf("runtimeDir reused %s", a)
	}
	for _, dir := range []string{a, filepath.Join(a, "xdg")} {
		if strings.HasPrefix(dir, "/run/user") || !strings.HasPrefix(dir, os.TempDir()+"/") {
			t.Errorf("runtime dir %s is not in %s", dir, os.TempDir())
		}
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, want mode 0700", dir, err)
		}
	}
	m := New(Config{Enabled: true, Home: t.TempDir()})
	m.rt = a
	m.stopLocked()
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Errorf("Stop left the runtime dir %s behind (%v)", a, err)
	}
	if m.rt != "" {
		t.Errorf("m.rt = %q after Stop", m.rt)
	}
}
