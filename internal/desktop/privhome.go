package desktop

import (
	"os"
	"path/filepath"
	"strconv"
)

// userRuntimeRoot is where logind keeps per-user runtime dirs (a var for tests).
var userRuntimeRoot = "/run/user"

// callerHasSession reports whether the daemon's user has a live login session: a
// developer's PC rather than a dedicated VPS account. The desktop's children must
// then never read or write that user's real ~/.config or ~/.local/share.
func callerHasSession() bool {
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "WAYLAND_DISPLAY", "DISPLAY"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	_, err := os.Stat(filepath.Join(userRuntimeRoot, strconv.Itoa(os.Getuid())))
	return err == nil
}

// privateHomeDirs are the session's own XDG config and data dirs, inside rt and
// removed with it on Stop.
func privateHomeDirs(rt string) (cfgDir, dataDir string) {
	return filepath.Join(rt, "home", "config"), filepath.Join(rt, "home", "data")
}

// privateHomeEnv points the desktop's children at those dirs. It is nil on a VPS
// without a login session, which keeps using its own home as before.
func (m *Manager) privateHomeEnv() []string {
	if !m.privHome || m.rt == "" {
		return nil
	}
	cfgDir, dataDir := privateHomeDirs(m.rt)
	return []string{"XDG_CONFIG_HOME=" + cfgDir, "XDG_DATA_HOME=" + dataDir}
}

// writeDesktopDefaults writes the first-run defaults (terminal theme, GTK
// settings, the agent's Chrome as default browser) where the desktop reads them:
// the session's private dirs when the caller has a login session, else cfg.Home
// as before. A desktop-mode test run on a developer PC once left a
// karpat-chrome.desktop for http/https in the real ~/.local/share/applications,
// pointing at a runtime dir that was gone (ROOT-FIXES.md, 2026-12-12).
func (m *Manager) writeDesktopDefaults(rt string) error {
	if !m.privHome {
		return writeHomeDefaults(m.cfg.Home, rt)
	}
	cfgDir, dataDir := privateHomeDirs(rt)
	return writeDefaults(cfgDir, dataDir, rt)
}
