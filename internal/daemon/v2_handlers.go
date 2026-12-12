package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"karpat.cloud/karpat-computer/internal/policy"
	"karpat.cloud/karpat-computer/internal/routines"
	"karpat.cloud/karpat-computer/internal/skills"
	"karpat.cloud/karpat-computer/internal/vault"
)

func (s *Server) registerV2Routes(mux *http.ServeMux) {
	// Teach a Skill (hybrid semantic + visual recorder)
	mux.HandleFunc("/teach/start", s.requireAuth(s.handleTeachStart))
	mux.HandleFunc("/teach/status", s.requireAuth(s.handleTeachStatus))
	mux.HandleFunc("/teach/note", s.requireAuth(s.handleTeachNote))
	mux.HandleFunc("/teach/stop", s.requireAuth(s.handleTeachStop))
	mux.HandleFunc("/teach/discard", s.requireAuth(s.handleTeachDiscard))

	// Skills registry (SKILL.md + recipe.json + 1-click replay)
	mux.HandleFunc("/skills", s.requireAuth(s.handleSkillsRoot))
	mux.HandleFunc("/skills/", s.requireAuth(s.handleSkillBySlug))

	// Policy & live approvals
	mux.HandleFunc("/policy", s.requireAuth(s.handlePolicyGet))
	mux.HandleFunc("/policy/mode", s.requireAuth(s.handlePolicyMode))
	mux.HandleFunc("/policy/rules", s.requireAuth(s.handlePolicyRules))
	mux.HandleFunc("/policy/rules/", s.requireAuth(s.handlePolicyRuleDelete))
	mux.HandleFunc("/approvals/", s.requireAuth(s.handleApprovalResolve))

	// Zero-knowledge local AES-256-GCM Vault
	mux.HandleFunc("/vault", s.requireAuth(s.handleVaultRoot))
	mux.HandleFunc("/vault/", s.requireAuth(s.handleVaultByID))

	// Routines cron scheduler
	mux.HandleFunc("/routines", s.requireAuth(s.handleRoutinesRoot))
	mux.HandleFunc("/routines/", s.requireAuth(s.handleRoutineByID))

	// Artifact library & clipboard image paste
	mux.HandleFunc("/library", s.requireAuth(s.handleLibraryList))
	mux.HandleFunc("/library/file", s.requireAuth(s.handleLibraryFile))
	mux.HandleFunc("/input/paste-image", s.requireAuth(s.handlePasteImage))

	// Full Desktop mode (Xvfb + XFCE/Openbox + x11vnc WebSocket bridge)
	mux.HandleFunc("/desktop/status", s.requireAuth(s.handleDesktopStatus))
	mux.HandleFunc("/desktop/launch", s.requireAuth(s.handleDesktopLaunch))
	mux.HandleFunc("/vnc", s.requireAuth(s.handleVNC))
}

// --- Teach a Skill handlers ---

func (s *Server) handleTeachStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	// Automatically enable Take Over so the human can immediately click/type on the computer while teaching!
	s.hold.TakeOver("teaching")
	st := s.recorder.Start()
	if s.browser != nil {
		u, _ := s.browser.PageInfo(r.Context())
		if u != "" && u != "about:blank" {
			s.recorder.Record(skills.RawEvent{Kind: skills.StepNavigate, URL: u})
			st = s.recorder.Status()
		}
	}
	s.recordAction("teach.start", "Teach a Skill recording started (human has control)", nil, "", "", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": st, "held": true})
}

func (s *Server) handleTeachStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": s.recorder.Status()})
}

