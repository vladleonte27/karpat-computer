package routines

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestCronMatchingAndScheduler(t *testing.T) {
	// Monday 2026-12-14 16:15
	mon := time.Date(2026, 12, 14, 16, 15, 0, 0, time.UTC)
	if !MatchesCron("15 16 * * 1-5", mon) {
		t.Fatalf("expected weekday 16:15 cron to match Monday")
	}
	if MatchesCron("15 16 * * 1-5", mon.AddDate(0, 0, -1)) { // Sunday
		t.Fatalf("expected weekday cron NOT to match Sunday")
	}
	if !MatchesCron("*/15 11,16 * * *", mon) {
		t.Fatalf("expected step+list cron to match")
	}

	var ran atomic.Int32
	s, err := NewScheduler(filepath.Join(t.TempDir(), "routines.json"), func(ctx context.Context, rt Routine) (bool, string) {
		ran.Add(1)
		return true, "executed " + rt.Name
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	rt, err := s.Create(Routine{
		Name:      "Daily VPS Check",
		Schedule:  "15 16 * * 1-5",
		SkillSlug: "daily-vps-check",
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := s.RunNow(context.Background(), rt.ID)
	if err != nil || got.RunCount != 1 || got.LastStatus != "ok" || ran.Load() != 1 {
		t.Fatalf("RunNow unexpected: got=%+v ran=%d err=%v", got, ran.Load(), err)
	}
	toggled, err := s.Toggle(rt.ID, false)
	if err != nil || toggled.Enabled {
		t.Fatalf("Toggle failed: %+v err=%v", toggled, err)
	}
}
