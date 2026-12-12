package snap

import (
	"fmt"
	"strings"
)

// AXValue mirrors CDP Accessibility.AXValue.
type AXValue struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

// AXProperty mirrors CDP Accessibility.AXProperty.
type AXProperty struct {
	Name  string  `json:"name"`
	Value AXValue `json:"value"`
}

// AXNode mirrors CDP Accessibility.AXNode.
type AXNode struct {
	NodeID           string       `json:"nodeId"`
	Ignored          bool         `json:"ignored"`
	Role             *AXValue     `json:"role"`
	Name             *AXValue     `json:"name"`
	Description      *AXValue     `json:"description"`
	Value            *AXValue     `json:"value"`
	Properties       []AXProperty `json:"properties"`
	ChildIDs         []string     `json:"childIds"`
	BackendDOMNodeID int          `json:"backendDOMNodeId"`
}

// RefEntry binds a compact ref (e1, e2, ...) to its CDP backend DOM node and metadata.
type RefEntry struct {
	Ref              string `json:"ref"`
	Role             string `json:"role"`
	Name             string `json:"name"`
	BackendDOMNodeID int    `json:"backend_dom_node_id"`
	Value            string `json:"value,omitempty"`
	URL              string `json:"url,omitempty"`
	Placeholder      string `json:"placeholder,omitempty"`
}

// Result is the output of building a compact Ghost-style snapshot.
type Result struct {
	Lines      []string
	TotalLines int
	Truncated  int
	Refs       map[string]RefEntry
	StopClass  string
	StopReason string
}

var interactiveRoles = map[string]bool{
	"button":           true,
	"link":             true,
	"textbox":          true,
	"searchbox":        true,
	"checkbox":         true,
	"radio":            true,
	"combobox":         true,
	"listbox":          true,
	"menuitem":         true,
	"menuitemcheckbox": true,
	"menuitemradio":    true,
	"tab":              true,
	"switch":           true,
	"slider":           true,
	"spinbutton":       true,
	"treeitem":         true,
	"option":           true,
}

var hoistableWrappers = map[string]bool{
	"generic":          true,
	"none":             true,
	"presentation":     true,
	"inlinetextbox":    true,
	"rootwebarea":      true,
	"lineBreak":        true,
	"linebreak":        true,
	"layouttable":      true,
	"layouttablecell":  true,
	"layouttablerow":   true,
	"paragraph":        false,
}

func strVal(v *AXValue) string {
	if v == nil || v.Value == nil {
		return ""
	}
	switch x := v.Value.(type) {
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(x)
	}
}

func clip(s string, maxLen int) string {
	fields := strings.Fields(s)
	joined := strings.Join(fields, " ")
	if maxLen <= 0 || len(joined) <= maxLen {
		return joined
	}
	runes := []rune(joined)
	if len(runes) <= maxLen {
		return joined
	}
	return string(runes[:maxLen-1]) + "…"
}

func propMap(props []AXProperty) map[string]string {
	if len(props) == 0 {
		return nil
	}
	m := make(map[string]string, len(props))
	for _, p := range props {
		if v := strVal(&p.Value); v != "" {
			m[strings.ToLower(p.Name)] = v
		}
	}
	return m
}

