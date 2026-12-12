package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"karpat.cloud/karpat-computer/internal/vault"
)

// DialogField defines one typed control inside an interactive inline dialog
// rendered natively in OpenCode Desktop (or the standalone viewer).
type DialogField struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Type        string   `json:"type"` // "text" | "password" | "textarea" | "select" | "checkbox"
	Placeholder string   `json:"placeholder,omitempty"`
	Options     []string `json:"options,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
}

// DialogRequest is a pending human-in-the-loop modal pushed live over SSE to
// OpenCode Desktop and /view.
type DialogRequest struct {
	ID          string        `json:"id"`
	Kind        string        `json:"kind"` // "vault" | "dialog"
	Title       string        `json:"title"`
	Description string        `json:"description,omitempty"`
	Domain      string        `json:"domain,omitempty"`
	Label       string        `json:"label,omitempty"`
	VaultKind   string        `json:"vault_kind,omitempty"` // "login" | "api_key" | "contact"
	SaveToVault bool          `json:"save_to_vault,omitempty"`
	Fields      []DialogField `json:"fields"`
	SubmitLabel string        `json:"submit_label,omitempty"`
	CancelLabel string        `json:"cancel_label,omitempty"`
	Actions     []string      `json:"actions,omitempty"`
	CreatedAt   int64         `json:"created_at"`
}

// DialogResolution is the sanitized outcome returned to the waiting AI agent.
// Any password/secret submitted by the human is encrypted into vault.enc on the
// VPS and NEVER returned in Values.
type DialogResolution struct {
	Cancelled bool                `json:"cancelled,omitempty"`
	Action    string              `json:"action,omitempty"`
	Values    map[string]string   `json:"values,omitempty"`
	VaultItem *vault.RedactedItem `json:"vault_item,omitempty"`
}

type pendingDialog struct {
	req DialogRequest
	ch  chan DialogResolution
}

type dialogHub struct {
	mu      sync.Mutex
	pending map[string]*pendingDialog
}

func newDialogHub() *dialogHub {
	return &dialogHub{pending: make(map[string]*pendingDialog)}
}

func (h *dialogHub) create(req DialogRequest) *pendingDialog {
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.ID == "" {
		b := make([]byte, 6)
		_, _ = rand.Read(b)
		req.ID = "dlg_" + hex.EncodeToString(b)
	}
	if req.CreatedAt == 0 {
		req.CreatedAt = time.Now().Unix()
	}
	p := &pendingDialog{
		req: req,
		ch:  make(chan DialogResolution, 1),
	}
	h.pending[req.ID] = p
	return p
}

func (h *dialogHub) list() []DialogRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]DialogRequest, 0, len(h.pending))
	for _, p := range h.pending {
		out = append(out, p.req)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

func (h *dialogHub) take(id string) (*pendingDialog, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.pending[id]
	if ok {
		delete(h.pending, id)
	}
	return p, ok
}

func (h *dialogHub) remove(id string) {
	h.mu.Lock()
	delete(h.pending, id)
	h.mu.Unlock()
}

// registerDialogRoutes exposes /dialogs (list pending) and /dialogs/{id}/resolve|cancel.
func (s *Server) registerDialogRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/dialogs", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dialogs": s.dialogs.list()})
	}))

	mux.HandleFunc("/dialogs/", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
			return
		}
		trimmed := strings.TrimPrefix(r.URL.Path, "/dialogs/")
		parts := strings.Split(trimmed, "/")
		if len(parts) != 2 || parts[0] == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "expected /dialogs/{id}/resolve or /cancel"})
			return
		}
		id, verb := parts[0], parts[1]
		p, ok := s.dialogs.take(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "dialog already closed or unknown"})
			return
		}

		if verb == "cancel" {
			p.ch <- DialogResolution{Cancelled: true, Action: "cancel"}
			s.recordAction("dialog.closed", "dialog cancelled: "+p.req.Title, nil, "", "", "", "")
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": true})
			return
		}
		if verb != "resolve" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown dialog action"})
			return
		}

		var body struct {
			Action string            `json:"action"`
			Values map[string]string `json:"values"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
			return
		}
		if body.Action == "" {
			body.Action = "submit"
		}

		res := DialogResolution{
			Action: body.Action,
			Values: map[string]string{},
		}

		// Determine secret fields and whether to persist into the encrypted VPS Vault.
		// Always redact any sensitive-named field even if caller forgot type="password".
		secretFields := map[string]bool{"password": true, "secret": true, "api_key": true, "token": true}
		isSensitiveFieldName := func(name string) bool {
			low := strings.ToLower(strings.TrimSpace(name))
			for _, sub := range []string{"pass", "secret", "token", "api_key", "apikey", "cvv", "cvc", "card_number", "pin", "ssn", "otp", "private_key"} {
				if strings.Contains(low, sub) {
					return true
				}
			}
			return false
		}
		hasSecretField := false
		for _, f := range p.req.Fields {
			if f.Type == "password" || isSensitiveFieldName(f.Name) {
				secretFields[f.Name] = true
				hasSecretField = true
			}
		}
		for k := range body.Values {
			if isSensitiveFieldName(k) {
				secretFields[k] = true
				hasSecretField = true
			}
		}

		shouldVault := p.req.Kind == "vault" || p.req.SaveToVault || hasSecretField
		var savedRedacted *vault.RedactedItem
		if shouldVault && s.vault != nil && len(body.Values) > 0 {
			vk := vault.ItemKind(p.req.VaultKind)
			if vk == "" {
				if body.Values["secret"] != "" || body.Values["api_key"] != "" {
					vk = vault.KindAPIKey
				} else if body.Values["full_name"] != "" || body.Values["address"] != "" {
					vk = vault.KindContact
				} else {
					vk = vault.KindLogin
				}
			}
			domain := strings.TrimSpace(body.Values["domain"])
			if domain == "" {
				domain = p.req.Domain
			}
			label := strings.TrimSpace(body.Values["label"])
			if label == "" {
				label = p.req.Label
			}
			if label == "" {
				label = domain
			}
			if label == "" {
				label = p.req.Title
			}
			secretVal := body.Values["secret"]
			if secretVal == "" {
				secretVal = body.Values["api_key"]
			}
			if secretVal == "" {
				secretVal = body.Values["token"]
			}
			pwVal := body.Values["password"]
			// Capture any custom password-typed field into Password/Secret too.
			if pwVal == "" && secretVal == "" {
				for _, f := range p.req.Fields {
					if f.Type == "password" && body.Values[f.Name] != "" {
						if vk == vault.KindAPIKey {
							secretVal = body.Values[f.Name]
						} else {
							pwVal = body.Values[f.Name]
						}
						break
					}
				}
			}

			it := vault.Item{
				Kind:     vk,
				Domain:   domain,
				Label:    label,
				Username: strings.TrimSpace(body.Values["username"]),
				Email:    strings.TrimSpace(body.Values["email"]),
				Password: pwVal,
				Secret:   secretVal,
				FullName: strings.TrimSpace(body.Values["full_name"]),
				Phone:    strings.TrimSpace(body.Values["phone"]),
				Address:  strings.TrimSpace(body.Values["address"]),
				Notes:    strings.TrimSpace(body.Values["notes"]),
			}
			if it.Username == "" && it.Email != "" {
				it.Username = it.Email
			}
			redacted, err := s.vault.Upsert(it)
			if err != nil {
				p.ch <- DialogResolution{Cancelled: true, Action: "error"}
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "vault save failed: " + err.Error()})
				return
			}
			savedRedacted = &redacted
			res.VaultItem = savedRedacted
		}

		// Copy ONLY non-secret values into the resolution returned to the LLM.
		for k, v := range body.Values {
			if secretFields[k] {
				if v != "" {
					res.Values[k] = "[stored encrypted in VPS vault]"
				}
				continue
			}
			res.Values[k] = v
		}

		p.ch <- res
		s.recordAction("dialog.closed", "dialog submitted: "+p.req.Title, nil, "", "", "", "")
		resp := map[string]any{"ok": true, "saved_to_vault": savedRedacted != nil}
		if savedRedacted != nil {
			resp["vault_item"] = savedRedacted
		}
		writeJSON(w, http.StatusOK, resp)
	}))
}

