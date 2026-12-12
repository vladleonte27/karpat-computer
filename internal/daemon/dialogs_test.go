package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVaultRequestZeroKnowledgeFlow(t *testing.T) {
	srv, err := New(Config{
		Token:   "test-secret-token-123456",
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Agent calls computer_vault_request in background goroutine.
	resCh := make(chan CmdResponse, 1)
	go func() {
		resCh <- srv.ExecuteCmd(context.Background(), CmdRequest{
			Cmd: "vault_request",
			Opts: map[string]any{
				"domain":      "dash.cloudflare.com",
				"label":       "Cloudflare Admin",
				"kind":        "login",
				"timeout_sec": 10.0,
			},
		})
	}()

	// Wait for dialog to appear in pending list.
	var dlg DialogRequest
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		list := srv.dialogs.list()
		if len(list) == 1 {
			dlg = list[0]
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if dlg.ID == "" {
		t.Fatal("expected pending vault dialog")
	}

	// Human submits secret directly to POST /dialogs/{id}/resolve.
	payload := `{"action":"submit","values":{"username":"vlad@karpat.cloud","password":"UltraSecretPassword999!"}}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7700/dialogs/"+dlg.ID+"/resolve", bytes.NewBufferString(payload))
	req.Header.Set("Authorization", "Bearer test-secret-token-123456")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve status = %d: %s", rec.Code, rec.Body.String())
	}

	// Agent receives ONLY redacted item metadata — NEVER the plaintext password!
	res := <-resCh
	if !res.OK {
		t.Fatalf("vault_request failed: %+v", res)
	}
	if strings.Contains(res.Out, "UltraSecretPassword999!") {
		t.Fatalf("plaintext password leaked into agent output: %s", res.Out)
	}
	rawData, _ := json.Marshal(res.Data)
	if strings.Contains(string(rawData), "UltraSecretPassword999!") {
		t.Fatalf("plaintext password leaked into agent data: %s", string(rawData))
	}

	// Confirm the password really IS stored encrypted in the VPS Vault and resolvable by vault_fill!
	pw, lbl, err := srv.vault.ResolveField("dash.cloudflare.com", "password")
	if err != nil || pw != "UltraSecretPassword999!" || !strings.Contains(lbl, "Cloudflare Admin") {
		t.Fatalf("vault resolve failed: pw=%q lbl=%q err=%v", pw, lbl, err)
	}
}

func TestAskDialogReturnsUserChoices(t *testing.T) {
	srv, err := New(Config{
		Token:   "test-secret-token-123456",
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	resCh := make(chan CmdResponse, 1)
	go func() {
		resCh <- srv.ExecuteCmd(context.Background(), CmdRequest{
			Cmd: "ask_dialog",
			Opts: map[string]any{
				"title":       "Deploy Region",
				"description": "Pick where to spin up the VPS",
				"fields": []any{
					map[string]any{"name": "region", "label": "Region", "type": "select", "options": []any{"Bucharest (RO)", "Frankfurt (DE)"}},
				},
				"timeout_sec": 10.0,
			},
		})
	}()

	var dlg DialogRequest
	for i := 0; i < 100; i++ {
		if list := srv.dialogs.list(); len(list) == 1 {
			dlg = list[0]
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if dlg.ID == "" {
		t.Fatal("expected pending ask_dialog")
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7700/dialogs/"+dlg.ID+"/resolve", bytes.NewBufferString(`{"action":"Continue","values":{"region":"Bucharest (RO)"}}`))
	req.Header.Set("Authorization", "Bearer test-secret-token-123456")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve status = %d", rec.Code)
	}

	res := <-resCh
	if !res.OK || !strings.Contains(res.Out, "Bucharest (RO)") {
		t.Fatalf("unexpected ask_dialog response: %+v", res)
	}
}
