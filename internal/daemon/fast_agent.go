package daemon

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"karpat.cloud/karpat-computer/internal/desktop"
)

// execObserve implements fast accessibility-first perception (Vercel agent-browser style)
// with automatic visual screenshot fallback for edge cases where accessibility is sparse
// (<3 interactive refs — e.g. Canvas/WebGL/PDF/custom widgets) OR when a non-browser native
// Linux app window (Terminal, Files, etc.) is focused on the desktop.
func (s *Server) execObserve(ctx context.Context, opts map[string]any) CmdResponse {
	interactive := true
	if v, ok := opts["interactive"].(bool); ok {
		interactive = v
	}
	allowFallback := true
	if v, ok := opts["fallback_screenshot"].(bool); ok {
		allowFallback = v
	}
	includeImage := true
	if v, ok := opts["include_image"].(bool); ok {
		includeImage = v
	}

	var wins []desktop.WindowInfo
	browserFocused := true
	var activeWin *desktop.WindowInfo
	if s.isDesktopRunning() {
		wins = s.desktop.ListWindows(ctx)
		browserFocused, activeWin = desktop.IsBrowserFocused(wins)
	}

	maxLines := 150
	if !interactive {
		maxLines = 300
	}

	var sb strings.Builder
	var u, t, stopCls, stopRsn string
	refCount := 0
	truncated := 0

	if len(wins) > 0 {
		sb.WriteString("Desktop windows:\n")
		for _, w := range wins {
			mark := " "
			if w.Active {
				mark = "*"
			}
			fmt.Fprintf(&sb, "%s [%s] %s\n", mark, w.Class, w.Title)
		}
	}

	if s.browser != nil {
		res, urlStr, titleStr, err := s.browser.Snapshot(ctx, interactive, maxLines)
		if err == nil {
			u, t = urlStr, titleStr
			refCount = len(res.Refs)
			truncated = res.Truncated
			stopCls, stopRsn = res.StopClass, res.StopReason
			fmt.Fprintf(&sb, "URL: %s\nTitle: %s\n", u, t)
			if stopCls != "" {
				fmt.Fprintf(&sb, "STOP [%s]: %s\n", stopCls, stopRsn)
			}
			if len(res.Lines) == 0 {
				sb.WriteString("(no interactive accessibility controls found)\n")
			} else {
				sb.WriteString(strings.Join(res.Lines, "\n"))
				if truncated > 0 {
					fmt.Fprintf(&sb, "\n... (+%d more lines truncated)", truncated)
				}
				sb.WriteString("\n")
			}
		} else {
			fmt.Fprintf(&sb, "Browser snapshot unavailable: %v\n", err)
		}
	}

	// Smart auto-fallback: only take a screenshot when accessibility is insufficient
	// (native non-browser app focused, or <3 interactive refs on a canvas/PDF/custom page).
	fallbackReason := ""
	if allowFallback {
		if !browserFocused && activeWin != nil {
			fallbackReason = fmt.Sprintf("non-browser desktop window focused (%s: %s)", activeWin.Class, activeWin.Title)
		} else if refCount < 3 {
			fallbackReason = fmt.Sprintf("sparse accessibility tree (%d interactive refs)", refCount)
		}
	}

	data := map[string]any{
		"url":             u,
		"title":           t,
		"ref_count":       refCount,
		"truncated":       truncated,
		"stop_class":      stopCls,
		"stop_reason":     stopRsn,
		"browser_focused": browserFocused,
		"mode":            "accessibility",
	}
	if len(wins) > 0 {
		data["windows"] = wins
	}

	if fallbackReason != "" {
		data["mode"] = "accessibility+screenshot_fallback"
		data["fallback_reason"] = fallbackReason
		fmt.Fprintf(&sb, "[auto-fallback: %s — screenshot captured]\n", fallbackReason)
		if includeImage {
			var jpeg []byte
			var serr error
			if !browserFocused && s.isDesktopRunning() {
				jpeg, serr = s.desktop.CaptureFrame(ctx, 72)
			} else if s.browser != nil {
				jpeg, serr = s.browser.CaptureFrame(ctx, 72)
			}
			if serr == nil && len(jpeg) > 0 {
				data["image_b64"] = base64.StdEncoding.EncodeToString(jpeg)
				data["bytes"] = len(jpeg)
			}
		} else if s.browser != nil && refCount < 3 {
			// Text-only LLM fallback: include visible page text when AX is sparse.
			txt, _, _ := s.browser.ReadText(ctx, 1800)
			if strings.TrimSpace(txt) != "" {
				sb.WriteString("Visible text fallback:\n")
				sb.WriteString(txt)
			}
		}
	}

	s.recordAction("observe", fmt.Sprintf("observe (%s, %d refs) on %s", data["mode"], refCount, u), nil, u, t, stopCls, stopRsn)
	return CmdResponse{
		OK:   true,
		Out:  strings.TrimSpace(sb.String()),
		Data: data,
	}
}