// execVaultRequest pops an inline encrypted Vault credential dialog directly in
// OpenCode Desktop (and /view), waits for the human to save credentials directly
// into the VPS AES-256 vault, and returns ONLY the redacted item ID to the agent.
func (s *Server) execVaultRequest(ctx context.Context, opts map[string]any) CmdResponse {
	str := func(k string) string {
		if v, ok := opts[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	domain := str("domain")
	if domain == "" {
		s.logMu.RLock()
		domain = s.lastURL
		s.logMu.RUnlock()
	}
	label := str("label")
	if label == "" {
		label = domain
	}
	if label == "" {
		label = "Account login"
	}
	vk := strings.ToLower(str("kind"))
	if vk == "" {
		vk = "login"
	}
	reason := str("reason")
	if reason == "" {
		reason = fmt.Sprintf("Save encrypted %s credentials for %s directly into your Karpat VPS Vault. The AI never sees your password or secret.", vk, label)
	}

	var fields []DialogField
	switch vk {
	case "api_key":
		fields = []DialogField{
			{Name: "label", Label: "Label", Type: "text", Default: label, Required: true},
			{Name: "secret", Label: "API Key / Secret", Type: "password", Placeholder: "sk-...", Required: true},
		}
	case "contact":
		fields = []DialogField{
			{Name: "full_name", Label: "Full name", Type: "text", Placeholder: "Jane Doe", Required: true},
			{Name: "email", Label: "Email", Type: "text", Placeholder: "you@example.com"},
			{Name: "phone", Label: "Phone", Type: "text", Placeholder: "+40 ..."},
			{Name: "address", Label: "Address", Type: "text", Placeholder: "Street, City, Country"},
		}
	default:
		vk = "login"
		fields = []DialogField{
			{Name: "username", Label: "Username or email", Type: "text", Placeholder: "you@example.com", Required: true},
			{Name: "password", Label: "Password", Type: "password", Placeholder: "••••••••••••", Required: true},
		}
	}

	req := DialogRequest{
		Kind:        "vault",
		Title:       fmt.Sprintf("Save to VPS Vault — %s", label),
		Description: reason,
		Domain:      domain,
		Label:       label,
		VaultKind:   vk,
		SaveToVault: true,
		Fields:      fields,
		SubmitLabel: "Encrypt & save to VPS Vault",
		CancelLabel: "Cancel",
	}

	timeout := 5 * time.Minute
	if secs, ok := opts["timeout_sec"].(float64); ok && secs >= 5 && secs <= 600 {
		timeout = time.Duration(secs * float64(time.Second))
	}

	p := s.dialogs.create(req)
	defer s.dialogs.remove(p.req.ID)
	s.recordAction("dialog.open", fmt.Sprintf("vault dialog requested for %s [%s]", label, p.req.ID), nil, domain, "", "", "")

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-p.ch:
		if res.Cancelled {
			return CmdResponse{
				OK:   true,
				Out:  fmt.Sprintf("User cancelled the vault request for %s.", label),
				Data: map[string]any{"cancelled": true, "dialog_id": p.req.ID},
			}
		}
		if res.VaultItem != nil {
			out := fmt.Sprintf("Saved encrypted to VPS Vault: item_id=%s label=%q domain=%q kind=%s (password/secret encrypted, never exposed to LLM). Use computer_vault_fill(ref, %q, field) to fill securely.",
				res.VaultItem.ID, res.VaultItem.Label, res.VaultItem.Domain, res.VaultItem.Kind, res.VaultItem.ID)
			return CmdResponse{
				OK:  true,
				Out: out,
				Data: map[string]any{
					"saved":      true,
					"vault_item": res.VaultItem,
					"dialog_id":  p.req.ID,
				},
			}
		}
		return CmdResponse{OK: true, Out: "Dialog submitted.", Data: map[string]any{"values": res.Values, "dialog_id": p.req.ID}}
	case <-timer.C:
		s.recordAction("dialog.closed", "vault dialog timed out: "+label, nil, "", "", "", "")
		msg := fmt.Sprintf("timeout waiting for user to submit vault dialog for %s", label)
		return CmdResponse{
			OK:  false,
			Out: msg,
			Data: map[string]any{
				"structured_error": true,
				"code":             "dialog_timeout",
				"timed_out":        true,
				"dialog_id":        p.req.ID,
				"error":            msg,
			},
		}
	case <-ctx.Done():
		s.recordAction("dialog.closed", "vault dialog aborted: "+label, nil, "", "", "", "")
		return CmdResponse{OK: false, Out: "vault dialog cancelled: " + ctx.Err().Error()}
	}
}

// execAskDialog lets the agent pop ANY structured interactive dialogue (forms,
// confirmations, multi-choice pickers) directly inside OpenCode Desktop (and /view).
func (s *Server) execAskDialog(ctx context.Context, opts map[string]any) CmdResponse {
	str := func(k string) string {
		if v, ok := opts[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	title := str("title")
	if title == "" {
		return CmdResponse{OK: false, Out: "error: computer_ask_dialog requires title"}
	}
	desc := str("description")
	submitLabel := str("submit_label")
	if submitLabel == "" {
		submitLabel = "Continue"
	}
	cancelLabel := str("cancel_label")
	if cancelLabel == "" {
		cancelLabel = "Cancel"
	}
	saveToVault, _ := opts["save_to_vault"].(bool)

	var fields []DialogField
	if rawFields, ok := opts["fields"].([]any); ok {
		for _, item := range rawFields {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			f := DialogField{
				Name:        strings.TrimSpace(fmt.Sprint(m["name"])),
				Label:       strings.TrimSpace(fmt.Sprint(m["label"])),
				Type:        strings.ToLower(strings.TrimSpace(fmt.Sprint(m["type"]))),
				Placeholder: optStr(m, "placeholder"),
				Default:     optStr(m, "default"),
			}
			if f.Name == "" || f.Name == "<nil>" {
				continue
			}
			if f.Label == "" || f.Label == "<nil>" {
				f.Label = f.Name
			}
			if f.Type == "" || f.Type == "<nil>" {
				f.Type = "text"
			}
			if reqBool, ok := m["required"].(bool); ok {
				f.Required = reqBool
			}
			if rawOpts, ok := m["options"].([]any); ok {
				for _, o := range rawOpts {
					f.Options = append(f.Options, fmt.Sprint(o))
				}
			}
			fields = append(fields, f)
		}
	}

	var actions []string
	if rawAct, ok := opts["actions"].([]any); ok {
		for _, a := range rawAct {
			if s := strings.TrimSpace(fmt.Sprint(a)); s != "" && s != "<nil>" {
				actions = append(actions, s)
			}
		}
	}

	req := DialogRequest{
		Kind:        "dialog",
		Title:       title,
		Description: desc,
		Domain:      str("domain"),
		Label:       str("label"),
		SaveToVault: saveToVault,
		Fields:      fields,
		SubmitLabel: submitLabel,
		CancelLabel: cancelLabel,
		Actions:     actions,
	}

	timeout := 5 * time.Minute
	if secs, ok := opts["timeout_sec"].(float64); ok && secs >= 5 && secs <= 600 {
		timeout = time.Duration(secs * float64(time.Second))
	}

	p := s.dialogs.create(req)
	defer s.dialogs.remove(p.req.ID)
	s.recordAction("dialog.open", fmt.Sprintf("dialog opened: %s [%s]", title, p.req.ID), nil, "", "", "", "")

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-p.ch:
		if res.Cancelled {
			return CmdResponse{
				OK:   true,
				Out:  fmt.Sprintf("User cancelled dialog %q.", title),
				Data: map[string]any{"cancelled": true, "action": "cancel", "dialog_id": p.req.ID},
			}
		}
		raw, _ := json.Marshal(res)
		out := fmt.Sprintf("User responded to %q (action=%s): %s", title, res.Action, string(raw))
		return CmdResponse{
			OK:  true,
			Out: out,
			Data: map[string]any{
				"action":     res.Action,
				"values":     res.Values,
				"vault_item": res.VaultItem,
				"dialog_id":  p.req.ID,
			},
		}
	case <-timer.C:
		s.recordAction("dialog.closed", "dialog timed out: "+title, nil, "", "", "", "")
		msg := fmt.Sprintf("timeout waiting for user response to dialog %q", title)
		return CmdResponse{
			OK:  false,
			Out: msg,
			Data: map[string]any{
				"structured_error": true,
				"code":             "dialog_timeout",
				"timed_out":        true,
				"dialog_id":        p.req.ID,
				"error":            msg,
			},
		}
	case <-ctx.Done():
		s.recordAction("dialog.closed", "dialog aborted: "+title, nil, "", "", "", "")
		return CmdResponse{OK: false, Out: "dialog cancelled: " + ctx.Err().Error()}
	}
}

func optStr(m map[string]any, k string) string {
	v, ok := m[k]
	if !ok || v == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(v))
	if s == "<nil>" {
		return ""
	}
	return s
}
