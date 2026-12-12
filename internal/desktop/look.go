package desktop

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The desktop look: a dark flat Openbox theme, a floating centred tint2 dock,
// launchers that open the agent's own browser / a terminal and file manager in
// the workspace, a dark xfce4-terminal profile and a carbon wallpaper.

const (
	uiFont   = "Inter,DejaVu Sans"
	termFont = "Monospace 11"

	// managedMark tags first-run defaults we may refresh. xfce4-terminal drops
	// comments when it saves its own settings, so a file the user customised is
	// never overwritten again.
	managedMark = "karpat-computer default"
)

// writeSessionFiles writes the per-session configs, launchers and wallpaper into rt.
func writeSessionFiles(rt string, cfg Config, browserArgv []string) error {
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	bin := filepath.Join(rt, "bin")
	note(os.MkdirAll(bin, 0o755))
	note(writeBrowserWrapper(rt, browserArgv))
	note(writeFileAtomic(filepath.Join(bin, "karpat-terminal"), []byte(terminalScript(cfg.Workspace)), 0o755))
	note(writeFileAtomic(filepath.Join(bin, "karpat-files"), []byte(filesScript(cfg.Workspace)), 0o755))

	apps := filepath.Join(rt, "apps")
	note(os.MkdirAll(apps, 0o755))
	for _, l := range launchers(rt) {
		note(writeFileAtomic(filepath.Join(apps, l.id+".desktop"), []byte(l.desktopEntry()), 0o644))
	}

	ob := filepath.Join(rt, "openbox")
	theme := filepath.Join(rt, "theme", "Karpat")
	note(os.MkdirAll(ob, 0o755))
	note(os.MkdirAll(filepath.Join(theme, "openbox-3"), 0o755))
	note(writeFileAtomic(filepath.Join(ob, "rc.xml"), []byte(openboxRC(rt, theme)), 0o644))
	note(writeFileAtomic(filepath.Join(ob, "menu.xml"), []byte(openboxMenu(rt)), 0o644))
	note(writeFileAtomic(filepath.Join(theme, "openbox-3", "themerc"), []byte(openboxThemerc), 0o644))
	for name, rows := range openboxButtons {
		note(writeFileAtomic(filepath.Join(theme, "openbox-3", name+".xbm"), []byte(xbm(name, rows)), 0o644))
	}

	note(writeFileAtomic(filepath.Join(rt, "tint2rc"), []byte(tint2RC(rt)), 0o644))

	wp := filepath.Join(rt, wallpaperName(cfg.Width, cfg.Height))
	if _, err := os.Stat(wp); err != nil {
		var buf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := enc.Encode(&buf, renderWallpaper(cfg.Width, cfg.Height)); err == nil {
			note(writeFileAtomic(wp, buf.Bytes(), 0o644))
		} else {
			note(err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("session files: %s", strings.Join(errs, "; "))
	}
	return nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".karpat-tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// shQuote quotes s for a POSIX shell.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// writeBrowserWrapper writes rt/bin/karpat-chrome. With the agent's launch
// command, Chrome's single-instance handoff turns every click on the dock (and
// every $BROWSER call) into a window or tab of the browser the agent drives.
func writeBrowserWrapper(rt string, argv []string) error {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# karpat-computer: opens the browser the agent drives (same profile, same DevTools port).\n")
	b.WriteString("# Websites keep their own colour scheme; only the desktop chrome is dark.\nunset GTK_THEME\n")
	if len(argv) > 0 {
		b.WriteString("exec")
		for _, a := range argv {
			b.WriteString(" " + shQuote(a))
		}
		b.WriteString(" \"$@\"\n")
	} else {
		b.WriteString(`for b in google-chrome-stable google-chrome chromium chromium-browser; do
	if command -v "$b" >/dev/null 2>&1; then
		if [ "$(id -u)" = 0 ]; then exec "$b" --no-sandbox "$@"; fi
		exec "$b" "$@"
	fi
done
echo "karpat-chrome: no Chrome or Chromium installed" >&2
exit 127
`)
	}
	dir := filepath.Join(rt, "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, "karpat-chrome"), []byte(b.String()), 0o755)
}

func terminalScript(workspace string) string {
	return "#!/bin/sh\n# karpat-computer: a terminal in the workspace.\nws=" + shQuote(workspace) + `
if [ -n "$ws" ] && [ -d "$ws" ]; then cd "$ws" || cd "$HOME"; else cd "$HOME"; fi
if command -v xfce4-terminal >/dev/null 2>&1; then
	exec xfce4-terminal --working-directory="$PWD" "$@"
fi
if command -v x-terminal-emulator >/dev/null 2>&1; then exec x-terminal-emulator "$@"; fi
exec xterm "$@"
`
}

func filesScript(workspace string) string {
	return "#!/bin/sh\n# karpat-computer: the file manager, in the workspace unless given paths.\nws=" + shQuote(workspace) + `
if [ -z "$ws" ] || [ ! -d "$ws" ]; then ws="$HOME"; fi
if [ "$#" -eq 0 ]; then set -- "$ws"; fi
for fm in thunar pcmanfm nautilus; do
	if command -v "$fm" >/dev/null 2>&1; then exec "$fm" "$@"; fi
done
exec xdg-open "$1"
`
}

type launcher struct {
	id, name, comment, exec, icon, wmClass string
}

func launchers(rt string) []launcher {
	bin := filepath.Join(rt, "bin")
	return []launcher{
		{"karpat-chrome", "Chrome", "Web browser", filepath.Join(bin, "karpat-chrome"),
			desktopIcon([]string{"google-chrome", "google-chrome-beta", "chromium", "chromium-browser", "chromium_chromium"}, "google-chrome"), "Google-chrome"},
		{"karpat-terminal", "Terminal", "Shell in the workspace", filepath.Join(bin, "karpat-terminal"),
			desktopIcon([]string{"xfce4-terminal", "org.xfce.terminal", "xterm"}, "utilities-terminal"), "Xfce4-terminal"},
		{"karpat-files", "Files", "Browse the workspace", filepath.Join(bin, "karpat-files"),
			desktopIcon([]string{"thunar", "Thunar", "org.xfce.thunar", "pcmanfm"}, "system-file-manager"), "Thunar"},
	}
}

func (l launcher) desktopEntry() string {
	return fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=%s
Comment=%s
Exec="%s"
Icon=%s
Terminal=false
StartupNotify=false
StartupWMClass=%s
`, l.name, l.comment, l.exec, l.icon, l.wmClass)
}

var applicationDirs = []string{"/usr/share/applications", "/usr/local/share/applications", "/var/lib/snapd/desktop/applications"}

// desktopIcon returns the Icon= of the first installed .desktop file among ids.
func desktopIcon(ids []string, fallback string) string {
	for _, id := range ids {
		for _, dir := range applicationDirs {
			if icon := readDesktopKey(filepath.Join(dir, id+".desktop"), "Icon"); icon != "" {
				return icon
			}
		}
	}
	return fallback
}

// readDesktopKey reads key from the [Desktop Entry] group of a .desktop file.
func readDesktopKey(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	inEntry := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			inEntry = line == "[Desktop Entry]"
			continue
		}
		if inEntry && strings.HasPrefix(line, key+"=") {
			return strings.TrimSpace(strings.TrimPrefix(line, key+"="))
		}
	}
	return ""
}

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func execCmd(path string) string { return xmlText(`"` + path + `"`) }

// openboxRC is the window manager config: click to focus, new windows centred,
// one desktop, Windows-like keys (Alt+Tab, Alt+F4, Super+arrows), a right-click menu.
func openboxRC(rt, theme string) string {
	bin := filepath.Join(rt, "bin")
	font := func(place, weight string, size int) string {
		return fmt.Sprintf(`    <font place="%s"><name>%s</name><size>%d</size><weight>%s</weight><slant>Normal</slant></font>
`, place, uiFont, size, weight)
	}
	snap := func(key, x, y, w, h string) string {
		return fmt.Sprintf(`    <keybind key="%s">
      <action name="UnmaximizeFull"/>
      <action name="MoveResizeTo"><x>%s</x><y>%s</y><width>%s</width><height>%s</height></action>
    </keybind>
`, key, x, y, w, h)
	}
	focusRaise := `<action name="Focus"/><action name="Raise"/>`
	resize := func(ctx, edge string) string {
		return fmt.Sprintf(`    <context name="%s">
      <mousebind button="Left" action="Press">%s</mousebind>
      <mousebind button="Left" action="Drag"><action name="Resize"><edge>%s</edge></action></mousebind>
    </context>
`, ctx, focusRaise, edge)
	}
	button := func(ctx, action string) string {
		return fmt.Sprintf(`    <context name="%s">
      <mousebind button="Left" action="Press">%s<action name="Unshade"/></mousebind>
      <mousebind button="Left" action="Click"><action name="%s"/></mousebind>
    </context>
`, ctx, focusRaise, action)
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!-- Generated by karpat-computer on every start. -->
<openbox_config xmlns="http://openbox.org/3.4/rc" xmlns:xi="http://www.w3.org/2001/XInclude">
  <resistance><strength>10</strength><screen_edge_strength>20</screen_edge_strength></resistance>
  <focus>
    <focusNew>yes</focusNew>
    <followMouse>no</followMouse>
    <focusLast>yes</focusLast>
    <underMouse>no</underMouse>
    <focusDelay>200</focusDelay>
    <raiseOnFocus>no</raiseOnFocus>
  </focus>
  <placement>
    <policy>Smart</policy>
    <center>yes</center>
    <monitor>Primary</monitor>
    <primaryMonitor>1</primaryMonitor>
  </placement>
  <theme>
    <name>` + xmlText(theme) + `</name>
    <titleLayout>NLIMC</titleLayout>
    <keepBorder>yes</keepBorder>
    <animateIconify>no</animateIconify>
`)
	b.WriteString(font("ActiveWindow", "Bold", 10))
	b.WriteString(font("InactiveWindow", "Normal", 10))
	b.WriteString(font("MenuHeader", "Bold", 10))
	b.WriteString(font("MenuItem", "Normal", 10))
	b.WriteString(font("ActiveOnScreenDisplay", "Bold", 10))
	b.WriteString(font("InactiveOnScreenDisplay", "Normal", 10))
	b.WriteString(`  </theme>
  <desktops>
    <number>1</number>
    <firstdesk>1</firstdesk>
    <names><name>Karpat</name></names>
    <popupTime>0</popupTime>
  </desktops>
  <resize><drawContents>yes</drawContents><popupShow>Never</popupShow></resize>
  <margins><top>0</top><bottom>0</bottom><left>0</left><right>0</right></margins>
  <keyboard>
    <chainQuitKey>C-g</chainQuitKey>
    <keybind key="A-F4"><action name="Close"/></keybind>
    <keybind key="A-Tab">
      <action name="NextWindow"><finalactions><action name="Focus"/><action name="Raise"/><action name="Unshade"/></finalactions></action>
    </keybind>
    <keybind key="A-S-Tab">
      <action name="PreviousWindow"><finalactions><action name="Focus"/><action name="Raise"/><action name="Unshade"/></finalactions></action>
    </keybind>
    <keybind key="W-Up"><action name="Maximize"/></keybind>
    <keybind key="W-Down"><action name="UnmaximizeFull"/></keybind>
    <keybind key="W-d"><action name="ToggleShowDesktop"/></keybind>
`)
	b.WriteString(snap("W-Left", "0", "0", "50%", "100%"))
	b.WriteString(snap("W-Right", "-0", "0", "50%", "100%"))
	b.WriteString(`    <keybind key="C-A-t"><action name="Execute"><command>` + execCmd(filepath.Join(bin, "karpat-terminal")) + `</command></action></keybind>
    <keybind key="W-e"><action name="Execute"><command>` + execCmd(filepath.Join(bin, "karpat-files")) + `</command></action></keybind>
    <keybind key="W-b"><action name="Execute"><command>` + execCmd(filepath.Join(bin, "karpat-chrome")) + `</command></action></keybind>
  </keyboard>
  <mouse>
    <dragThreshold>4</dragThreshold>
    <doubleClickTime>400</doubleClickTime>
    <screenEdgeWarpTime>0</screenEdgeWarpTime>
    <screenEdgeWarpMouse>false</screenEdgeWarpMouse>
    <context name="Frame">
      <mousebind button="A-Left" action="Press">` + focusRaise + `</mousebind>
      <mousebind button="A-Left" action="Drag"><action name="Move"/></mousebind>
      <mousebind button="A-Right" action="Press">` + focusRaise + `</mousebind>
      <mousebind button="A-Right" action="Drag"><action name="Resize"/></mousebind>
    </context>
    <context name="Titlebar">
      <mousebind button="Left" action="Drag"><action name="Move"/></mousebind>
      <mousebind button="Left" action="DoubleClick"><action name="ToggleMaximize"/></mousebind>
    </context>
    <context name="Titlebar Top Right Bottom Left TLCorner TRCorner BRCorner BLCorner">
      <mousebind button="Left" action="Press">` + focusRaise + `<action name="Unshade"/></mousebind>
      <mousebind button="Middle" action="Press"><action name="Lower"/><action name="FocusToBottom"/><action name="Unfocus"/></mousebind>
      <mousebind button="Right" action="Press">` + focusRaise + `<action name="ShowMenu"><menu>client-menu</menu></action></mousebind>
    </context>
`)
	b.WriteString(resize("Top", "top"))
	b.WriteString(resize("Bottom", "bottom"))
	b.WriteString(resize("Left", "left"))
	b.WriteString(resize("Right", "right"))
	b.WriteString(resize("TLCorner", "topleft"))
	b.WriteString(resize("TRCorner", "topright"))
	b.WriteString(resize("BLCorner", "bottomleft"))
	b.WriteString(resize("BRCorner", "bottomright"))
	b.WriteString(`    <context name="Client">
      <mousebind button="Left" action="Press">` + focusRaise + `</mousebind>
      <mousebind button="Middle" action="Press">` + focusRaise + `</mousebind>
      <mousebind button="Right" action="Press">` + focusRaise + `</mousebind>
    </context>
    <context name="Icon">
      <mousebind button="Left" action="Press">` + focusRaise + `<action name="Unshade"/><action name="ShowMenu"><menu>client-menu</menu></action></mousebind>
      <mousebind button="Right" action="Press">` + focusRaise + `<action name="ShowMenu"><menu>client-menu</menu></action></mousebind>
    </context>
`)
	b.WriteString(button("Close", "Close"))
	b.WriteString(button("Maximize", "ToggleMaximize"))
	b.WriteString(button("Iconify", "Iconify"))
	b.WriteString(`    <context name="Root">
      <mousebind button="Right" action="Press"><action name="ShowMenu"><menu>root-menu</menu></action></mousebind>
      <mousebind button="Middle" action="Press"><action name="ShowMenu"><menu>client-list-combined-menu</menu></action></mousebind>
    </context>
  </mouse>
  <menu>
    <file>` + xmlText(filepath.Join(rt, "openbox", "menu.xml")) + `</file>
    <hideDelay>200</hideDelay>
    <middle>no</middle>
    <submenuShowDelay>100</submenuShowDelay>
    <submenuHideDelay>400</submenuHideDelay>
    <showIcons>yes</showIcons>
    <manageDesktops>no</manageDesktops>
  </menu>
  <applications>
    <application class="Google-chrome" type="normal"><maximized>yes</maximized></application>
    <application class="Chromium*" type="normal"><maximized>yes</maximized></application>
    <application class="Xfce4-terminal" type="normal"><focus>yes</focus></application>
  </applications>
</openbox_config>
`)
	return b.String()
}

func openboxMenu(rt string) string {
	bin := filepath.Join(rt, "bin")
	item := func(label, script string) string {
		return fmt.Sprintf(`    <item label="%s"><action name="Execute"><command>%s</command></action></item>
`, label, execCmd(filepath.Join(bin, script)))
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<openbox_menu xmlns="http://openbox.org/3.4/menu">
  <menu id="root-menu" label="Karpat">
` + item("Chrome", "karpat-chrome") + item("Terminal", "karpat-terminal") + item("Files", "karpat-files") + `    <separator/>
    <menu id="client-list-combined-menu"/>
  </menu>
</openbox_menu>
`
}

// openboxThemerc is "Karpat": flat, dark, quiet titlebars with thin glyph buttons.
const openboxThemerc = `# Karpat — dark flat Openbox theme (generated by karpat-computer)
border.width: 1
padding.width: 8
padding.height: 7
window.handle.width: 0
window.client.padding.width: 0
window.client.padding.height: 0
window.label.text.justify: center

window.active.border.color: #2a2e38
window.inactive.border.color: #20232b
window.active.title.separator.color: #1c1f26
window.inactive.title.separator.color: #16181e
window.active.client.color: #1c1f26
window.inactive.client.color: #16181e

window.active.title.bg: flat solid
window.active.title.bg.color: #1c1f26
window.active.label.bg: parentrelative
window.active.label.text.color: #e4e7ee
window.active.handle.bg: flat solid
window.active.handle.bg.color: #1c1f26
window.active.grip.bg: flat solid
window.active.grip.bg.color: #1c1f26

window.inactive.title.bg: flat solid
window.inactive.title.bg.color: #16181e
window.inactive.label.bg: parentrelative
window.inactive.label.text.color: #737a89
window.inactive.handle.bg: flat solid
window.inactive.handle.bg.color: #16181e
window.inactive.grip.bg: flat solid
window.inactive.grip.bg.color: #16181e

window.active.button.unpressed.bg: parentrelative
window.active.button.unpressed.image.color: #a3a9b7
window.active.button.hover.bg: flat solid
window.active.button.hover.bg.color: #2b303b
window.active.button.hover.image.color: #ffffff
window.active.button.pressed.bg: flat solid
window.active.button.pressed.bg.color: #363c49
window.active.button.pressed.image.color: #ffffff
window.active.button.disabled.bg: parentrelative
window.active.button.disabled.image.color: #4a505c
window.active.button.toggled.unpressed.bg: parentrelative
window.active.button.toggled.unpressed.image.color: #a3a9b7
window.active.button.toggled.hover.bg: flat solid
window.active.button.toggled.hover.bg.color: #2b303b
window.active.button.toggled.hover.image.color: #ffffff
window.active.button.toggled.pressed.bg: flat solid
window.active.button.toggled.pressed.bg.color: #363c49
window.active.button.toggled.pressed.image.color: #ffffff

window.inactive.button.unpressed.bg: parentrelative
window.inactive.button.unpressed.image.color: #5c6270
window.inactive.button.hover.bg: flat solid
window.inactive.button.hover.bg.color: #2b303b
window.inactive.button.hover.image.color: #e4e7ee
window.inactive.button.pressed.bg: flat solid
window.inactive.button.pressed.bg.color: #363c49
window.inactive.button.pressed.image.color: #ffffff
window.inactive.button.disabled.bg: parentrelative
window.inactive.button.disabled.image.color: #3c414c
window.inactive.button.toggled.unpressed.bg: parentrelative
window.inactive.button.toggled.unpressed.image.color: #5c6270
window.inactive.button.toggled.hover.bg: flat solid
window.inactive.button.toggled.hover.bg.color: #2b303b
window.inactive.button.toggled.hover.image.color: #e4e7ee
window.inactive.button.toggled.pressed.bg: flat solid
window.inactive.button.toggled.pressed.bg.color: #363c49
window.inactive.button.toggled.pressed.image.color: #ffffff

menu.border.width: 1
menu.border.color: #2a2e38
menu.overlap.x: 0
menu.overlap.y: 0
menu.separator.width: 1
menu.separator.padding.width: 8
menu.separator.padding.height: 4
menu.separator.color: #2a2e38
menu.title.bg: flat solid
menu.title.bg.color: #1c1f26
menu.title.text.color: #e4e7ee
menu.title.text.justify: left
menu.items.bg: flat solid
menu.items.bg.color: #16181e
menu.items.text.color: #d3d7df
menu.items.disabled.text.color: #5c6270
menu.items.active.bg: flat solid
menu.items.active.bg.color: #2b303b
menu.items.active.text.color: #ffffff
menu.items.active.disabled.text.color: #5c6270

osd.border.width: 1
osd.border.color: #2a2e38
osd.bg: flat solid
osd.bg.color: #16181e
osd.label.bg: parentrelative
osd.label.text.color: #e4e7ee
osd.hilight.bg: flat solid
osd.hilight.bg.color: #6b8afd
osd.unhilight.bg: flat solid
osd.unhilight.bg.color: #2a2e38
`

// openboxButtons are 10x10 titlebar glyphs ('#' = ink).
var openboxButtons = map[string][]string{
	"close": {
		"#........#",
		".#......#.",
		"..#....#..",
		"...#..#...",
		"....##....",
		"....##....",
		"...#..#...",
		"..#....#..",
		".#......#.",
		"#........#",
	},
	"max": {
		"##########",
		"#........#",
		"#........#",
		"#........#",
		"#........#",
		"#........#",
		"#........#",
		"#........#",
		"#........#",
		"##########",
	},
	"max_toggled": {
		"..########",
		"..#......#",
		"########.#",
		"#......#.#",
		"#......#.#",
		"#......#.#",
		"#......###",
		"#......#..",
		"#......#..",
		"########..",
	},
	"iconify": {
		"..........",
		"..........",
		"..........",
		"..........",
		"..........",
		"..........",
		"..........",
		"..........",
		"##########",
		"..........",
	},
}

// xbm renders ASCII-art rows as an X bitmap (LSB first, rows padded to bytes).
func xbm(name string, rows []string) string {
	w, h := 0, len(rows)
	if h > 0 {
		w = len(rows[0])
	}
	var bits []string
	for _, r := range rows {
		for x := 0; x < w; x += 8 {
			var v byte
			for bit := 0; bit < 8 && x+bit < len(r); bit++ {
				if r[x+bit] == '#' {
					v |= 1 << bit
				}
			}
			bits = append(bits, fmt.Sprintf("0x%02x", v))
		}
	}
	return fmt.Sprintf("#define %[1]s_width %[2]d\n#define %[1]s_height %[3]d\nstatic unsigned char %[1]s_bits[] = {\n   %[4]s };\n",
		name, w, h, strings.Join(bits, ", "))
}

// tint2RC is a floating, centred dock: launchers | windows | clock. It shrinks
// to its content and reserves its height so maximised windows never cover it.
func tint2RC(rt string) string {
	var apps strings.Builder
	for _, l := range launchers(rt) {
		apps.WriteString("launcher_item_app = " + filepath.Join(rt, "apps", l.id+".desktop") + "\n")
	}
	sep := `separator = new
separator_background_id = 0
separator_color = #ffffff 13
separator_style = line
separator_size = 1
separator_padding = 6 10
`
	return `# Karpat dock (generated by karpat-computer on every start)
# 1: dock
rounded = 12
border_width = 1
border_sides = TBLR
background_color = #12141a 94
border_color = #ffffff 9
background_color_hover = #12141a 94
border_color_hover = #ffffff 9
background_color_pressed = #12141a 94
border_color_pressed = #ffffff 9
# 2: focused window
rounded = 8
border_width = 0
background_color = #ffffff 11
border_color = #000000 0
background_color_hover = #ffffff 15
border_color_hover = #000000 0
background_color_pressed = #ffffff 19
border_color_pressed = #000000 0
# 3: window / launcher icon
rounded = 8
border_width = 0
background_color = #000000 0
border_color = #000000 0
background_color_hover = #ffffff 7
border_color_hover = #000000 0
background_color_pressed = #ffffff 12
border_color_pressed = #000000 0
# 4: urgent window
rounded = 8
border_width = 0
background_color = #e8a33d 30
border_color = #000000 0
# 5: tooltip
rounded = 6
border_width = 1
background_color = #1c1f26 100
border_color = #2a2e38 100

panel_items = L:T:C
panel_size = 100% 46
panel_margin = 0 8
panel_padding = 8 6 6
panel_background_id = 1
panel_position = bottom center horizontal
panel_layer = top
panel_monitor = all
panel_shrink = 1
panel_dock = 0
autohide = 0
strut_policy = follow_size
panel_window_name = karpat-dock
wm_menu = 1
disable_transparency = 0
font_shadow = 0
mouse_effects = 1
mouse_hover_icon_asb = 100 0 12
mouse_pressed_icon_asb = 100 0 0

launcher_padding = 2 0 4
launcher_background_id = 0
launcher_icon_background_id = 3
launcher_icon_size = 22
launcher_icon_theme = Adwaita
launcher_icon_theme_override = 0
launcher_tooltip = 1
startup_notifications = 0
` + apps.String() + `
` + sep + `
taskbar_mode = single_desktop
taskbar_padding = 0 0 4
taskbar_background_id = 0
taskbar_active_background_id = 0
taskbar_name = 0
taskbar_hide_inactive_tasks = 0
taskbar_sort_order = none
task_text = 1
task_icon = 1
task_centered = 0
task_maximum_size = 180 34
task_padding = 8 6 8
task_tooltip = 1
task_font = ` + uiFont + ` 9
task_font_color = #aeb4c2 100
task_active_font_color = #ffffff 100
task_iconified_font_color = #6f7685 100
task_icon_asb = 100 0 0
task_iconified_icon_asb = 60 0 0
task_background_id = 3
task_active_background_id = 2
task_urgent_background_id = 4
task_iconified_background_id = 3
urgent_nb_of_blink = 6
mouse_left = toggle_iconify
mouse_middle = close
mouse_right = none
mouse_scroll_up = prev_task
mouse_scroll_down = next_task

` + sep + `
time1_format = %a %-d %b  %H:%M
time1_font = ` + uiFont + ` 9
clock_font_color = #d8dce6 100
clock_padding = 4 0
clock_background_id = 0
clock_tooltip = %A, %-d %B %Y

tooltip_show_timeout = 0.4
tooltip_hide_timeout = 0.1
tooltip_padding = 8 6
tooltip_background_id = 5
tooltip_font_color = #e4e7ee 100
tooltip_font = ` + uiFont + ` 9
`
}

// --- Wallpaper ---

func wallpaperName(w, h int) string { return fmt.Sprintf("wallpaper-carbon-v1-%dx%d.png", w, h) }

// setWallpaper paints the root window (hsetroot or feh keep _XROOTPMAP_ID for
// the dock's transparency; xsetroot is the solid-colour fallback).
func setWallpaper(env []string, png string) {
	run := func(bin string, args ...string) bool {
		p, err := exec.LookPath(bin)
		if err != nil {
			return false
		}
		c := exec.Command(p, args...)
		c.Env = env
		return c.Run() == nil
	}
	ok := false
	if _, err := os.Stat(png); err == nil {
		ok = run("hsetroot", "-fill", png) || run("feh", "--no-fehbg", "--bg-fill", png)
	}
	if !ok {
		run("xsetroot", "-solid", "#111318")
	}
	run("xsetroot", "-cursor_name", "left_ptr")
}

var bayer4 = [4][4]float64{{0, 8, 2, 10}, {12, 4, 14, 6}, {3, 11, 1, 9}, {15, 7, 13, 5}}

// renderWallpaper draws a dark carbon backdrop: a soft top-lit gradient over a
// faint 2/2 twill weave, a gentle vignette and ordered dither against banding.
func renderWallpaper(w, h int) *image.RGBA {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	top := [3]float64{0x1c, 0x1f, 0x27}
	bot := [3]float64{0x0b, 0x0c, 0x10}
	fw, fh := float64(w), float64(h)
	cx, cy := fw*0.5, fh*0.12
	rx, ry := fw*0.7, fh*0.85
	const cell = 4
	for y := 0; y < h; y++ {
		t := float64(y) / math.Max(1, fh-1)
		t = t * t * (3 - 2*t)
		dy := (float64(y) - cy) / ry
		vy := float64(y)/fh*2 - 1
		for x := 0; x < w; x++ {
			dx := (float64(x) - cx) / rx
			glow := 0.12 * math.Exp(-(dx*dx+dy*dy)*2.4)
			vx := float64(x)/fw*2 - 1
			vig := 1 - 0.28*math.Pow(math.Min(1, (vx*vx+vy*vy)/2), 1.6)
			var weave float64
			if ((x/cell)+(y/cell))%4 < 2 {
				weave = 1.5*math.Sin(math.Pi*(float64(y%cell)+0.5)/cell) - 0.75
			} else {
				weave = 1.5*math.Sin(math.Pi*(float64(x%cell)+0.5)/cell) - 0.75
			}
			d := (bayer4[y&3][x&3]+0.5)/16 - 0.5
			var c [3]uint8
			for i := 0; i < 3; i++ {
				v := (top[i]+(bot[i]-top[i])*t)*(1+glow)*vig + weave + d
				c[i] = uint8(math.Max(0, math.Min(255, math.Round(v))))
			}
			img.SetRGBA(x, y, color.RGBA{c[0], c[1], c[2], 255})
		}
	}
	return img
}

// --- First-run defaults in the user's home ---

// writeHomeDefaults gives a fresh account a dark terminal, calm GTK settings and
// the agent's browser as default browser. Files the user owns are left alone.
func writeHomeDefaults(home, rt string) error {
	if home == "" {
		return nil
	}
	cfgDir := filepath.Join(home, ".config")
	dataDir := filepath.Join(home, ".local", "share")
	if uh, _ := os.UserHomeDir(); uh == home {
		if d := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(d) {
			cfgDir = d
		}
		if d := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(d) {
			dataDir = d
		}
	}
	return writeDefaults(cfgDir, dataDir, rt)
}

// writeDefaults writes those defaults into the given XDG config and data dirs.
func writeDefaults(cfgDir, dataDir, rt string) error {
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	note(writeManaged(filepath.Join(cfgDir, "xfce4", "xfconf", "xfce-perchannel-xml", "xfce4-terminal.xml"), terminalXfconf))
	note(writeManaged(filepath.Join(cfgDir, "xfce4", "terminal", "terminalrc"), terminalRC))
	note(writeIfMissing(filepath.Join(cfgDir, "gtk-3.0", "settings.ini"), gtkSettings))
	note(writeIfMissing(filepath.Join(cfgDir, "mimeapps.list"), mimeAppsList))
	entry := fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=Chrome (Karpat)
Comment=The browser the agent drives
Exec="%s" %%U
Icon=google-chrome
Terminal=false
NoDisplay=true
MimeType=text/html;x-scheme-handler/http;x-scheme-handler/https;
`, filepath.Join(rt, "bin", "karpat-chrome"))
	apps := filepath.Join(dataDir, "applications")
	if err := os.MkdirAll(apps, 0o755); err == nil {
		note(writeFileAtomic(filepath.Join(apps, "karpat-chrome.desktop"), []byte(entry), 0o644))
	} else {
		note(err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("home defaults: %s", strings.Join(errs, "; "))
	}
	return nil
}

// writeManaged writes content when the file is missing or still ours.
func writeManaged(path, content string) error {
	if old, err := os.ReadFile(path); err == nil {
		if !bytes.Contains(old, []byte(managedMark)) || string(old) == content {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(content), 0o644)
}

func writeIfMissing(path, content string) error {
	if _, err := os.Stat(path); err == nil || !os.IsNotExist(err) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(content), 0o644)
}

const (
	termFG      = "#d7dae0"
	termBG      = "#14161b"
	termCursor  = "#8ab4f8"
	termPalette = "#1c1f26;#e06c75;#98c379;#e5c07b;#61afef;#c678dd;#56b6c2;#c8ccd4;#5c6370;#ef8189;#a9d48a;#f0cf8f;#7bbcf5;#d38ee6;#6cc6d1;#eef0f4"
)

var terminalXfconf = `<?xml version="1.0" encoding="UTF-8"?>
<!-- ` + managedMark + ` -->
<channel name="xfce4-terminal" version="1.0">
  <property name="color-foreground" type="string" value="` + termFG + `"/>
  <property name="color-background" type="string" value="` + termBG + `"/>
  <property name="color-cursor" type="string" value="` + termCursor + `"/>
  <property name="color-cursor-use-default" type="bool" value="false"/>
  <property name="color-bold-use-default" type="bool" value="true"/>
  <property name="color-palette" type="string" value="` + termPalette + `"/>
  <property name="color-use-theme" type="bool" value="false"/>
  <property name="font-name" type="string" value="` + termFont + `"/>
  <property name="font-use-system" type="bool" value="false"/>
  <property name="misc-menubar-default" type="bool" value="false"/>
  <property name="misc-toolbar-default" type="bool" value="false"/>
  <property name="misc-show-unsafe-paste-dialog" type="bool" value="false"/>
  <property name="misc-confirm-close" type="bool" value="false"/>
  <property name="misc-default-geometry" type="string" value="100x30"/>
  <property name="misc-borders-default" type="bool" value="true"/>
  <property name="misc-cursor-blinks" type="bool" value="true"/>
  <property name="misc-cursor-shape" type="string" value="TERMINAL_CURSOR_SHAPE_IBEAM"/>
  <property name="scrolling-bar" type="string" value="TERMINAL_SCROLLBAR_NONE"/>
  <property name="scrolling-lines" type="uint" value="10000"/>
</channel>
`

var terminalRC = `# ` + managedMark + `
[Configuration]
ColorForeground=` + termFG + `
ColorBackground=` + termBG + `
ColorCursor=` + termCursor + `
ColorCursorUseDefault=FALSE
ColorPalette=` + termPalette + `
ColorUseTheme=FALSE
FontName=` + termFont + `
FontUseSystem=FALSE
MiscMenubarDefault=FALSE
MiscToolbarDefault=FALSE
MiscShowUnsafePasteDialog=FALSE
MiscConfirmClose=FALSE
MiscDefaultGeometry=100x30
MiscCursorBlinks=TRUE
MiscCursorShape=TERMINAL_CURSOR_SHAPE_IBEAM
ScrollingBar=TERMINAL_SCROLLBAR_NONE
ScrollingLines=10000
`

// gtkSettings: crisp UI font, the Adwaita cursor and no animations (every
// animation frame is a streamed frame). Dark mode comes from GTK_THEME so it
// never reaches Chrome's web content.
const gtkSettings = `[Settings]
gtk-font-name=Inter 10
gtk-cursor-theme-name=Adwaita
gtk-cursor-theme-size=24
gtk-icon-theme-name=Adwaita
gtk-enable-animations=false
gtk-primary-button-warps-slider=false
`

const mimeAppsList = `[Default Applications]
text/html=karpat-chrome.desktop
x-scheme-handler/http=karpat-chrome.desktop
x-scheme-handler/https=karpat-chrome.desktop
x-scheme-handler/about=karpat-chrome.desktop
`
