package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecorderCoalesceAndSecretRedaction(t *testing.T) {
	rec := NewRecorder()
	st := rec.Start()
	if !st.Active || st.SessionID == "" {
		t.Fatalf("expected active recording, got %+v", st)
	}

	rec.Record(RawEvent{Kind: StepNavigate, URL: "https://app.example.com/login"})
	rec.Record(RawEvent{Kind: StepClick, URL: "https://app.example.com/login", Role: "textbox", Label: "Email", Selector: "#email"})
	rec.Record(RawEvent{Kind: StepFill, URL: "https://app.example.com/login", Role: "textbox", Label: "Email", Selector: "#email", Value: "v"})
	rec.Record(RawEvent{Kind: StepFill, URL: "https://app.example.com/login", Role: "textbox", Label: "Email", Selector: "#email", Value: "vlad@karpat.cloud"})
	// Password must be auto-redacted into vault_fill!
	rec.Record(RawEvent{Kind: StepClick, URL: "https://app.example.com/login", Role: "textbox", Label: "Password", Selector: "#pass", InputType: "password"})
	rec.Record(RawEvent{Kind: StepFill, URL: "https://app.example.com/login", Role: "textbox", Label: "Password", Selector: "#pass", InputType: "password", Value: "SuperSecret123!"})
	rec.Record(RawEvent{Kind: StepClick, URL: "https://app.example.com/login", Role: "button", Label: "Sign in", Selector: "button[type=submit]", KeyframeJPG: []byte("fakejpg")})
	rec.Record(RawEvent{Kind: StepExec, Command: "curl -H 'Authorization: Bearer sk_live_ABCDEFGHIJKLMNO12345' https://api.example.com"})

	sk, kfs, err := rec.StopAndBuild("Daily Portal Login", "")
	if err != nil {
		t.Fatalf("StopAndBuild failed: %v", err)
	}
	if sk.Slug != "daily-portal-login" {
		t.Fatalf("unexpected slug %q", sk.Slug)
	}
	// Expected coalesced steps: navigate, fill email, vault password, click sign in, exec
	if len(sk.Steps) != 5 {
		t.Fatalf("expected 5 coalesced steps, got %d: %+v", len(sk.Steps), sk.Steps)
	}
	if sk.Steps[1].Kind != StepFill || sk.Steps[1].Value != "vlad@karpat.cloud" {
		t.Fatalf("email fill not coalesced properly: %+v", sk.Steps[1])
	}
	if sk.Steps[2].Kind != StepVault || !sk.Steps[2].SecretRedacted || strings.Contains(sk.Steps[2].Value, "SuperSecret") {
		t.Fatalf("password was not redacted into vault step: %+v", sk.Steps[2])
	}
	if strings.Contains(sk.SkillMD, "SuperSecret123!") || strings.Contains(sk.SkillMD, "sk_live_ABCDEFGHIJKLMNO12345") {
		t.Fatalf("SECRET LEAKED into SKILL.md:\n%s", sk.SkillMD)
	}
	if len(sk.RequiresVault) != 1 || sk.RequiresVault[0] != "app.example.com" {
		t.Fatalf("expected requires_vault=[app.example.com], got %v", sk.RequiresVault)
	}
	if len(kfs) != 1 {
		t.Fatalf("expected 1 keyframe, got %d", len(kfs))
	}

	// Test persistence Store round-trip
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Save(sk, kfs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := store.Get(sk.Slug)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !strings.Contains(got.SkillMD, "# Daily Portal Login") {
		t.Fatalf("unexpected SkillMD: %s", got.SkillMD)
	}
	if _, err := os.Stat(filepath.Join(store.Dir(), sk.Slug, "keyframes", "step-004.jpg")); err != nil {
		t.Fatalf("keyframe file not saved: %v", err)
	}
	list, err := store.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List failed: len=%d err=%v", len(list), err)
	}
	if err := store.Delete(sk.Slug); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}
