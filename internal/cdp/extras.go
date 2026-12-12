package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"karpat.cloud/karpat-computer/internal/runtimedir"
)

// startInternalXvfb starts Xvfb on the first free display from :90. The session
// gets its own runtime dir (returned; the caller removes it with runtimedir.Remove)
// and never the caller's XDG_RUNTIME_DIR or session/AT-SPI bus.
func startInternalXvfb(xvfbBin string, width, height int) (string, string, *exec.Cmd, error) {
	rt, err := runtimedir.New("karpat-xvfb")
	if err != nil {
		return "", "", nil, err
	}
	env := runtimedir.Isolate(os.Environ(), rt)
	if err := runtimedir.CheckEnv(env); err != nil {
		_ = runtimedir.Remove(rt)
		return "", "", nil, err
	}
	for dispNum := 90; dispNum <= 115; dispNum++ {
		lockFile := fmt.Sprintf("/tmp/.X%d-lock", dispNum)
		if _, err := os.Stat(lockFile); err == nil {
			continue
		}
		disp := fmt.Sprintf(":%d", dispNum)
		spec := fmt.Sprintf("%dx%dx24", width, height)
		c := exec.Command(xvfbBin, disp, "-screen", "0", spec, "-nolisten", "tcp", "-ac")
		c.Env = env
		c.Stdout = io.Discard
		c.Stderr = io.Discard
		if err := c.Start(); err != nil {
			_ = runtimedir.Remove(rt)
			return "", "", nil, err
		}
		sock := fmt.Sprintf("/tmp/.X11-unix/X%d", dispNum)
		for i := 0; i < 20; i++ {
			if _, err := os.Stat(sock); err == nil {
				return disp, rt, c, nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		_ = c.Process.Kill()
		_, _ = c.Process.Wait()
	}
	_ = runtimedir.Remove(rt)
	return "", "", nil, fmt.Errorf("no free Xvfb display available")
}

// InspectedElement holds exact DOM/AX semantics for a human click or keystroke during "Teach a Skill".
type InspectedElement struct {
	Role        string `json:"role"`
	Label       string `json:"label"`
	Selector    string `json:"selector"`
	Tag         string `json:"tag"`
	InputType   string `json:"input_type"`
	Value       string `json:"value"`
	IsSensitive bool   `json:"is_sensitive"`
	URL         string `json:"url"`
}

// DefaultBlockedTrackingPatterns matches Ghost's ad-pixel blocker so test walks never pollute client ad accounts.
var DefaultBlockedTrackingPatterns = []string{
	"*connect.facebook.net/*",
	"*facebook.com/tr*",
	"*analytics.tiktok.com/*",
	"*googleadservices.com/*",
	"*doubleclick.net/*",
	"*google-analytics.com/*",
	"*googletagmanager.com/*",
	"*hyros.com/*",
}

// EnableTrackingBlock blocks ad pixels & analytics trackers via CDP Network.setBlockedURLs.
func (b *Browser) EnableTrackingBlock(ctx context.Context) {
	_, _ = b.Call(ctx, "Network.setBlockedURLs", map[string]any{
		"urls": DefaultBlockedTrackingPatterns,
	})
}

// InspectPoint identifies the semantic control at viewport coordinates (x, y) for "Teach a Skill".
func (b *Browser) InspectPoint(ctx context.Context, x, y float64) InspectedElement {
	js := fmt.Sprintf(`(() => {
		const el = document.elementFromPoint(%f, %f);
		if (!el) return JSON.stringify({url: location.href});
		const target = el.closest('button,a,input,textarea,select,[role="button"],[role="link"],[role="textbox"],[role="menuitem"],[role="tab"],[role="checkbox"],[role="switch"]') || el;
		const tag = (target.tagName || '').toLowerCase();
		const type = (target.getAttribute && target.getAttribute('type') || '').toLowerCase();
		const role = (target.getAttribute && target.getAttribute('role')) ||
			(tag === 'a' ? 'link' : tag === 'button' ? 'button' : tag === 'select' ? 'combobox' : (tag === 'input' || tag === 'textarea') ? 'textbox' : tag);
		const label = (
			(target.getAttribute && (target.getAttribute('aria-label') || target.getAttribute('placeholder') || target.getAttribute('name'))) ||
			(target.labels && target.labels[0] && target.labels[0].innerText) ||
			target.innerText ||
			target.value || ''
		).replace(/\s+/g, ' ').trim().slice(0, 80);
		let sel = tag;
		if (target.id) sel = '#' + CSS.escape(target.id);
		else if (target.getAttribute && target.getAttribute('data-testid')) sel = '[data-testid="' + target.getAttribute('data-testid') + '"]';
		else if (target.getAttribute && target.getAttribute('name')) sel = tag + '[name="' + target.getAttribute('name') + '"]';
		else if (target.getAttribute && target.getAttribute('aria-label')) sel = tag + '[aria-label="' + target.getAttribute('aria-label').replace(/"/g, '\\"') + '"]';
		const low = (label + ' ' + sel + ' ' + type + ' ' + (target.autocomplete || '')).toLowerCase();
		const sensitive = type === 'password' || /password|passcode|otp|2fa|totp|cvv|cvc|cc-number|secret/.test(low);
		return JSON.stringify({
			role, label, selector: sel, tag, input_type: type,
			value: sensitive ? '' : String(target.value || '').slice(0, 120),
			is_sensitive: sensitive,
			url: location.href
		});
	})()`, x, y)
	raw := b.evalString(ctx, js)
	var out InspectedElement
	_ = json.Unmarshal([]byte(raw), &out)
	if out.URL == "" {
		out.URL, _ = b.PageInfo(ctx)
	}
	return out
}

// InspectActiveElement identifies the currently focused DOM control (for keystroke/fill recording).
func (b *Browser) InspectActiveElement(ctx context.Context) InspectedElement {
	js := `(() => {
		const target = document.activeElement;
		if (!target || target === document.body) return JSON.stringify({url: location.href});
		const tag = (target.tagName || '').toLowerCase();
		const type = (target.getAttribute && target.getAttribute('type') || '').toLowerCase();
		const role = (target.getAttribute && target.getAttribute('role')) ||
			(tag === 'select' ? 'combobox' : (tag === 'input' || tag === 'textarea') ? 'textbox' : tag);
		const label = (
			(target.getAttribute && (target.getAttribute('aria-label') || target.getAttribute('placeholder') || target.getAttribute('name'))) ||
			(target.labels && target.labels[0] && target.labels[0].innerText) || ''
		).replace(/\s+/g, ' ').trim().slice(0, 80);
		let sel = tag;
		if (target.id) sel = '#' + CSS.escape(target.id);
		else if (target.getAttribute && target.getAttribute('name')) sel = tag + '[name="' + target.getAttribute('name') + '"]';
		const low = (label + ' ' + sel + ' ' + type + ' ' + (target.autocomplete || '')).toLowerCase();
		const sensitive = type === 'password' || /password|passcode|otp|2fa|totp|cvv|cvc|cc-number|secret/.test(low);
		return JSON.stringify({
			role, label, selector: sel, tag, input_type: type,
			value: sensitive ? '' : String(target.value || '').slice(0, 200),
			is_sensitive: sensitive,
			url: location.href
		});
	})()`
	raw := b.evalString(ctx, js)
	var out InspectedElement
	_ = json.Unmarshal([]byte(raw), &out)
	if out.URL == "" {
		out.URL, _ = b.PageInfo(ctx)
	}
	return out
}

// VaultFillRef fills a ref directly with a secret from the encrypted Vault without ever exposing the value in summary/logs.
func (b *Browser) VaultFillRef(ctx context.Context, target, secretValue, vaultLabel string, pressEnter bool) (ActionOutcome, error) {
	entry, box, err := b.resolveRefBox(ctx, target)
	if err != nil {
		return ActionOutcome{}, err
	}
	cx := box.X + box.W/2
	cy := box.Y + box.H/2
	dBox := b.desktopBox(ctx, box)
	if b.emitVisual("visual.vault_fill", "Vault ••••••••", &dBox) {
		time.Sleep(130 * time.Millisecond)
	}
	b.ShowPointer(ctx, cx, cy)
	_, _ = b.Call(ctx, "DOM.focus", map[string]any{"backendNodeId": entry.BackendDOMNodeID})
	_ = b.DispatchMouse(ctx, "mousePressed", cx, cy, "left", 1, 0, 0)
	_ = b.DispatchMouse(ctx, "mouseReleased", cx, cy, "left", 1, 0, 0)
	_ = b.DispatchKey(ctx, "keyDown", "a", "", 2)
	_ = b.DispatchKey(ctx, "keyUp", "a", "", 2)
	_ = b.DispatchKey(ctx, "keyDown", "Backspace", "", 0)
	_ = b.DispatchKey(ctx, "keyUp", "Backspace", "", 0)
	if _, err := b.Call(ctx, "Input.insertText", map[string]any{"text": secretValue}); err != nil {
		return ActionOutcome{}, err
	}
	if pressEnter {
		_ = b.DispatchKey(ctx, "keyDown", "Enter", "\r", 0)
		_ = b.DispatchKey(ctx, "keyUp", "Enter", "", 0)
		b.waitSettle(ctx, 4*time.Second)
	}
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{
		Summary:   fmt.Sprintf("vault-filled %s (%s %q) from encrypted vault (%s) [redacted]", target, entry.Role, entry.Name, vaultLabel),
		Changed:   true,
		URL:       u,
		Title:     t,
		Box:       &dBox,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// HoverRef moves the pointer over an element ref (triggers hover menus / tooltips).
func (b *Browser) HoverRef(ctx context.Context, target string) (ActionOutcome, error) {
	entry, box, err := b.resolveRefBox(ctx, target)
	if err != nil {
		return ActionOutcome{}, err
	}
	cx := box.X + box.W/2
	cy := box.Y + box.H/2
	dBox := b.desktopBox(ctx, box)
	lbl := clipLabel(entry.Name, 44)
	if lbl == "" {
		lbl = entry.Role
	}
	b.emitVisual("visual.hover", lbl, &dBox)
	b.ShowPointer(ctx, cx, cy)
	_ = b.DispatchMouse(ctx, "mouseMoved", cx, cy, "none", 0, 0, 0)
	time.Sleep(150 * time.Millisecond)
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{
		Summary:   fmt.Sprintf("hovered %s (%s %q)", target, entry.Role, entry.Name),
		Changed:   true,
		URL:       u,
		Title:     t,
		Box:       &dBox,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// SelectOption selects an option by visible label or value inside a <select> ref.
func (b *Browser) SelectOption(ctx context.Context, target, optionText string) (ActionOutcome, error) {
	entry, box, err := b.resolveRefBox(ctx, target)
	if err != nil {
		return ActionOutcome{}, err
	}
	raw, err := b.Call(ctx, "DOM.resolveNode", map[string]any{"backendNodeId": entry.BackendDOMNodeID})
	if err != nil {
		return ActionOutcome{}, err
	}
	var resolved struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if err := json.Unmarshal(raw, &resolved); err != nil || resolved.Object.ObjectID == "" {
		return ActionOutcome{}, fmt.Errorf("could not resolve DOM node for %s", target)
	}
	optJSON, _ := json.Marshal(optionText)
	fn := fmt.Sprintf(`function() {
		const want = (%s).toLowerCase().trim();
		if (this.tagName && this.tagName.toLowerCase() === 'select') {
			for (const o of this.options) {
				if (o.text.toLowerCase().trim() === want || o.value.toLowerCase().trim() === want || o.text.toLowerCase().includes(want)) {
					this.value = o.value;
					this.dispatchEvent(new Event('input', {bubbles:true}));
					this.dispatchEvent(new Event('change', {bubbles:true}));
					return o.text;
				}
			}
		}
		return '';
	}`, string(optJSON))
	resRaw, err := b.Call(ctx, "Runtime.callFunctionOn", map[string]any{
		"objectId":            resolved.Object.ObjectID,
		"functionDeclaration": fn,
		"returnByValue":       true,
	})
	if err != nil {
		return ActionOutcome{}, err
	}
	var fnRes struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	_ = json.Unmarshal(resRaw, &fnRes)
	if fnRes.Result.Value == "" {
		return ActionOutcome{}, fmt.Errorf("option %q not found in %s", optionText, target)
	}
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	dBox := b.desktopBox(ctx, box)
	return ActionOutcome{
		Summary:   fmt.Sprintf("selected %q in %s (%s %q)", fnRes.Result.Value, target, entry.Role, entry.Name),
		Changed:   true,
		URL:       u,
		Title:     t,
		Box:       &dBox,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// Forward navigates history forward.
func (b *Browser) Forward(ctx context.Context) (ActionOutcome, error) {
	_, _ = b.Call(ctx, "Runtime.evaluate", map[string]any{"expression": "history.forward()"})
	b.waitSettle(ctx, 5*time.Second)
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{Summary: fmt.Sprintf("forward -> %s (%q)", u, t), Changed: true, URL: u, Title: t, ViewportW: b.cfg.Width, ViewportH: b.cfg.Height}, nil
}

// ClickXY clicks explicit viewport coordinates (fallback for canvas/WebGL/custom widgets).
func (b *Browser) ClickXY(ctx context.Context, x, y float64, button string) (ActionOutcome, error) {
	if button == "" {
		button = "left"
	}
	dBox := b.desktopBox(ctx, Box{X: x - 12, Y: y - 12, W: 24, H: 24})
	if b.emitVisual("visual.click", fmt.Sprintf("(%d, %d)", int(x), int(y)), &dBox) {
		time.Sleep(140 * time.Millisecond)
	}
	b.ShowPointer(ctx, x, y)
	_ = b.DispatchMouse(ctx, "mouseMoved", x, y, "none", 0, 0, 0)
	_ = b.DispatchMouse(ctx, "mousePressed", x, y, button, 1, 0, 0)
	_ = b.DispatchMouse(ctx, "mouseReleased", x, y, button, 1, 0, 0)
	b.waitSettle(ctx, 2*time.Second)
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{
		Summary:   fmt.Sprintf("clicked (%d,%d) on %s", int(x), int(y), u),
		Changed:   true,
		URL:       u,
		Title:     t,
		Box:       &dBox,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// DragXY performs a smooth multi-step drag from (x1,y1) to (x2,y2).
func (b *Browser) DragXY(ctx context.Context, x1, y1, x2, y2 float64) (ActionOutcome, error) {
	b.ShowPointer(ctx, x1, y1)
	_ = b.DispatchMouse(ctx, "mouseMoved", x1, y1, "none", 0, 0, 0)
	_ = b.DispatchMouse(ctx, "mousePressed", x1, y1, "left", 1, 0, 0)
	steps := 12
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		nx := x1 + (x2-x1)*t
		ny := y1 + (y2-y1)*t
		_ = b.DispatchMouse(ctx, "mouseMoved", nx, ny, "left", 0, 0, 0)
		time.Sleep(18 * time.Millisecond)
	}
	_ = b.DispatchMouse(ctx, "mouseReleased", x2, y2, "left", 1, 0, 0)
	b.ShowPointer(ctx, x2, y2)
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	return ActionOutcome{
		Summary:   fmt.Sprintf("dragged (%d,%d) -> (%d,%d)", int(x1), int(y1), int(x2), int(y2)),
		Changed:   true,
		URL:       u,
		Title:     t,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// UploadFile attaches local VPS file(s) to an <input type="file"> ref via CDP DOM.setFileInputFiles.
func (b *Browser) UploadFile(ctx context.Context, target string, paths []string) (ActionOutcome, error) {
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			return ActionOutcome{}, fmt.Errorf("file not found: %s", p)
		}
	}
	entry, box, err := b.resolveRefBox(ctx, target)
	if err != nil {
		return ActionOutcome{}, err
	}
	if _, err := b.Call(ctx, "DOM.setFileInputFiles", map[string]any{
		"backendNodeId": entry.BackendDOMNodeID,
		"files":         paths,
	}); err != nil {
		return ActionOutcome{}, err
	}
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	dBox := b.desktopBox(ctx, box)
	return ActionOutcome{
		Summary:   fmt.Sprintf("uploaded %d file(s) into %s", len(paths), target),
		Changed:   true,
		URL:       u,
		Title:     t,
		Box:       &dBox,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// ClickSelector attempts a fast deterministic click by CSS selector (used by Skill Recipe replay).
func (b *Browser) ClickSelector(ctx context.Context, selector string) (ActionOutcome, error) {
	selJSON, _ := json.Marshal(selector)
	js := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return '';
		el.scrollIntoView({block:'center', inline:'center'});
		const r = el.getBoundingClientRect();
		return JSON.stringify({x: r.left + r.width/2, y: r.top + r.height/2, w: r.width, h: r.height});
	})()`, string(selJSON))
	raw := b.evalString(ctx, js)
	if raw == "" {
		return ActionOutcome{}, fmt.Errorf("selector %q not found on page", selector)
	}
	var pt struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	if err := json.Unmarshal([]byte(raw), &pt); err != nil {
		return ActionOutcome{}, err
	}
	return b.ClickXY(ctx, pt.X, pt.Y, "left")
}

// FillSelector attempts a fast deterministic fill by CSS selector (used by Skill Recipe replay).
func (b *Browser) FillSelector(ctx context.Context, selector, value string) (ActionOutcome, error) {
	selJSON, _ := json.Marshal(selector)
	js := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return '';
		el.scrollIntoView({block:'center', inline:'center'});
		el.focus();
		const r = el.getBoundingClientRect();
		return JSON.stringify({x: r.left + r.width/2, y: r.top + r.height/2});
	})()`, string(selJSON))
	raw := b.evalString(ctx, js)
	if raw == "" {
		return ActionOutcome{}, fmt.Errorf("selector %q not found on page", selector)
	}
	var pt struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	_ = json.Unmarshal([]byte(raw), &pt)
	b.ShowPointer(ctx, pt.X, pt.Y)
	_ = b.DispatchMouse(ctx, "mousePressed", pt.X, pt.Y, "left", 1, 0, 0)
	_ = b.DispatchMouse(ctx, "mouseReleased", pt.X, pt.Y, "left", 1, 0, 0)
	_ = b.DispatchKey(ctx, "keyDown", "a", "", 2)
	_ = b.DispatchKey(ctx, "keyUp", "a", "", 2)
	_ = b.DispatchKey(ctx, "keyDown", "Backspace", "", 0)
	_ = b.DispatchKey(ctx, "keyUp", "Backspace", "", 0)
	if _, err := b.Call(ctx, "Input.insertText", map[string]any{"text": value}); err != nil {
		return ActionOutcome{}, err
	}
	b.InvalidateRefs()
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	dBox := b.desktopBox(ctx, Box{X: pt.X - 10, Y: pt.Y - 10, W: 20, H: 20})
	return ActionOutcome{
		Summary:   fmt.Sprintf("filled selector %q (%d chars)", selector, len(value)),
		Changed:   true,
		URL:       u,
		Title:     t,
		Box:       &dBox,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}

// ActiveRefEntry returns the cached RefEntry for a ref (used by policy engine before clicking/filling).
func (b *Browser) ActiveRefEntry(ref string) (string, string, bool) {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	if e, ok := b.refs[strings.ToLower(strings.TrimSpace(ref))]; ok {
		return e.Role, e.Name, true
	}
	return "", "", false
}

// PasteImage pastes a clipboard image into the live page:
// 1. Dispatches a synthetic ClipboardEvent('paste') with a real File blob onto document.activeElement
//    (works natively in Notion, Gmail, X, Discord, GitHub, Slack, Google Docs, etc.).
// 2. If the page also exposes a file input accepting images and no rich editor handled it, attaches
//    the saved local VPS file directly via CDP DOM.setFileInputFiles.
func (b *Browser) PasteImage(ctx context.Context, filename, mimeType string, data []byte, savedAbsPath string) (ActionOutcome, error) {
	if filename == "" {
		filename = "pasted-image.png"
	}
	if mimeType == "" {
		mimeType = "image/png"
	}
	b64 := base64.StdEncoding.EncodeToString(data)
	fnJSON, _ := json.Marshal(filename)
	mimeJSON, _ := json.Marshal(mimeType)
	b64JSON, _ := json.Marshal(b64)

	js := fmt.Sprintf(`(() => {
		try {
			const bin = atob(%s);
			const arr = new Uint8Array(bin.length);
			for (let i = 0; i < bin.length; i++) arr[i] = bin.charCodeAt(i);
			const file = new File([arr], %s, { type: %s });
			const dt = new DataTransfer();
			dt.items.add(file);

			const target = (document.activeElement && document.activeElement !== document.body)
				? document.activeElement
				: document.body;
			const ev = new ClipboardEvent('paste', {
				bubbles: true,
				cancelable: true,
				clipboardData: dt
			});
			const notCanceled = target.dispatchEvent(ev);

			// Also try dropping onto a file input if the page didn't consume the paste event
			let attachedInput = false;
			if (notCanceled) {
				const inputs = [...document.querySelectorAll('input[type="file"]')];
				const match = inputs.find(el => !el.disabled && (!el.accept || /image|\*/i.test(el.accept)));
				if (match) {
					match.files = dt.files;
					match.dispatchEvent(new Event('input', { bubbles: true }));
					match.dispatchEvent(new Event('change', { bubbles: true }));
					attachedInput = true;
				}
			}
			return JSON.stringify({ pasted: true, consumed: !notCanceled, attachedInput });
		} catch (e) {
			return JSON.stringify({ pasted: false, error: String(e) });
		}
	})()`, string(b64JSON), string(fnJSON), string(mimeJSON))

	resStr := b.evalString(ctx, js)
	var res struct {
		Pasted        bool   `json:"pasted"`
		Consumed      bool   `json:"consumed"`
		AttachedInput bool   `json:"attachedInput"`
		Error         string `json:"error"`
	}
	_ = json.Unmarshal([]byte(resStr), &res)

	// If page has a file input and JS couldn't assign .files, fall back to real CDP DOM.setFileInputFiles
	if savedAbsPath != "" && !res.Consumed && !res.AttachedInput {
		if docRaw, err := b.Call(ctx, "DOM.getDocument", map[string]any{"depth": 1}); err == nil {
			var doc struct {
				Root struct {
					NodeID int `json:"nodeId"`
				} `json:"root"`
			}
			if json.Unmarshal(docRaw, &doc) == nil && doc.Root.NodeID > 0 {
				if qRaw, err := b.Call(ctx, "DOM.querySelector", map[string]any{
					"nodeId":   doc.Root.NodeID,
					"selector": `input[type="file"]`,
				}); err == nil {
					var q struct {
						NodeID int `json:"nodeId"`
					}
					if json.Unmarshal(qRaw, &q) == nil && q.NodeID > 0 {
						if _, err := b.Call(ctx, "DOM.setFileInputFiles", map[string]any{
							"nodeId": q.NodeID,
							"files":  []string{savedAbsPath},
						}); err == nil {
							res.AttachedInput = true
						}
					}
				}
			}
		}
	}

	time.Sleep(250 * time.Millisecond)
	_, _ = b.CaptureFrame(ctx, 70)
	u, t := b.PageInfo(ctx)
	where := "saved to Files & dispatched paste event"
	if res.Consumed {
		where = "pasted into active editor"
	} else if res.AttachedInput {
		where = "attached to page file input"
	}
	return ActionOutcome{
		Summary:   fmt.Sprintf("image %s (%d KB) %s", filename, max(1, len(data)/1024), where),
		Changed:   true,
		URL:       u,
		Title:     t,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
	}, nil
}
