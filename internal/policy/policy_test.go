package policy

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestPolicyModesRulesAndAsyncApproval(t *testing.T) {
	eng, err := NewEngine(filepath.Join(t.TempDir(), "policy.json"))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Auto-review allows normal clicks, flags risky payment/delete clicks
	if ask, _ := eng.Evaluate("click", "https://karpat.cloud/vps", "Explore K2 plan"); ask {
		t.Fatalf("expected normal click to be allowed")
	}
	if ask, _ := eng.Evaluate("click", "https://app.example.com/billing", "Pay now €149"); !ask {
		t.Fatalf("expected payment click to trigger auto-review approval")
	}

	// Never-ask rule overrides auto-review
	r, err := eng.AddRule("never_ask", Rule{Domain: "app.example.com", Action: "click"})
	if err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	if ask, _ := eng.Evaluate("click", "https://app.example.com/billing", "Pay now €149"); ask {
		t.Fatalf("expected never_ask rule to bypass approval")
	}
	if err := eng.DeleteRule(r.ID); err != nil {
		t.Fatalf("DeleteRule: %v", err)
	}

	// Ask-first rule overrides autonomous mode
	_ = eng.SetMode(ModeAutonomous)
	_, _ = eng.AddRule("ask_first", Rule{Domain: "x.com", Action: "click"})
	if ask, _ := eng.Evaluate("click", "https://x.com/compose", "Post"); !ask {
		t.Fatalf("expected ask_first rule to require approval even in autonomous mode")
	}

	// Async approval resolution
	p := eng.CreatePending("click", "https://x.com/compose", "Post", "ask_first")
	go func() {
		time.Sleep(25 * time.Millisecond)
		_, _ = eng.Resolve(p.ID, "approve")
	}()
	res := eng.Wait(context.Background(), p, 2*time.Second)
	if res.Decision != "approve" {
		t.Fatalf("expected approve, got %q", res.Decision)
	}
}

func TestEvaluateConcurrentWithRuleEdits(t *testing.T) {
	e, err := NewEngine("")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				e.Evaluate("click", "https://example.com", "buy now")
			}
		}
	}()
	for i := 0; i < 200; i++ {
		a, _ := e.AddRule("ask_first", Rule{Domain: "a.com", Action: "click"})
		b, _ := e.AddRule("ask_first", Rule{Domain: "b.com", Action: "click"})
		_ = e.DeleteRule(a.ID)
		_ = e.DeleteRule(b.ID)
	}
	close(stop)
	wg.Wait()
}