// execBatchDo runs up to 20 chained browser/desktop actions in a single tool call,
// cutting LLM round-trip latency dramatically while stopping immediately on any
// STOP safety gate (auth/2FA/CAPTCHA/payment) or step error.
func (s *Server) execBatchDo(ctx context.Context, opts map[string]any) CmdResponse {
	rawSteps, _ := opts["steps"].([]any)
	if len(rawSteps) == 0 {
		return CmdResponse{OK: false, Out: "error: computer_do requires a non-empty steps array"}
	}
	if len(rawSteps) > 20 {
		rawSteps = rawSteps[:20]
	}

	wantObserve := true
	if v, ok := opts["observe"].(bool); ok {
		wantObserve = v
	}
	includeImage := true
	if v, ok := opts["include_image"].(bool); ok {
		includeImage = v
	}

	var lines []string
	var lastData map[string]any
	for i, item := range rawSteps {
		m, ok := item.(map[string]any)
		if !ok {
			return CmdResponse{OK: false, Out: fmt.Sprintf("error: step %d must be an object", i+1)}
		}
		stepCmd := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["cmd"])))
		if stepCmd == "" || stepCmd == "<nil>" {
			stepCmd = strings.ToLower(strings.TrimSpace(fmt.Sprint(m["action"])))
		}
		if stepCmd == "" || stepCmd == "<nil>" || stepCmd == "do" {
			return CmdResponse{OK: false, Out: fmt.Sprintf("error: step %d has invalid cmd", i+1)}
		}
		var stepArgs []string
		if arr, ok := m["args"].([]any); ok {
			for _, a := range arr {
				stepArgs = append(stepArgs, fmt.Sprint(a))
			}
		} else {
			// Ergonomic shorthand fields so LLMs can write {cmd:"fill", ref:"e3", text:"hi", enter:true}
			for _, k := range []string{"url", "ref", "tab", "key", "direction", "text", "option", "command", "x", "y"} {
				if v, exists := m[k]; exists && v != nil && fmt.Sprint(v) != "" {
					stepArgs = append(stepArgs, fmt.Sprint(v))
				}
			}
		}
		stepOpts := map[string]any{}
		if v, ok := m["enter"].(bool); ok {
			stepOpts["enter"] = v
		}
		if v, ok := m["interactive"].(bool); ok {
			stepOpts["interactive"] = v
		}

		res := s.dispatchLocked(ctx, stepCmd, stepArgs, stepOpts)
		lines = append(lines, fmt.Sprintf("%d. [%s] %s", i+1, stepCmd, res.Out))
		lastData = res.Data
		if !res.OK {
			return CmdResponse{
				OK:   false,
				Out:  strings.Join(lines, "\n"),
				Data: lastData,
			}
		}
		if stopCls, _ := res.Data["stop_class"].(string); stopCls != "" {
			return CmdResponse{
				OK:   true,
				Out:  strings.Join(lines, "\n"),
				Data: res.Data,
			}
		}
	}

	if wantObserve {
		obs := s.execObserve(ctx, map[string]any{
			"interactive":         true,
			"fallback_screenshot": true,
			"include_image":       includeImage,
		})
		lines = append(lines, "---\n"+obs.Out)
		return CmdResponse{
			OK:   true,
			Out:  strings.Join(lines, "\n"),
			Data: obs.Data,
		}
	}
	return CmdResponse{
		OK:   true,
		Out:  strings.Join(lines, "\n"),
		Data: lastData,
	}
}

func (s *Server) maybeAppendSnapshot(ctx context.Context, resp CmdResponse, opts map[string]any) CmdResponse {
	if !resp.OK || opts == nil {
		return resp
	}
	want, _ := opts["snapshot"].(bool)
	if !want {
		return resp
	}
	// Don't take a snapshot if a STOP safety class already fired.
	if stopCls, _ := resp.Data["stop_class"].(string); stopCls != "" {
		return resp
	}
	includeImg := true
	if v, ok := opts["include_image"].(bool); ok {
		includeImg = v
	}
	obs := s.execObserve(ctx, map[string]any{
		"interactive":         true,
		"fallback_screenshot": true,
		"include_image":       includeImg,
	})
	if obs.OK {
		resp.Out = resp.Out + "\n---\n" + obs.Out
		if resp.Data == nil {
			resp.Data = map[string]any{}
		}
		for k, v := range obs.Data {
			if _, exists := resp.Data[k]; !exists || k == "image_b64" || k == "ref_count" || k == "mode" || k == "fallback_reason" {
				resp.Data[k] = v
			}
		}
	}
	return resp
}
