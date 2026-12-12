package runtimedir

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeCaller makes the test look like it runs inside the logged-in session of
// uid 4242. Paths under /run/user are only compared as text, never opened.
func fakeCaller(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/4242")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/4242/bus")
	t.Setenv("AT_SPI_BUS_ADDRESS", "unix:path=/run/user/4242/at-spi/bus_91")
	t.Setenv("XAUTHORITY", "/run/user/4242/xauth_test")
	t.Setenv("SSH_AUTH_SOCK", "/run/user/4242/gcr/ssh")
	t.Setenv("TMPDIR", t.TempDir())
}

func TestCheckRefusesRunUser(t *testing.T) {
	fakeCaller(t)
	for _, dir := range []string{"/run/user", "/run/user/", "/run/user/4242", "/run/user/7",
		"/run/user/4242/at-spi", "/run/user/../user/4242/xdg", "", "relative/xdg"} {
		if err := Check(dir); !errors.Is(err, ErrUserRuntime) {
			t.Errorf("Check(%q) = %v, want ErrUserRuntime", dir, err)
		}
	}
	for _, dir := range []string{"/run/userx", "/tmp/karpat-desktop-1", t.TempDir()} {
		if err := Check(dir); err != nil {
			t.Errorf("Check(%q) = %v, want nil", dir, err)
		}
	}
}

func TestCheckRefusesCallerRuntimeDir(t *testing.T) {
	caller := t.TempDir() // a caller whose runtime dir is not under /run/user
	t.Setenv("XDG_RUNTIME_DIR", caller)
	link := filepath.Join(t.TempDir(), "karpat-link")
	if err := os.Symlink(caller, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{caller, caller + "/", link} {
		if err := Check(dir); !errors.Is(err, ErrUserRuntime) {
			t.Errorf("Check(%q) = %v, want ErrUserRuntime", dir, err)
		}
	}
}

func TestNewIsFreshPrivateAndRemovable(t *testing.T) {
	fakeCaller(t)
	a, err := New("karpat-desktop")
	if err != nil {
		t.Fatal(err)
	}
	b, err := New("karpat-desktop")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("New returned the same dir twice: %s", a)
	}
	for _, dir := range []string{a, b} {
		if !strings.HasPrefix(dir, os.TempDir()+"/karpat-desktop-") {
			t.Errorf("dir %s not a fresh karpat-desktop-* dir in %s", dir, os.TempDir())
		}
		fi, err := os.Stat(dir)
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Errorf("dir %s: %v, mode %v, want a 0700 dir", dir, err, fi.Mode())
		}
	}
	if err := Remove(a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Errorf("Remove left %s behind (%v)", a, err)
	}
	if _, err := New("desktop"); err == nil {
		t.Error("New accepted a prefix without karpat-")
	}
}

func TestNewNeverUsesRunUserTMPDIR(t *testing.T) {
	fakeCaller(t)
	t.Setenv("TMPDIR", "/run/user/4242") // a TMPDIR inside the user's runtime dir
	dir, err := New("karpat-xvfb")
	if err != nil {
		t.Fatal(err)
	}
	defer Remove(dir)
	if strings.HasPrefix(dir, "/run/user") || !strings.HasPrefix(dir, "/tmp/karpat-xvfb-") {
		t.Fatalf("New = %s, want a dir in /tmp", dir)
	}
}

func TestRemoveRefusesForeignDirs(t *testing.T) {
	fakeCaller(t)
	for _, dir := range []string{"/run/user/4242", "/run/user/4242/karpat-desktop-1"} {
		if err := Remove(dir); !errors.Is(err, ErrUserRuntime) {
			t.Errorf("Remove(%q) = %v, want ErrUserRuntime", dir, err)
		}
	}
	other := filepath.Join(t.TempDir(), "not-ours")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Remove(other); err == nil {
		t.Error("Remove deleted a dir New did not make")
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("foreign dir gone: %v", err)
	}
	if err := Remove(""); err != nil {
		t.Errorf("Remove(\"\") = %v", err)
	}
}

func TestIsolateNeverCarriesCallerSession(t *testing.T) {
	fakeCaller(t)
	rt, err := New("karpat-xvfb")
	if err != nil {
		t.Fatal(err)
	}
	defer Remove(rt)
	env := Isolate(os.Environ(), rt)
	if err := CheckEnv(env); err != nil {
		t.Fatalf("CheckEnv(isolated) = %v", err)
	}
	for _, kv := range env {
		if strings.Contains(kv, "/run/user/") {
			t.Errorf("isolated env still carries %q", kv)
		}
	}
	for _, k := range Keys {
		if got := values(env, k); len(got) != 1 {
			t.Errorf("%s set %d times: %v", k, len(got), got)
		}
	}
	if got := values(env, "XDG_RUNTIME_DIR"); len(got) != 1 || got[0] != rt {
		t.Errorf("XDG_RUNTIME_DIR = %v, want %s", got, rt)
	}
	if got := Scrub([]string{"PATH=/usr/bin", "XAUTHORITY=/run/user/7/xauth", "HOME=/home/a"}); len(got) != 2 || got[1] != "HOME=/home/a" {
		t.Errorf("Scrub kept the wrong variables: %v", got)
	}
}

func TestCheckEnvRefusesSharedSession(t *testing.T) {
	fakeCaller(t)
	rt, err := New("karpat-xvfb")
	if err != nil {
		t.Fatal(err)
	}
	defer Remove(rt)
	private := Isolate(nil, rt)
	with := func(kv ...string) []string { return append(append([]string(nil), private...), kv...) }
	cases := map[string][]string{
		"nil env (inherits everything)": nil,
		"caller's env":                  os.Environ(),
		"no XDG_RUNTIME_DIR":            {"DBUS_SESSION_BUS_ADDRESS=unix:path=" + rt + "/bus", "AT_SPI_BUS_ADDRESS=unix:path=" + rt + "/a"},
		"XDG under /run/user":           with("XDG_RUNTIME_DIR=/run/user/7"),
		"caller's session bus":          with("DBUS_SESSION_BUS_ADDRESS=" + os.Getenv("DBUS_SESSION_BUS_ADDRESS")),
		"caller's AT-SPI bus":           with("AT_SPI_BUS_ADDRESS=" + os.Getenv("AT_SPI_BUS_ADDRESS")),
		"bus under /run/user":           with("DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/7/bus"),
		"empty bus":                     with("AT_SPI_BUS_ADDRESS="),
		"auth file under /run/user":     with("XAUTHORITY=/run/user/4242/xauth_x"),
		"no AT-SPI address":             private[:len(private)-1],
	}
	for name, env := range cases {
		if err := CheckEnv(env); !errors.Is(err, ErrUserRuntime) {
			t.Errorf("%s: CheckEnv = %v, want ErrUserRuntime", name, err)
		}
	}
	if err := CheckEnv(private); err != nil {
		t.Errorf("private env refused: %v", err)
	}
}
