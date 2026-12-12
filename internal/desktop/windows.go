package desktop

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// WindowInfo describes one open top-level X11 window on the Linux desktop.
type WindowInfo struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Class  string `json:"class,omitempty"`
	Active bool   `json:"active"`
}

// ListWindows returns open X11 desktop windows (and which one is focused) via xprop/xdotool.
// Fast (<15ms) and safe to call even if xprop is unavailable (returns nil).
func (m *Manager) ListWindows(ctx context.Context) []WindowInfo {
	if !m.isRunning() {
		return nil
	}
	xprop, err := exec.LookPath("xprop")
	if err != nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	env := m.baseEnv()

	run := func(args ...string) string {
		cmd := exec.CommandContext(cctx, xprop, args...)
		cmd.Env = env
		b, err := cmd.Output()
		if err != nil {
			return ""
		}
		return string(b)
	}

	rootOut := run("-root", "_NET_ACTIVE_WINDOW", "_NET_CLIENT_LIST_STACKING")
	var activeID string
	var ids []string
	for _, line := range strings.Split(rootOut, "\n") {
		if strings.HasPrefix(line, "_NET_ACTIVE_WINDOW") {
			if _, after, ok := strings.Cut(line, "#"); ok {
				activeID = normalizeWinID(after)
			}
		} else if strings.HasPrefix(line, "_NET_CLIENT_LIST_STACKING") {
			if _, after, ok := strings.Cut(line, "#"); ok {
				for _, part := range strings.Split(after, ",") {
					if id := normalizeWinID(part); id != "" && id != "0x0" {
						ids = append(ids, id)
					}
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// Cap to 12 most recent stacking windows for speed.
	if len(ids) > 12 {
		ids = ids[len(ids)-12:]
	}
	out := make([]WindowInfo, 0, len(ids))
	for _, id := range ids {
		info := run("-id", id, "_NET_WM_NAME", "WM_NAME", "WM_CLASS")
		var title, cls string
		for _, line := range strings.Split(info, "\n") {
			if strings.HasPrefix(line, "_NET_WM_NAME") && title == "" {
				title = extractQuoted(line)
			} else if strings.HasPrefix(line, "WM_NAME") && title == "" {
				title = extractQuoted(line)
			} else if strings.HasPrefix(line, "WM_CLASS") {
				cls = extractLastQuoted(line)
			}
		}
		if title == "" && cls == "" {
			continue
		}
		// Skip the tint2 panel itself from agent window lists.
		if strings.EqualFold(cls, "tint2") {
			continue
		}
		out = append(out, WindowInfo{
			ID:     id,
			Title:  title,
			Class:  cls,
			Active: id == activeID,
		})
	}
	return out
}

// IsBrowserFocused reports whether the currently active X11 window is Chrome/Chromium
// (or no non-browser window is focused).
func IsBrowserFocused(wins []WindowInfo) (bool, *WindowInfo) {
	for i := range wins {
		if wins[i].Active {
			c := strings.ToLower(wins[i].Class + " " + wins[i].Title)
			isBrowser := strings.Contains(c, "chrome") || strings.Contains(c, "chromium")
			return isBrowser, &wins[i]
		}
	}
	return true, nil
}

func normalizeWinID(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " ,\t\r\n"); i >= 0 {
		s = s[:i]
	}
	s = strings.ToLower(s)
	if !strings.HasPrefix(s, "0x") {
		return ""
	}
	// Strip leading zeros after 0x so 0x00400003 == 0x400003.
	trimmed := strings.TrimLeft(s[2:], "0")
	if trimmed == "" {
		return "0x0"
	}
	return "0x" + trimmed
}

func extractQuoted(line string) string {
	_, after, ok := strings.Cut(line, "=")
	if !ok {
		return ""
	}
	after = strings.TrimSpace(after)
	if len(after) >= 2 && after[0] == '"' {
		if end := strings.IndexByte(after[1:], '"'); end >= 0 {
			return after[1 : 1+end]
		}
	}
	return ""
}

func extractLastQuoted(line string) string {
	_, after, ok := strings.Cut(line, "=")
	if !ok {
		return ""
	}
	end := strings.LastIndexByte(after, '"')
	if end <= 0 {
		return ""
	}
	start := strings.LastIndexByte(after[:end], '"')
	if start < 0 {
		return ""
	}
	return after[start+1 : end]
}