func (s *Server) handleTeachNote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var req struct {
		Note string `json:"note"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req)
	note := strings.TrimSpace(req.Note)
	if note == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "note required"})
		return
	}
	if !s.recorder.Record(skills.RawEvent{Kind: skills.StepNote, Note: note}) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "not currently recording"})
		return
	}
	s.recordAction("teach.note", "teach note: "+note, nil, "", "", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": s.recorder.Status()})
}

func (s *Server) handleTeachStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&req)
	sk, keyframes, err := s.recorder.StopAndBuild(req.Name, req.Description)
	if err != nil {
		s.hold.HandBack()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if err := s.skills.Save(sk, keyframes); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.hold.HandBack()
	if s.browser != nil {
		s.browser.InvalidateRefs()
	}
	s.recordAction("teach.saved", fmt.Sprintf("learned skill %q (%d steps -> SKILL.md)", sk.Name, len(sk.Steps)), nil, "", "", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skill": sk})
}

func (s *Server) handleTeachDiscard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	s.recorder.Discard()
	s.hold.HandBack()
	s.recordAction("teach.discard", "Teach a Skill recording discarded", nil, "", "", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Skills Registry handlers ---

func (s *Server) handleSkillsRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.skills.List()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skills": list})
	case http.MethodPost:
		var req struct {
			Slug        string              `json:"slug"`
			Name        string              `json:"name"`
			Description string              `json:"description"`
			SkillMD     string              `json:"skill_md"`
			Steps       []skills.RecipeStep `json:"steps"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512*1024)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON"})
			return
		}
		if strings.TrimSpace(req.Name) == "" && strings.TrimSpace(req.Slug) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "name or slug required"})
			return
		}
		sk := &skills.Skill{
			Slug:        req.Slug,
			Name:        req.Name,
			Description: req.Description,
			SkillMD:     req.SkillMD,
			Steps:       req.Steps,
			Source:      "manual",
		}
		if err := s.skills.Save(sk, nil); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		s.recordAction("skill.save", fmt.Sprintf("saved skill %q (%s)", sk.Name, sk.Slug), nil, "", "", "", "")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skill": sk})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
	}
}

func (s *Server) handleSkillBySlug(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/skills/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "skill slug required"})
		return
	}
	slug := parts[0]

	if len(parts) == 2 && parts[1] == "run" && r.Method == http.MethodPost {
		res := s.runSkillRecipe(r.Context(), slug, nil)
		writeJSON(w, http.StatusOK, res)
		return
	}

	switch r.Method {
	case http.MethodGet:
		sk, err := s.skills.Get(slug)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skill": sk})
	case http.MethodDelete:
		if err := s.skills.Delete(slug); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		s.recordAction("skill.delete", "deleted skill "+slug, nil, "", "", "", "")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
	}
}

