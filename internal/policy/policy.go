package policy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type ReviewMode string

const (
	ModeAutoReview ReviewMode = "auto-review" // checks risky actions (payments, deletes, sends, logins, shell exec)
	ModeStrict     ReviewMode = "strict"      // asks before every mutating action unless in never_ask
	ModeAutonomous ReviewMode = "autonomous"  // runs everything except explicit ask_first rules
)

// Rule defines an explicit Ask-First or Never-Ask exception matching domain and/or action substring.
type Rule struct {
	ID     string `json:"id"`
	Domain string `json:"domain,omitempty"` // e.g. "stripe.com" or "*" (empty = any domain)
	Action string `json:"action,omitempty"` // e.g. "click", "exec", "delete", "send", or "*" (empty = any action)
	Note   string `json:"note,omitempty"`
}

// Config is persisted on disk as policy.json.
type Config struct {
	Mode     ReviewMode `json:"mode"`
	AskFirst []Rule     `json:"ask_first"`
	NeverAsk []Rule     `json:"never_ask"`
}

// PendingApproval represents an agent action paused awaiting human Approve / Deny / Take Over in /view.
type PendingApproval struct {
	ID        string    `json:"id"`
	Cmd       string    `json:"cmd"`
	Domain    string    `json:"domain,omitempty"`
	Target    string    `json:"target,omitempty"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	ch        chan Resolution
}

type Resolution struct {
	Decision string `json:"decision"` // "approve", "always_allow", "deny", "takeover"
}

// Engine evaluates action risk and manages live human approval gates.
type Engine struct {
	mu      sync.RWMutex
	path    string
	cfg     Config
	pending map[string]*PendingApproval
}

func NewEngine(path string) (*Engine, error) {
	e := &Engine{
		path: path,
		cfg: Config{
			Mode:     ModeAutoReview,
			AskFirst: []Rule{},
			NeverAsk: []Rule{},
		},
		pending: make(map[string]*PendingApproval),
	}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if raw, err := os.ReadFile(path); err == nil {
			var loaded Config
			if json.Unmarshal(raw, &loaded) == nil && loaded.Mode != "" {
				e.cfg = loaded
			}
		}
	}
	return e, nil
}

func (e *Engine) Config() Config {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := e.cfg
	out.AskFirst = append([]Rule(nil), e.cfg.AskFirst...)
	out.NeverAsk = append([]Rule(nil), e.cfg.NeverAsk...)
	return out
}

func (e *Engine) SetMode(mode ReviewMode) error {
	switch mode {
	case ModeAutoReview, ModeStrict, ModeAutonomous:
	default:
		return fmt.Errorf("invalid review mode %q (use auto-review, strict, or autonomous)", mode)
	}
	e.mu.Lock()
	e.cfg.Mode = mode
	err := e.saveLocked()
	e.mu.Unlock()
	return err
}

func (e *Engine) AddRule(list string, r Rule) (Rule, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.ID == "" {
		b := make([]byte, 5)
		_, _ = rand.Read(b)
		r.ID = "rule-" + hex.EncodeToString(b)
	}
	r.Domain = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(r.Domain)), "www.")
	r.Action = strings.ToLower(strings.TrimSpace(r.Action))
	switch list {
	case "ask_first":
		e.cfg.AskFirst = append(e.cfg.AskFirst, r)
	case "never_ask":
		e.cfg.NeverAsk = append(e.cfg.NeverAsk, r)
	default:
		return Rule{}, fmt.Errorf("invalid rule list %q (use ask_first or never_ask)", list)
	}
	return r, e.saveLocked()
}

func (e *Engine) DeleteRule(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	removed := false
	// Build fresh slices: Evaluate iterates a lock-free copy of cfg whose slices share
	// backing arrays, so filtering in place (in[:0]) would race with it.
	filter := func(in []Rule) []Rule {
		out := make([]Rule, 0, len(in))
		for _, r := range in {
			if r.ID == id {
				removed = true
				continue
			}
			out = append(out, r)
		}
		return out
	}
	e.cfg.AskFirst = filter(e.cfg.AskFirst)
	e.cfg.NeverAsk = filter(e.cfg.NeverAsk)
	if !removed {
		return fmt.Errorf("rule %q not found", id)
	}
	return e.saveLocked()
}

func (e *Engine) saveLocked() error {
	if e.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(e.cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(e.path, raw, 0o600)
}

var browserRiskyKeywords = []string{
	"pay ", "pay now", "place order", "purchase", "buy now", "checkout", "confirm payment",
	"delete account", "remove account", "destroy", "terminate", "cancel subscription", "drop table",
	"publish", "send email", "send message", "post now", "tweet", "wire transfer", "transfer funds",
}

var shellDestructivePatterns = []string{
	"rm -rf /", "rm -rf ~", "rm -rf *", "mkfs", "dd if=", "shutdown", "reboot", ":(){", "chmod -r 777 /",
}

// Evaluate decides whether an action needs human approval right now.
// Gates on action SEMANTICS (never free-text documentation in skill_save/memory_store).
// Returns (needsApproval, reason).
func (e *Engine) Evaluate(cmd, rawURL, targetText string) (bool, string) {
	// Read-only, observation, and local agent state management commands never trigger
	// browser payment/delete keyword heuristics.
	switch cmd {
	case "open", "snapshot", "observe", "read", "wait", "shot", "get", "tabs", "tab_new", "tab_switch", "tab_close",
		"scroll", "back", "forward", "reload", "hover", "status", "ping",
		"desktop_windows", "vault_list", "library_list", "audit_log",
		"skill_list", "skill_read", "skill_save", "skill_delete",
		"routine_list", "routine_create", "routine_toggle", "routine_delete", "routine_run_now",
		"memory_store", "memory_recall", "memory_list", "memory_delete",
		"job_list", "job_status", "job_kill":
		return false, ""
	}

	isShell := cmd == "exec" || cmd == "job_start"
	domain := ""
	if !isShell {
		domain = hostOf(rawURL)
	}
	hay := strings.ToLower(strings.TrimSpace(cmd + " " + targetText))

	e.mu.RLock()
	cfg := e.cfg
	e.mu.RUnlock()

	// 1. Explicit Ask-First rules always win
	for _, r := range cfg.AskFirst {
		if ruleMatches(r, domain, hay) {
			return true, fmt.Sprintf("matched Ask First rule (%s %s)", r.Domain, r.Action)
		}
	}
	// 2. Explicit Never-Ask rules bypass auto/strict prompts
	for _, r := range cfg.NeverAsk {
		if ruleMatches(r, domain, hay) {
			return false, ""
		}
	}

	switch cfg.Mode {
	case ModeAutonomous:
		return false, ""
	case ModeStrict:
		return true, fmt.Sprintf("strict review mode: confirm %s on %s", cmd, domainOrDefault(domain))
	default: // ModeAutoReview
		if isShell {
			lowTarget := strings.ToLower(strings.TrimSpace(targetText))
			for _, pat := range shellDestructivePatterns {
				if strings.Contains(lowTarget, pat) {
					return true, fmt.Sprintf("destructive shell pattern %q detected", pat)
				}
			}
			return false, ""
		}
		for _, kw := range browserRiskyKeywords {
			if strings.Contains(hay, kw) {
				return true, fmt.Sprintf("sensitive action %q detected on %s", strings.TrimSpace(kw), domainOrDefault(domain))
			}
		}
		if strings.Contains(domain, "checkout.stripe.com") || strings.Contains(domain, "paypal.com") {
			if cmd == "click" || cmd == "fill" || cmd == "press" {
				return true, fmt.Sprintf("payment site interaction on %s", domain)
			}
		}
		return false, ""
	}
}

func ruleMatches(r Rule, domain, hay string) bool {
	if r.Domain != "" && r.Domain != "*" {
		if domain != r.Domain && !strings.HasSuffix(domain, "."+r.Domain) {
			return false
		}
	}
	if r.Action != "" && r.Action != "*" {
		if !strings.Contains(hay, r.Action) {
			return false
		}
	}
	return true
}

func hostOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func domainOrDefault(d string) string {
	if d == "" {
		return "computer"
	}
	return d
}

// CreatePending registers a pending approval gate and returns it so the caller can broadcast + wait.
func (e *Engine) CreatePending(cmd, rawURL, target, reason string) *PendingApproval {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	p := &PendingApproval{
		ID:        "apr-" + hex.EncodeToString(b),
		Cmd:       cmd,
		Domain:    hostOf(rawURL),
		Target:    target,
		Reason:    reason,
		CreatedAt: time.Now().UTC(),
		ch:        make(chan Resolution, 1),
	}
	e.mu.Lock()
	e.pending[p.ID] = p
	e.mu.Unlock()
	return p
}

// Wait blocks until the human resolves the approval, timeout expires, or context cancels.
func (e *Engine) Wait(ctx context.Context, p *PendingApproval, timeout time.Duration) Resolution {
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	defer func() {
		e.mu.Lock()
		delete(e.pending, p.ID)
		e.mu.Unlock()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-p.ch:
		return res
	case <-timer.C:
		return Resolution{Decision: "timeout"}
	case <-ctx.Done():
		return Resolution{Decision: "deny"}
	}
}

// Resolve answers a pending approval from the viewer UI.
func (e *Engine) Resolve(id, decision string) (*PendingApproval, error) {
	e.mu.Lock()
	p, ok := e.pending[id]
	e.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("approval %q not found or already resolved", id)
	}
	if decision == "always_allow" && p.Domain != "" {
		_, _ = e.AddRule("never_ask", Rule{
			Domain: p.Domain,
			Action: "*",
			Note:   "Allowed from live approval banner",
		})
	}
	select {
	case p.ch <- Resolution{Decision: decision}:
	default:
	}
	return p, nil
}

func (e *Engine) ListPending() []PendingApproval {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]PendingApproval, 0, len(e.pending))
	for _, p := range e.pending {
		out = append(out, PendingApproval{
			ID:        p.ID,
			Cmd:       p.Cmd,
			Domain:    p.Domain,
			Target:    p.Target,
			Reason:    p.Reason,
			CreatedAt: p.CreatedAt,
		})
	}
	return out
}
