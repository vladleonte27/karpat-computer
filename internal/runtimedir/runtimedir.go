// Package runtimedir gives every Xvfb session (desktop mode and the browser's
// internal Xvfb) its own XDG runtime dir and keeps it off the user's session.
//
// A child that inherits the caller's XDG_RUNTIME_DIR (/run/user/<uid>) or its
// session/AT-SPI bus addresses joins the user's real desktop session: a private
// dbus-daemon then starts an accessibility bus in /run/user/<uid>/at-spi, and
// desktop services there can follow it onto the hidden display. So the session
// always gets a fresh 0700 dir from os.MkdirTemp, outside /run/user, and every
// bus variable is set explicitly to a private address.
package runtimedir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrUserRuntime is returned when a dir or env would share the user's session.
var ErrUserRuntime = errors.New("would share the user's session runtime")

// userRuntimeRoot holds the per-user runtime dirs of logged-in sessions.
const userRuntimeRoot = "/run/user"

// namePrefix marks dirs this package made; Remove deletes nothing else.
const namePrefix = "karpat-"

// busKeys are the variables that point a process at a D-Bus. They are always
// set explicitly, so no child falls back to the user's bus.
var busKeys = []string{"DBUS_SESSION_BUS_ADDRESS", "AT_SPI_BUS_ADDRESS"}

// Keys are every variable Env sets; Isolate drops inherited copies of them.
var Keys = append([]string{"XDG_RUNTIME_DIR"}, busKeys...)

// New creates a fresh private runtime dir named "<prefix>-*" (prefix must start
// with "karpat-"), mode 0700, outside /run/user. Remove deletes it.
func New(prefix string) (string, error) {
	if !strings.HasPrefix(prefix, namePrefix) {
		return "", fmt.Errorf("runtime dir prefix %q must start with %q", prefix, namePrefix)
	}
	base := os.TempDir()
	if Check(base) != nil {
		base = "/tmp" // $TMPDIR points into the user's runtime dir
	}
	dir, err := os.MkdirTemp(base, prefix+"-*")
	if err != nil {
		return "", fmt.Errorf("runtime dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.Remove(dir)
		return "", fmt.Errorf("runtime dir: %w", err)
	}
	if err := Check(dir); err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	return dir, nil
}

// Check refuses a runtime dir that is /run/user or under it (also after
// resolving symlinks), or that is the caller's own XDG_RUNTIME_DIR.
func Check(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("%w: runtime dir %q is not an absolute path", ErrUserRuntime, dir)
	}
	// The text is checked first, so a path under /run/user is refused without
	// ever being opened; symlinks are resolved only for a path that passed.
	clean := filepath.Clean(dir)
	if err := checkPath(dir, clean); err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(clean); err == nil && real != clean {
		return checkPath(dir, real)
	}
	return nil
}

// checkPath applies Check's rules to one cleaned path p (dir is for the message).
func checkPath(dir, p string) error {
	if p == userRuntimeRoot || strings.HasPrefix(p, userRuntimeRoot+"/") {
		return fmt.Errorf("%w: runtime dir %s is under %s/", ErrUserRuntime, dir, userRuntimeRoot)
	}
	caller := os.Getenv("XDG_RUNTIME_DIR") // compared as text, never opened
	if caller != "" && filepath.IsAbs(caller) && p == filepath.Clean(caller) {
		return fmt.Errorf("%w: runtime dir %s is the caller's XDG_RUNTIME_DIR", ErrUserRuntime, dir)
	}
	return nil
}

// Env returns the runtime and bus variables for a session whose runtime dir is
// dir. busAddr is the session's private bus; when it is empty the session bus
// points at an unused socket in dir, so nothing falls back to the user's bus.
// The AT-SPI bus always points at an unused socket in dir.
func Env(dir, busAddr string) []string {
	if busAddr == "" {
		busAddr = "unix:path=" + filepath.Join(dir, "bus")
	}
	return []string{
		"XDG_RUNTIME_DIR=" + dir,
		"DBUS_SESSION_BUS_ADDRESS=" + busAddr,
		"AT_SPI_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "at-spi", "bus"),
	}
}

// Isolate returns Scrub(base) without any inherited runtime or bus variable,
// plus Env(dir, "").
func Isolate(base []string, dir string) []string {
	drop := map[string]bool{}
	for _, k := range Keys {
		drop[k] = true
	}
	out := make([]string, 0, len(base)+len(Keys))
	for _, kv := range Scrub(base) {
		if k, _, ok := strings.Cut(kv, "="); ok && drop[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, Env(dir, "")...)
}

// Scrub returns env without any variable whose value points into a user's
// session runtime dir (/run/user/<uid>/...): the live session's sockets and auth
// files, such as XAUTHORITY, ICEAUTHORITY, SSH_AUTH_SOCK or the session bus.
func Scrub(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if _, v, ok := strings.Cut(kv, "="); ok && intoUserRuntime(v) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// intoUserRuntime reports whether a variable's value refers to a path under /run/user/.
func intoUserRuntime(v string) bool {
	return strings.Contains(v, userRuntimeRoot+"/")
}

// CheckEnv refuses an environment for a session child unless it sets
// XDG_RUNTIME_DIR to a dir that passes Check, sets both bus addresses to
// something other than the caller's own values, and no variable points under
// /run/user/. A nil env is refused: exec would hand the child the caller's
// environment.
func CheckEnv(env []string) error {
	if env == nil {
		return fmt.Errorf("%w: empty env would inherit the caller's session", ErrUserRuntime)
	}
	dirs := values(env, "XDG_RUNTIME_DIR")
	if len(dirs) == 0 {
		return fmt.Errorf("%w: XDG_RUNTIME_DIR is not set", ErrUserRuntime)
	}
	for _, d := range dirs {
		if err := Check(d); err != nil {
			return err
		}
	}
	for _, k := range busKeys {
		vs := values(env, k)
		if len(vs) == 0 {
			return fmt.Errorf("%w: %s is not set (it would fall back to the user's bus)", ErrUserRuntime, k)
		}
		caller := os.Getenv(k)
		for _, v := range vs {
			switch {
			case v == "":
				return fmt.Errorf("%w: %s is empty", ErrUserRuntime, k)
			case caller != "" && v == caller:
				return fmt.Errorf("%w: %s is the caller's own bus", ErrUserRuntime, k)
			case intoUserRuntime(v):
				return fmt.Errorf("%w: %s=%s is under %s/", ErrUserRuntime, k, v, userRuntimeRoot)
			}
		}
	}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && intoUserRuntime(v) {
			return fmt.Errorf("%w: %s=%s points into %s/", ErrUserRuntime, k, v, userRuntimeRoot)
		}
	}
	return nil
}

// Remove deletes a runtime dir made by New. It refuses any dir that fails
// Check or was not made by New, so it can never delete the user's runtime dir.
func Remove(dir string) error {
	if dir == "" {
		return nil
	}
	if err := Check(dir); err != nil {
		return err
	}
	if !strings.HasPrefix(filepath.Base(dir), namePrefix) {
		return fmt.Errorf("refusing to remove %s: not a karpat runtime dir", dir)
	}
	return os.RemoveAll(dir)
}

// values returns every value of key in env, in order.
func values(env []string, key string) []string {
	var out []string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			out = append(out, v)
		}
	}
	return out
}