// runSkillRecipe replays a learned skill's recipe.json deterministically (fast mode, zero LLM tokens!),
// supporting optional {{key}} template arguments and stopping cleanly if a selector moved or human takeover is active.
func (s *Server) runSkillRecipe(ctx context.Context, slug string, params map[string]string) CmdResponse {
	subst := func(raw string) string {
		if len(params) == 0 || !strings.Contains(raw, "{{") {
			return raw
		}
		out := raw
		for k, v := range params {
			out = strings.ReplaceAll(out, "{{"+k+"}}", v)
		}
		return out
	}
	sk, err := s.skills.Get(slug)
	if err != nil {
		return CmdResponse{OK: false, Out: "error: " + err.Error()}
	}
	if len(sk.Steps) == 0 {
		return CmdResponse{
			OK:   true,
			Out:  fmt.Sprintf("skill %q is a SKILL.md guide with 0 deterministic recipe steps — follow its instructions:\n\n%s", sk.Name, subst(sk.SkillMD)),
			Data: map[string]any{"slug": sk.Slug, "skill_md": subst(sk.SkillMD)},
		}
	}

	var logLines []string
	completed := 0
	for _, st := range sk.Steps {
		if held, who, _ := s.hold.Snapshot(); held {
			return CmdResponse{
				OK:  false,
				Out: fmt.Sprintf("paused skill %q at step %d: %s has control", sk.Name, st.Index, who),
				Data: map[string]any{
					"completed_steps": completed,
					"total_steps":     len(sk.Steps),
					"human_has_control": true,
				},
			}
		}
		switch st.Kind {
		case skills.StepNavigate:
			if s.browser == nil {
				return CmdResponse{OK: false, Out: "error: browser unavailable"}
			}
			out, err := s.browser.Open(ctx, subst(st.URL))
			if err != nil {
				return CmdResponse{OK: false, Out: fmt.Sprintf("step %d (open %s) failed: %v", st.Index, st.URL, err)}
			}
			logLines = append(logLines, fmt.Sprintf("step %d: %s", st.Index, out.Summary))
		case skills.StepClick:
			if s.browser == nil {
				return CmdResponse{OK: false, Out: "error: browser unavailable"}
			}
			if st.Selector == "" {
				logLines = append(logLines, fmt.Sprintf("step %d: skipped click (no selector — use LLM ref fallback)", st.Index))
				continue
			}
			out, err := s.browser.ClickSelector(ctx, st.Selector)
			if err != nil {
				return CmdResponse{OK: false, Out: fmt.Sprintf("step %d (click %s) failed (layout changed — fall back to SKILL.md): %v", st.Index, st.Selector, err)}
			}
			logLines = append(logLines, fmt.Sprintf("step %d: %s", st.Index, out.Summary))
		case skills.StepFill:
			if s.browser == nil {
				return CmdResponse{OK: false, Out: "error: browser unavailable"}
			}
			if st.Selector == "" {
				continue
			}
			out, err := s.browser.FillSelector(ctx, st.Selector, subst(st.Value))
			if err != nil {
				return CmdResponse{OK: false, Out: fmt.Sprintf("step %d (fill %s) failed: %v", st.Index, st.Selector, err)}
			}
			logLines = append(logLines, fmt.Sprintf("step %d: %s", st.Index, out.Summary))
		case skills.StepVault:
			if s.browser == nil {
				return CmdResponse{OK: false, Out: "error: browser unavailable"}
			}
			secretVal, lbl, err := s.vault.ResolveField(st.VaultDomain, st.VaultField)
			if err != nil {
				return CmdResponse{
					OK:  false,
					Out: fmt.Sprintf("step %d needs encrypted Vault login for %q (%s) — add it in Vault or click Take Over", st.Index, st.VaultDomain, st.VaultField),
				}
			}
			if _, err := s.browser.FillSelector(ctx, st.Selector, secretVal); err != nil {
				return CmdResponse{OK: false, Out: fmt.Sprintf("step %d vault fill failed: %v", st.Index, err)}
			}
			logLines = append(logLines, fmt.Sprintf("step %d: vault-filled %s [redacted]", st.Index, lbl))
		case skills.StepPress:
			if s.browser != nil && st.Key != "" {
				out, _ := s.browser.PressKey(ctx, st.Key)
				logLines = append(logLines, fmt.Sprintf("step %d: %s", st.Index, out.Summary))
			}
		case skills.StepScroll:
			if s.browser != nil {
				out, _ := s.browser.Scroll(ctx, st.Value, 520)
				logLines = append(logLines, fmt.Sprintf("step %d: %s", st.Index, out.Summary))
			}
		case skills.StepExec:
			res := s.runShellExec(ctx, []string{subst(st.Command)}, nil)
			if !res.OK {
				return CmdResponse{OK: false, Out: fmt.Sprintf("step %d (exec) failed: %s", st.Index, res.Out)}
			}
			logLines = append(logLines, fmt.Sprintf("step %d: exec ok (%s)", st.Index, st.Command))
		case skills.StepNote:
			logLines = append(logLines, fmt.Sprintf("step %d: note: %s", st.Index, st.Note))
		}
		completed++
	}

	summary := fmt.Sprintf("replayed skill %q (%d/%d steps):\n%s", sk.Name, completed, len(sk.Steps), strings.Join(logLines, "\n"))
	s.recordAction("skill.run", fmt.Sprintf("replayed skill %q (%d steps)", sk.Name, completed), nil, "", "", "", "")
	return CmdResponse{
		OK:  true,
		Out: summary,
		Data: map[string]any{
			"slug":            sk.Slug,
			"completed_steps": completed,
			"total_steps":     len(sk.Steps),
		},
	}
}

// --- Policy & Approval handlers ---

func (s *Server) handlePolicyGet(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"policy":  s.policy.Config(),
		"pending": s.policy.ListPending(),
	})
}

func (s *Server) handlePolicyMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var req struct {
		Mode policy.ReviewMode `json:"mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON"})
		return
	}
	if err := s.policy.SetMode(req.Mode); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.recordAction("policy.mode", "review mode changed to "+string(req.Mode), nil, "", "", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "policy": s.policy.Config()})
}

func (s *Server) handlePolicyRules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var req struct {
		List   string `json:"list"`
		Domain string `json:"domain"`
		Action string `json:"action"`
		Note   string `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON"})
		return
	}
	rule, err := s.policy.AddRule(req.List, policy.Rule{
		Domain: req.Domain,
		Action: req.Action,
		Note:   req.Note,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.recordAction("policy.rule", fmt.Sprintf("added %s rule (%s %s)", req.List, rule.Domain, rule.Action), nil, "", "", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rule": rule, "policy": s.policy.Config()})
}

func (s *Server) handlePolicyRuleDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/policy/rules/")
	if err := s.policy.DeleteRule(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "policy": s.policy.Config()})
}

