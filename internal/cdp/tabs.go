package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// TabInfo describes one open browser tab.
type TabInfo struct {
	Index  int    `json:"index"` // 1-based, stable while the tab stays open
	ID     string `json:"id"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Active bool   `json:"active"` // the tab the agent is attached to
}

// rawTarget is one entry of Chrome's /json/list (sorted by last activation, front tab first).
type rawTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func (t rawTarget) isPage() bool {
	return t.Type == "page" && t.WebSocketDebuggerURL != "" && !strings.HasPrefix(t.URL, "devtools://")
}

// devtools performs a request against Chrome's local DevTools HTTP endpoint.
func (b *Browser) devtools(ctx context.Context, method, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", b.cdpPort, path), nil)
	if err != nil {
		return nil, 0, err
	}
	client := b.httpc
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return body, resp.StatusCode, err
}

func (b *Browser) devtoolsJSON(ctx context.Context, method, path string, out any) error {
	body, code, err := b.devtools(ctx, method, path)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("devtools %s %s: HTTP %d: %s", method, path, code, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

// listTargets returns the open page targets, front (most recently activated) first.
func (b *Browser) listTargets(ctx context.Context) ([]rawTarget, error) {
	var all []rawTarget
	if err := b.devtoolsJSON(ctx, http.MethodGet, "/json/list", &all); err != nil {
		return nil, err
	}
	pages := all[:0]
	for _, t := range all {
		if t.isPage() {
			pages = append(pages, t)
		}
	}
	return pages, nil
}

// newTarget opens a blank tab in the front window.
func (b *Browser) newTarget(ctx context.Context) (rawTarget, error) {
	var t rawTarget
	body, code, err := b.devtools(ctx, http.MethodPut, "/json/new?about:blank")
	if err == nil && code == http.StatusMethodNotAllowed {
		body, code, err = b.devtools(ctx, http.MethodGet, "/json/new?about:blank") // Chrome < 111
	}
	if err != nil {
		return t, err
	}
	if code != http.StatusOK {
		return t, fmt.Errorf("open tab: HTTP %d: %s", code, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return t, err
	}
	if t.ID == "" || t.WebSocketDebuggerURL == "" {
		return t, errors.New("open tab: chrome returned no target")
	}
	return t, nil
}

// activateTarget brings a tab (and its window) to the front.
func (b *Browser) activateTarget(ctx context.Context, id string) error {
	_, code, err := b.devtools(ctx, http.MethodGet, "/json/activate/"+id)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("activate tab: HTTP %d", code)
	}
	return err
}

func (b *Browser) closeTarget(ctx context.Context, id string) error {
	_, code, err := b.devtools(ctx, http.MethodGet, "/json/close/"+id)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("close tab: HTTP %d", code)
	}
	return err
}

// noteTab appends a target to the stable tab order the first time it is seen.
func (b *Browser) noteTab(id string) {
	b.tabMu.Lock()
	defer b.tabMu.Unlock()
	for _, t := range b.tabOrder {
		if t == id {
			return
		}
	}
	b.tabOrder = append(b.tabOrder, id)
}

// orderTabs returns pages in stable first-seen order (so tab numbers do not jump around
// when tabs are activated) and prunes closed tabs from the order. New tabs are numbered
// after existing ones, oldest activation first.
func orderTabs(order []string, pages []rawTarget) ([]string, []rawTarget) {
	byID := make(map[string]rawTarget, len(pages))
	for _, p := range pages {
		byID[p.ID] = p
	}
	newOrder := make([]string, 0, len(pages))
	out := make([]rawTarget, 0, len(pages))
	seen := make(map[string]bool, len(pages))
	for _, id := range order {
		if p, ok := byID[id]; ok && !seen[id] {
			seen[id] = true
			newOrder = append(newOrder, id)
			out = append(out, p)
		}
	}
	for i := len(pages) - 1; i >= 0; i-- {
		if p := pages[i]; !seen[p.ID] {
			seen[p.ID] = true
			newOrder = append(newOrder, p.ID)
			out = append(out, p)
		}
	}
	return newOrder, out
}

func (b *Browser) tabs(ctx context.Context) ([]TabInfo, error) {
	pages, err := b.listTargets(ctx)
	if err != nil {
		return nil, err
	}
	b.tabMu.Lock()
	order, ordered := orderTabs(b.tabOrder, pages)
	b.tabOrder = order
	b.tabMu.Unlock()
	cur := b.current()
	curID := ""
	if cur.alive() {
		curID = cur.targetID
	}
	tabs := make([]TabInfo, len(ordered))
	for i, p := range ordered {
		tabs[i] = TabInfo{Index: i + 1, ID: p.ID, Title: html.UnescapeString(p.Title), URL: p.URL, Active: p.ID == curID}
	}
	return tabs, nil
}

// ListTabs lists the open tabs in stable order; Active marks the tab the agent controls.
func (b *Browser) ListTabs(ctx context.Context) ([]TabInfo, error) {
	return b.tabs(ctx)
}

// resolveTab finds a tab by 1-based number ("2", "#2", "[2]"), "last", "current",
// a target id (or a unique prefix of at least 4 characters), or a unique piece of
// its URL or title.
func resolveTab(sel string, tabs []TabInfo) (TabInfo, error) {
	q := strings.TrimSpace(sel)
	q = strings.TrimPrefix(q, "#")
	q = strings.TrimSuffix(strings.TrimPrefix(q, "["), "]")
	q = strings.TrimSpace(q)
	if len(tabs) == 0 {
		return TabInfo{}, errors.New("no tabs are open")
	}
	if q == "" {
		return TabInfo{}, errors.New("which tab? pass a tab number from `tabs`, an id, or part of its URL/title")
	}
	if n, err := strconv.Atoi(q); err == nil {
		if n < 1 || n > len(tabs) {
			return TabInfo{}, fmt.Errorf("no tab #%d (%d open) — run `tabs`", n, len(tabs))
		}
		return tabs[n-1], nil
	}
	switch strings.ToLower(q) {
	case "last":
		return tabs[len(tabs)-1], nil
	case "first":
		return tabs[0], nil
	case "current", "active", "this":
		for _, t := range tabs {
			if t.Active {
				return t, nil
			}
		}
		return TabInfo{}, errors.New("no tab is attached right now")
	}
	for _, t := range tabs {
		if strings.EqualFold(t.ID, q) {
			return t, nil
		}
	}
	low := strings.ToLower(q)
	var hits []TabInfo
	if len(q) >= 4 {
		for _, t := range tabs {
			if strings.HasPrefix(strings.ToLower(t.ID), low) {
				hits = append(hits, t)
			}
		}
		if len(hits) == 1 {
			return hits[0], nil
		}
	}
	hits = hits[:0]
	for _, t := range tabs {
		if strings.Contains(strings.ToLower(t.URL), low) || strings.Contains(strings.ToLower(t.Title), low) {
			hits = append(hits, t)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return TabInfo{}, fmt.Errorf("no tab matches %q — run `tabs`", sel)
	}
	nums := make([]string, len(hits))
	for i, h := range hits {
		nums[i] = "#" + strconv.Itoa(h.Index)
	}
	return TabInfo{}, fmt.Errorf("%q matches tabs %s — use the tab number", sel, strings.Join(nums, ", "))
}

// targetWS returns the WebSocket URL of an open page target.
func (b *Browser) targetWS(ctx context.Context, id string) (string, error) {
	pages, err := b.listTargets(ctx)
	if err != nil {
		return "", err
	}
	for _, p := range pages {
		if p.ID == id {
			return p.WebSocketDebuggerURL, nil
		}
	}
	return "", fmt.Errorf("tab %s is gone", id)
}

// switchLocked brings a tab to the front and attaches the agent to it. Caller holds switchMu.
func (b *Browser) switchLocked(ctx context.Context, id string) error {
	if err := b.activateTarget(ctx, id); err != nil {
		return err
	}
	if cur := b.current(); cur.alive() && cur.targetID == id {
		return nil
	}
	wsURL, err := b.targetWS(ctx, id)
	if err != nil {
		return err
	}
	_, err = b.attach(ctx, id, wsURL)
	return err
}

func (b *Browser) tabOutcome(ctx context.Context, summary string) ActionOutcome {
	_, _ = b.CaptureFrame(ctx, 68)
	u, t := b.PageInfo(ctx)
	idx := 0
	if tabs, err := b.tabs(ctx); err == nil {
		for _, tab := range tabs {
			if tab.Active {
				idx = tab.Index
			}
		}
	}
	return ActionOutcome{
		Summary:   fmt.Sprintf(summary, idx, u, t),
		Changed:   true,
		URL:       u,
		Title:     t,
		ViewportW: b.cfg.Width,
		ViewportH: b.cfg.Height,
		Data:      map[string]any{"tab": idx},
	}
}

// NewTab opens a tab, makes it the agent's tab, and navigates it to url (if given).
func (b *Browser) NewTab(ctx context.Context, url string) (ActionOutcome, error) {
	if b.closed.Load() {
		return ActionOutcome{}, errBrowserClosed
	}
	b.switchMu.Lock()
	t, err := b.newTarget(ctx)
	if err == nil {
		_ = b.activateTarget(ctx, t.ID)
		_, err = b.attach(ctx, t.ID, t.WebSocketDebuggerURL)
	}
	b.switchMu.Unlock()
	if err != nil {
		return ActionOutcome{}, err
	}
	url = strings.TrimSpace(url)
	if url != "" && url != "about:blank" {
		out, err := b.Open(ctx, url)
		if err != nil {
			return out, err
		}
		o := b.tabOutcome(ctx, "opened tab #%d: %s (%q)")
		o.StopClass, o.StopReason = out.StopClass, out.StopReason
		return o, nil
	}
	return b.tabOutcome(ctx, "opened tab #%d: %s (%q)"), nil
}

// SwitchTab brings a tab to the front and points every later command (and the live
// stream) at it.
func (b *Browser) SwitchTab(ctx context.Context, sel string) (ActionOutcome, error) {
	if b.closed.Load() {
		return ActionOutcome{}, errBrowserClosed
	}
	b.switchMu.Lock()
	tabs, err := b.tabs(ctx)
	var target TabInfo
	if err == nil {
		target, err = resolveTab(sel, tabs)
	}
	if err == nil {
		err = b.switchLocked(ctx, target.ID)
	}
	b.switchMu.Unlock()
	if err != nil {
		return ActionOutcome{}, err
	}
	b.waitSettle(ctx, 2*time.Second)
	return b.tabOutcome(ctx, "switched to tab #%d: %s (%q)"), nil
}

// CloseTab closes a tab (the agent's own tab when sel is empty). Closing the agent's
// tab moves it to the neighbouring tab; closing the last tab leaves a blank one so the
// browser window stays open.
func (b *Browser) CloseTab(ctx context.Context, sel string) (ActionOutcome, error) {
	if b.closed.Load() {
		return ActionOutcome{}, errBrowserClosed
	}
	b.switchMu.Lock()
	victim, err := b.closeTabLocked(ctx, sel)
	b.switchMu.Unlock()
	if err != nil {
		return ActionOutcome{}, err
	}
	what := victim.URL
	if victim.Title != "" {
		what = fmt.Sprintf("%q", victim.Title)
	}
	o := b.tabOutcome(ctx, "now on tab #%d: %s (%q)")
	o.Summary = fmt.Sprintf("closed tab #%d %s; %s", victim.Index, what, o.Summary)
	return o, nil
}

func (b *Browser) closeTabLocked(ctx context.Context, sel string) (TabInfo, error) {
	tabs, err := b.tabs(ctx)
	if err != nil {
		return TabInfo{}, err
	}
	if strings.TrimSpace(sel) == "" {
		sel = "current"
	}
	victim, err := resolveTab(sel, tabs)
	if err != nil {
		return TabInfo{}, err
	}
	nextID := ""
	if len(tabs) == 1 {
		t, err := b.newTarget(ctx)
		if err != nil {
			return TabInfo{}, err
		}
		nextID = t.ID
	} else if victim.Active {
		i := victim.Index // 1-based Index, so tabs[i] is the tab to its right
		if i >= len(tabs) {
			i = len(tabs) - 2
		}
		nextID = tabs[i].ID
	}
	if nextID != "" {
		if err := b.switchLocked(ctx, nextID); err != nil {
			return TabInfo{}, err
		}
	}
	if err := b.closeTarget(ctx, victim.ID); err != nil {
		return TabInfo{}, err
	}
	b.tabMu.Lock()
	for i, id := range b.tabOrder {
		if id == victim.ID {
			b.tabOrder = append(b.tabOrder[:i], b.tabOrder[i+1:]...)
			break
		}
	}
	b.tabMu.Unlock()
	return victim, nil
}

// FollowForeground re-attaches the agent to the tab in front when a human (or a page)
// switched tabs, so the agent always works on what is on screen.
func (b *Browser) FollowForeground(ctx context.Context) {
	if b.closed.Load() {
		return
	}
	pages, err := b.listTargets(ctx)
	if err != nil || len(pages) == 0 {
		return
	}
	if cur := b.current(); cur.alive() && cur.targetID == pages[0].ID {
		return
	}
	b.switchMu.Lock()
	attached := false
	if cur := b.current(); !cur.alive() || cur.targetID != pages[0].ID {
		_, err := b.attach(ctx, pages[0].ID, pages[0].WebSocketDebuggerURL)
		attached = err == nil
	}
	b.switchMu.Unlock()
	if attached {
		_, _ = b.CaptureFrame(ctx, 68)
	}
}

// EnsureWindow raises the browser window, starting Chrome again (same profile, same
// DevTools port) if the user closed it.
func (b *Browser) EnsureWindow(ctx context.Context) error {
	if b.closed.Load() {
		return errBrowserClosed
	}
	b.switchMu.Lock()
	defer b.switchMu.Unlock()
	if pages, err := b.listTargets(ctx); err == nil && len(pages) > 0 {
		if err := b.activateTarget(ctx, pages[0].ID); err != nil {
			return err
		}
		_, err := b.attach(ctx, pages[0].ID, pages[0].WebSocketDebuggerURL)
		return err
	}
	s, err := b.reviveLocked(ctx)
	if err != nil {
		return err
	}
	return b.activateTarget(ctx, s.targetID)
}
