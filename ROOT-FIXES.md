# ROOT-FIXES

One entry per root fix: date, issue, root cause, files changed.

## 2026-12-12: desktop mode and the internal Xvfb shared the user's /run/user runtime dir

- **Issue:** a desktop-mode test run (hidden Xvfb + Chrome) at 04:03-04:05 on Vlad's PC started an AT-SPI bus inside
  his real /run/user/1000. It left dead sockets at-spi/bus_91 and bus_97, and RustDesk's server moved onto DISPLAY
  :91/:97. The same would happen on any customer's desktop machine.
- **Root cause:** `desktop.sessionEnv` set its own XDG_RUNTIME_DIR only when none was inherited, so it kept
  /run/user/<uid>. Xvfb (desktop mode and `cdp.startInternalXvfb`) was started with the caller's whole env, and the
  bus addresses were not set explicitly, so the private dbus and its children worked in the user's runtime dir. Other
  inherited variables (XAUTHORITY, ICEAUTHORITY, SSH_AUTH_SOCK, ...) also pointed children into /run/user/<uid>.
- **Fix:** new package `internal/runtimedir`. Every desktop session and every internal Xvfb gets a fresh `os.MkdirTemp`
  dir, mode 0700, never under /run/user, removed on Stop/Close. XDG_RUNTIME_DIR, DBUS_SESSION_BUS_ADDRESS and
  AT_SPI_BUS_ADDRESS are always set to private values, and any inherited variable pointing under /run/user/ is
  dropped. Guard: `runtimedir.CheckEnv` refuses to start any desktop child, the internal Xvfb or Chrome on an X display
  when its env is nil, uses a runtime dir under /run/user/ or the caller's own, reuses the caller's buses, or points
  anything under /run/user/.
- **Files:** internal/runtimedir/runtimedir.go (new), internal/desktop/desktop.go, internal/cdp/extras.go,
  internal/cdp/cdp.go; tests: internal/runtimedir/runtimedir_test.go, internal/desktop/runtime_test.go,
  internal/cdp/xvfb_env_test.go (new).

## 2026-12-12: desktop mode wrote its default browser and terminal configs into the caller's real home

- **Issue:** the same 04:03-04:05 run left ~/.local/share/applications/karpat-chrome.desktop in Vlad's real home,
  registered for http/https and pointing at /tmp/karpat-desktop-1000, which was gone. It also left
  ~/.config/xfce4/ (xfce4-terminal configs, though xfce4-terminal isn't installed there). His own mimeapps.list was
  kept, so in the agent's desktop xdg-open would have opened his google-chrome, not the agent's Chrome.
- **Root cause:** `writeHomeDefaults(cfg.Home, rt)` always wrote into cfg.Home (default: the caller's home, or its
  XDG_CONFIG_HOME / XDG_DATA_HOME), and the desktop's children read that same real config.
- **Fix:** when the daemon's user has a live login session (a session variable is set, or /run/user/<uid> exists),
  desktop mode writes the defaults into rt/home/config and rt/home/data, inside the private runtime dir that is
  removed on Stop. It gives every desktop child, and the Chrome that shares `Env()`, XDG_CONFIG_HOME and
  XDG_DATA_HOME pointing there. A VPS service with no login session keeps writing into its own home, as before.
- **Files:** internal/desktop/privhome.go (new), internal/desktop/look.go (`writeDefaults` split out of
  `writeHomeDefaults`), internal/desktop/desktop.go; test: internal/desktop/privhome_test.go (new, fake HOME).