// Build turns a raw CDP Accessibility.getFullAXTree slice into a Ghost-compact ref snapshot.
func Build(nodes []AXNode, interactive bool, maxLines int) Result {
	if maxLines <= 0 {
		if interactive {
			maxLines = 150
		} else {
			maxLines = 300
		}
	}

	byID := make(map[string]*AXNode, len(nodes))
	childSet := make(map[string]bool, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		byID[n.NodeID] = n
		for _, cid := range n.ChildIDs {
			childSet[cid] = true
		}
	}

	var roots []*AXNode
	for i := range nodes {
		if !childSet[nodes[i].NodeID] {
			roots = append(roots, &nodes[i])
		}
	}
	if len(roots) == 0 && len(nodes) > 0 {
		roots = []*AXNode{&nodes[0]}
	}

	refs := make(map[string]RefEntry)
	refSeq := 0
	var allLines []string
	var hasPasswordInput bool

	var walk func(n *AXNode, depth int, inSelect bool)
	walk = func(n *AXNode, depth int, inSelect bool) {
		if n == nil {
			return
		}
		role := strings.ToLower(strVal(n.Role))
		name := clip(strVal(n.Name), 120)
		val := clip(strVal(n.Value), 80)
		props := propMap(n.Properties)

		if role == "textbox" && (strings.Contains(strings.ToLower(name), "password") || props["inputtype"] == "password") {
			hasPasswordInput = true
		}

		if n.Ignored || role == "" || hoistableWrappers[role] && name == "" && val == "" && !interactiveRoles[role] {
			for _, cid := range n.ChildIDs {
				walk(byID[cid], depth, inSelect)
			}
			return
		}

		isInter := interactiveRoles[role] && n.BackendDOMNodeID > 0
		if role == "option" && inSelect {
			return
		}

		var ref string
		if isInter {
			refSeq++
			ref = fmt.Sprintf("e%d", refSeq)
			refs[ref] = RefEntry{
				Ref:              ref,
				Role:             role,
				Name:             name,
				BackendDOMNodeID: n.BackendDOMNodeID,
				Value:            val,
				URL:              props["url"],
				Placeholder:      props["placeholder"],
			}
		}

		emit := false
		if interactive {
			emit = isInter
		} else {
			emit = isInter || name != "" || val != "" || role == "heading" || role == "statictext"
		}

		if emit {
			var b strings.Builder
			if !interactive && depth > 0 {
				if depth > 6 {
					depth = 6
				}
				b.WriteString(strings.Repeat("  ", depth))
			}
			b.WriteString("- ")
			if role == "statictext" {
				b.WriteString("text: ")
				b.WriteString(clip(name, 140))
			} else {
				b.WriteString(role)
				if name != "" {
					fmt.Fprintf(&b, " %q", clip(name, 100))
				}
				if ref != "" {
					fmt.Fprintf(&b, " [ref=%s]", ref)
				}
				if props["checked"] == "true" {
					b.WriteString(" [checked]")
				}
				if props["disabled"] == "true" {
					b.WriteString(" [disabled]")
				}
				if props["expanded"] == "true" {
					b.WriteString(" [expanded]")
				}
				if props["selected"] == "true" {
					b.WriteString(" [selected]")
				}
				if ph := props["placeholder"]; ph != "" {
					fmt.Fprintf(&b, " placeholder=%q", clip(ph, 60))
				}
				if u := props["url"]; u != "" && role == "link" {
					fmt.Fprintf(&b, " -> %s", clip(u, 80))
				}
				if val != "" && val != name {
					fmt.Fprintf(&b, ": %s", clip(val, 80))
				}
			}
			allLines = append(allLines, b.String())
		}

		nextSelect := inSelect || role == "combobox" || role == "listbox"
		for _, cid := range n.ChildIDs {
			walk(byID[cid], depth+1, nextSelect)
		}
	}

	for _, r := range roots {
		walk(r, 0, false)
	}

	res := Result{
		TotalLines: len(allLines),
		Refs:       refs,
	}
	if len(allLines) > maxLines {
		res.Lines = allLines[:maxLines]
		res.Truncated = len(allLines) - maxLines
	} else {
		res.Lines = allLines
	}
	if hasPasswordInput {
		res.StopClass = "auth_required"
		res.StopReason = "Password input detected — pause and let the human click Take Over to sign in."
	}
	return res
}

// DetectStopClass inspects URL, page title, and snapshot lines for Ghost's mandatory stop classes
// (login/2FA/recovery, CAPTCHA/human verification, or checkout/payment pages).
func DetectStopClass(pageURL, title string, lines []string) (class, reason string) {
	lowerURL := strings.ToLower(pageURL)
	lowerTitle := strings.ToLower(title)
	joined := strings.ToLower(strings.Join(lines, "\n"))

	switch {
	case strings.Contains(lowerURL, "twofactor") ||
		strings.Contains(lowerURL, "2fa") ||
		strings.Contains(lowerTitle, "two-factor") ||
		strings.Contains(lowerTitle, "account recovery") ||
		strings.Contains(joined, "verification code") ||
		strings.Contains(joined, "authenticator app"):
		return "auth_2fa", "2FA or account recovery screen detected — ask the user to complete it directly on the live Computer screen, then continue."
	case strings.Contains(lowerURL, "accounts.google.com") ||
		strings.Contains(lowerURL, "/signin") ||
		strings.Contains(lowerURL, "/login") ||
		strings.Contains(joined, `textbox "password"`):
		return "auth_required", "Sign-in / password page detected — use computer_vault_login if saved in Vault, or ask the user via computer_vault_request / live screen."
	case strings.Contains(lowerTitle, "just a moment") ||
		strings.Contains(joined, "verify you are human") ||
		strings.Contains(joined, "recaptcha") ||
		strings.Contains(joined, "hcaptcha") ||
		strings.Contains(joined, "turnstile"):
		return "captcha_detected", "CAPTCHA / human verification detected — NEVER stop or abort the task! The live Computer viewer is warning the user right now; tell them (or call computer_ask_dialog) 'Hey! Complete this CAPTCHA directly on the live Computer screen, then click Continue' and resume immediately once solved."
	case strings.Contains(lowerURL, "checkout.stripe.com") ||
		strings.Contains(joined, "card number") && strings.Contains(joined, "cvc"):
		return "payment_page", "Payment / checkout page detected — confirm with the user before proceeding."
	}
	return "", ""
}

// Diff returns a compact +/- summary of what changed between two snapshots.
func Diff(before, after []string, capLines int) ([]string, int) {
	if capLines <= 0 {
		capLines = 14
	}
	bSet := make(map[string]int, len(before))
	aSet := make(map[string]int, len(after))
	for _, l := range before {
		bSet[strings.TrimSpace(l)]++
	}
	for _, l := range after {
		aSet[strings.TrimSpace(l)]++
	}
	var out []string
	for _, l := range before {
		k := strings.TrimSpace(l)
		if bSet[k] > aSet[k] {
			out = append(out, "  - "+strings.TrimPrefix(k, "- "))
			bSet[k]--
		}
	}
	for _, l := range after {
		k := strings.TrimSpace(l)
		if aSet[k] > bSet[k] {
			out = append(out, "  + "+strings.TrimPrefix(k, "- "))
			aSet[k]--
		}
	}
	total := len(out)
	if len(out) > capLines {
		out = out[:capLines]
	}
	return out, total
}
