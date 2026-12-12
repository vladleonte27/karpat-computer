package cdp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"karpat.cloud/karpat-computer/internal/runtimedir"
)

// fakeCallerSession makes the test look like it runs inside the logged-in
// session of uid 4242. Paths under /run/user are only compared as text.
func fakeCallerSession(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/4242")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/4242/bus")
	t.Setenv("AT_SPI_BUS_ADDRESS", "unix:path=/run/user/4242/at-spi/bus_91")
	t.Setenv("XAUTHORITY", "/run/user/4242/xauth_test")
	t.Setenv("SSH_AUTH_SOCK", "/run/user/4242/gcr/ssh")
	t.Setenv("TMPDIR", t.TempDir())
}

func assertPrivateEnv(t *testing.T, name string, env []string) {
	t.Helper()
	if err := runtimedir.CheckEnv(env); err != nil {
		t.Errorf("%s: CheckEnv = %v", name, err)
	}
	for _, kv := range env {
		if strings.Contains(kv, "/run/user/") {
			t.Errorf("%s: chrome env carries %q", name, kv)
		}
	}
}

func TestInternalXvfbChromeEnvIsPrivate(t *testing.T) {
	fakeCallerSession(t)
	rt, err := runtimedir.New("karpat-xvfb")
	if err != nil {
		t.Fatal(err)
	}
	defer runtimedir.Remove(rt)
	// What Start gives Chrome on its own internal Xvfb.
	env := privateChromeEnv(Config{}, ":95", rt)
	assertPrivateEnv(t, "internal Xvfb", env)
	if !contains(env, "DISPLAY=:95") || !contains(env, "XDG_RUNTIME_DIR="+rt) {
		t.Errorf("env lacks DISPLAY=:95 or XDG_RUNTIME_DIR=%s", rt)
	}
	// What Start gives Chrome on the desktop session's display (ExtraEnv = desktop Env()).
	desk := runtimedir.Env(filepath.Join(rt, "xdg"), "unix:path="+filepath.Join(rt, "bus"))
	assertPrivateEnv(t, "desktop session", privateChromeEnv(Config{ExtraEnv: desk}, ":95", ""))
	// Headless Chrome (no display) keeps inheriting, as before.
	if env := privateChromeEnv(Config{}, "", ""); env != nil {
		t.Errorf("headless env = %d vars, want nil (inherit)", len(env))
	}
}

func TestLaunchRefusesSharedRuntime(t *testing.T) {
	fakeCallerSession(t)
	rt, err := runtimedir.New("karpat-xvfb")
	if err != nil {
		t.Fatal(err)
	}
	defer runtimedir.Remove(rt)
	isolated := runtimedir.Isolate(os.Environ(), rt)
	for name, env := range map[string][]string{
		"caller's env":         os.Environ(),
		"caller's session bus": append(isolated[:len(isolated):len(isolated)], "DBUS_SESSION_BUS_ADDRESS="+os.Getenv("DBUS_SESSION_BUS_ADDRESS")),
		"caller's AT-SPI bus":  append(isolated[:len(isolated):len(isolated)], "AT_SPI_BUS_ADDRESS="+os.Getenv("AT_SPI_BUS_ADDRESS")),
	} {
		b := &Browser{env: env, chromeBin: filepath.Join(t.TempDir(), "never-started"), cfg: Config{ProfileDir: t.TempDir()}}
		if p, err := b.launch("about:blank"); p != nil || !errors.Is(err, runtimedir.ErrUserRuntime) {
			t.Errorf("%s: launch = %v, %v; want refused with ErrUserRuntime", name, p, err)
		}
	}
}

func TestStartInternalXvfbCleansUpOnFailure(t *testing.T) {
	fakeCallerSession(t)
	// A missing binary: nothing starts, and the private runtime dir must not leak.
	disp, rt, c, err := startInternalXvfb(filepath.Join(t.TempDir(), "no-such-Xvfb"), 800, 600)
	if err == nil || c != nil || rt != "" || disp != "" {
		t.Fatalf("startInternalXvfb = %q, %q, %v, %v; want an error", disp, rt, c, err)
	}
	left, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("runtime dir leaked into %s: %v", os.TempDir(), left)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