func (s *Server) handleApprovalResolve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/approvals/")
	var req struct {
		Decision string `json:"decision"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON"})
		return
	}
	p, err := s.policy.Resolve(id, req.Decision)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if req.Decision == "takeover" {
		s.hold.TakeOver("human")
	}
	s.recordAction("approval."+req.Decision, fmt.Sprintf("human %s %s (%s)", req.Decision, p.Cmd, p.Target), nil, "", "", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pending": s.policy.ListPending()})
}

// --- Encrypted Vault handlers ---

func (s *Server) handleVaultRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		kind := vault.ItemKind(r.URL.Query().Get("kind"))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": s.vault.ListRedacted(kind)})
	case http.MethodPost:
		var it vault.Item
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&it); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON"})
			return
		}
		red, err := s.vault.Upsert(it)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		s.recordAction("vault.save", fmt.Sprintf("saved encrypted vault %s: %s", red.Kind, red.Label), nil, "", "", "", "")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": red})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
	}
}

func (s *Server) handleVaultByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/vault/")
	if err := s.vault.Delete(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Routines Cron handlers ---

func (s *Server) handleRoutinesRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "routines": s.routines.List()})
	case http.MethodPost:
		var rt routines.Routine
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&rt); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON"})
			return
		}
		created, err := s.routines.Create(rt)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		s.recordAction("routine.create", fmt.Sprintf("scheduled routine %q (%s)", created.Name, created.Schedule), nil, "", "", "", "")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "routine": created})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
	}
}

func (s *Server) handleRoutineByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/routines/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false})
		return
	}
	id := parts[0]

	if len(parts) == 2 && parts[1] == "toggle" && r.Method == http.MethodPost {
		var req struct {
			Enabled bool `json:"enabled"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
		rt, err := s.routines.Toggle(id, req.Enabled)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "routine": rt})
		return
	}

	if len(parts) == 2 && parts[1] == "run" && r.Method == http.MethodPost {
		rt, err := s.routines.RunNow(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "routine": rt})
		return
	}

	if r.Method == http.MethodDelete {
		if err := s.routines.Delete(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
}

// --- Artifact Library handlers ---

// handlePasteImage receives a clipboard/dropped image (PNG/JPEG/WebP/GIF), saves it in the
// Artifact Library (uploads/), and either attaches it to a Steer note for the agent OR pastes
// it directly into the live remote browser page.
func (s *Server) handlePasteImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	var req struct {
		Filename      string `json:"filename"`
		Mime          string `json:"mime"`
		DataB64       string `json:"data_b64"`
		AttachToSteer bool   `json:"attach_to_steer"`
		SteerNote     string `json:"steer_note"`
	}
	// Cap upload at 16 MB encoded (~12 MB raw image)
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid or oversized image payload"})
		return
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.DataB64))
	if err != nil || len(raw) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid base64 image"})
		return
	}
	ext := ".png"
	switch strings.ToLower(strings.TrimSpace(req.Mime)) {
	case "image/jpeg", "image/jpg":
		ext = ".jpg"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		ext = ".gif"
	default:
		req.Mime = "image/png"
	}
	baseName := fmt.Sprintf("paste-%s%s", time.Now().UTC().Format("20060102-150405"), ext)
	if req.Filename != "" {
		clean := filepath.Base(strings.TrimSpace(req.Filename))
		if clean != "" && clean != "." && clean != ".." && len(clean) <= 64 {
			baseName = fmt.Sprintf("%s-%s", time.Now().UTC().Format("150405"), clean)
		}
	}
	relPath, err := s.library.SaveBytes(filepath.Join("uploads", baseName), raw)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	absPath, _ := s.library.ResolveSafe(relPath)

	if req.AttachToSteer {
		note := fmt.Sprintf("[attached image: %s]", absPath)
		if t := strings.TrimSpace(req.SteerNote); t != "" {
			note = t + " " + note
		}
		s.hold.AddSteer(note)
		s.recordAction("steer.image", fmt.Sprintf("attached image (%s, %d KB) to agent steer", relPath, max(1, len(raw)/1024)), nil, "", "", "", "")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"rel_path": relPath,
			"abs_path": absPath,
			"message":  "Saved to Files and attached to agent steer",
		})
		return
	}

	msg := fmt.Sprintf("Saved %s (%d KB) to Files", relPath, max(1, len(raw)/1024))
	if s.isDesktopRunning() {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		if err := s.desktop.PasteImageClipboard(ctx, req.Mime, raw); err == nil {
			msg = fmt.Sprintf("Pasted %s (%d KB) via X11 clipboard & saved to Files", baseName, max(1, len(raw)/1024))
			s.recordAction("human.paste_image", msg, nil, "", "", "", "")
		} else if s.browser != nil {
			if out, berr := s.browser.PasteImage(ctx, baseName, req.Mime, raw, absPath); berr == nil {
				msg = out.Summary
				s.recordAction("human.paste_image", out.Summary, nil, out.URL, out.Title, "", "")
			}
		}
	} else if s.browser != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		out, err := s.browser.PasteImage(ctx, baseName, req.Mime, raw, absPath)
		if err == nil {
			msg = out.Summary
			s.recordAction("human.paste_image", out.Summary, nil, out.URL, out.Title, "", "")
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"rel_path": relPath,
		"abs_path": absPath,
		"message":  msg,
	})
}

