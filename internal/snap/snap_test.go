package snap

import (
	"strings"
	"testing"
)

func TestBuildCompactsWrappersAndAssignsRefs(t *testing.T) {
	nodes := []AXNode{
		{NodeID: "1", Role: &AXValue{Value: "RootWebArea"}, ChildIDs: []string{"2"}},
		{NodeID: "2", Role: &AXValue{Value: "generic"}, ChildIDs: []string{"3", "4", "5"}},
		{NodeID: "3", Role: &AXValue{Value: "heading"}, Name: &AXValue{Value: "KarpatCloud VPS"}},
		{
			NodeID:           "4",
			Role:             &AXValue{Value: "button"},
			Name:             &AXValue{Value: "Deploy K1"},
			BackendDOMNodeID: 101,
		},
		{
			NodeID:           "5",
			Role:             &AXValue{Value: "link"},
			Name:             &AXValue{Value: "Pricing"},
			BackendDOMNodeID: 102,
			Properties:       []AXProperty{{Name: "url", Value: AXValue{Value: "https://karpat.cloud/pricing"}}},
		},
	}

	res := Build(nodes, true, 150)
	if len(res.Refs) != 2 {
		t.Fatalf("expected 2 interactive refs, got %d", len(res.Refs))
	}
	if res.Refs["e1"].BackendDOMNodeID != 101 || res.Refs["e2"].BackendDOMNodeID != 102 {
		t.Fatalf("unexpected ref mapping: %+v", res.Refs)
	}
	joined := strings.Join(res.Lines, "\n")
	if !strings.Contains(joined, `- button "Deploy K1" [ref=e1]`) {
		t.Fatalf("missing button line: %s", joined)
	}
	if !strings.Contains(joined, `- link "Pricing" [ref=e2] -> https://karpat.cloud/pricing`) {
		t.Fatalf("missing link line: %s", joined)
	}
	if strings.Contains(joined, "generic") {
		t.Fatalf("unnamed generic wrapper should have been hoisted: %s", joined)
	}
}

func TestDetectStopClass(t *testing.T) {
	cls, _ := DetectStopClass("https://accounts.google.com/v3/signin", "Sign in", nil)
	if cls != "auth_required" {
		t.Fatalf("expected auth_required, got %q", cls)
	}
	cls, _ = DetectStopClass("https://business.facebook.com/security/twofactor/reauth/", "Confirm", nil)
	if cls != "auth_2fa" {
		t.Fatalf("expected auth_2fa, got %q", cls)
	}
	cls, _ = DetectStopClass("https://checkout.stripe.com/c/pay/cs_live_123", "Stripe", nil)
	if cls != "payment_page" {
		t.Fatalf("expected payment_page, got %q", cls)
	}
	cls, _ = DetectStopClass("https://karpat.cloud/vps", "KarpatCloud VPS", []string{`- button "Order K1" [ref=e1]`})
	if cls != "" {
		t.Fatalf("expected clean page, got %q", cls)
	}
}

func TestDiff(t *testing.T) {
	before := []string{`- button "Sign in" [ref=e1]`, `- link "Pricing" [ref=e2]`}
	after := []string{`- link "Pricing" [ref=e1]`, `- button "Dashboard" [ref=e2]`}
	lines, total := Diff(before, after, 10)
	if total == 0 || len(lines) == 0 {
		t.Fatalf("expected diff lines, got %v", lines)
	}
}