func (s *Server) handleLibraryList(w http.ResponseWriter, r *http.Request) {
	cat := r.URL.Query().Get("category")
	q := r.URL.Query().Get("q")
	items, err := s.library.List(cat, q)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "root": s.library.Root(), "artifacts": items})
}

func (s *Server) handleLibraryFile(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	abs, err := s.library.ResolveSafe(rel)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if r.URL.Query().Get("download") == "1" || isDangerousInlineExt(abs) {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(abs)))
	}
	http.ServeFile(w, r, abs)
}

// --- Full Desktop & VNC Websockify handlers ---

func (s *Server) handleDesktopStatus(w http.ResponseWriter, _ *http.Request) {
	if s.desktop == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "desktop": map[string]any{"enabled": false, "running": false}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "desktop": s.desktop.Status()})
}

func (s *Server) handleDesktopLaunch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false})
		return
	}
	if s.desktop == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "desktop mode disabled"})
		return
	}
	var req struct {
		Command string `json:"command"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req)
	if err := s.desktop.LaunchApp(req.Command); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.recordAction("desktop.launch", "launched desktop app: "+req.Command, nil, "", "", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleVNC(w http.ResponseWriter, r *http.Request) {
	if s.desktop == nil {
		http.Error(w, "desktop mode not enabled", http.StatusServiceUnavailable)
		return
	}
	s.desktop.HandleWebsockify(w, r)
}

// executeRoutine runs a scheduled routine using the daemon's own skill runner, shell exec, or browser open.
func (s *Server) executeRoutine(ctx context.Context, rt routines.Routine) (bool, string) {
	if rt.SkillSlug != "" {
		res := s.ExecuteCmd(ctx, CmdRequest{Cmd: "skill_run", Args: []string{rt.SkillSlug}})
		return res.OK, res.Out
	}
	if rt.Command != "" {
		res := s.ExecuteCmd(ctx, CmdRequest{Cmd: "exec", Args: []string{rt.Command}})
		return res.OK, res.Out
	}
	if rt.URL != "" {
		res := s.ExecuteCmd(ctx, CmdRequest{Cmd: "open", Args: []string{rt.URL}})
		return res.OK, res.Out
	}
	return false, "routine had no action"
}

// execRoutineNowLocked executes a saved routine immediately without re-acquiring cmdMu.
func (s *Server) execRoutineNowLocked(ctx context.Context, id string) CmdResponse {
	var target *routines.Routine
	for _, r := range s.routines.List() {
		if r.ID == id {
			cp := r
			target = &cp
			break
		}
	}
	if target == nil {
		return CmdResponse{
			OK:  false,
			Out: fmt.Sprintf("error: routine %q not found", id),
			Data: map[string]any{
				"structured_error": true,
				"code":             "not_found",
				"found":            false,
				"routine_id":       id,
				"error":            fmt.Sprintf("routine %q not found", id),
			},
		}
	}
	var res CmdResponse
	switch {
	case target.SkillSlug != "":
		res = s.runSkillRecipe(ctx, target.SkillSlug, nil)
	case target.Command != "":
		res = s.runShellExec(ctx, []string{target.Command}, nil)
	case target.URL != "":
		res = s.dispatchLocked(ctx, "open", []string{target.URL}, nil)
	default:
		return CmdResponse{OK: false, Out: "error: routine has no action"}
	}
	s.recordAction("routine.run", fmt.Sprintf("ran routine %q (%s): ok=%v", target.Name, target.ID, res.OK), nil, "", "", "", "")
	return res
}

// maybeSaveShotArtifact stores a copy of agent screenshots in the Artifact Library so they show up in /view.
func (s *Server) maybeSaveShotArtifact(jpeg []byte) {
	if s.library == nil || len(jpeg) == 0 {
		return
	}
	name := fmt.Sprintf("screenshots/shot-%s.jpg", time.Now().UTC().Format("20060102-150405"))
	_, _ = s.library.SaveBytes(name, jpeg)
}

func defaultDataDir() string {
	if d := strings.TrimSpace(os.Getenv("KC_DATA_DIR")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		return filepath.Join(home, ".karpat-computer")
	}
	return filepath.Join(os.TempDir(), "karpat-computer-data")
}
