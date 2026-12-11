package hold

import (
	"context"
	"testing"
	"time"
)

func TestTakeOverBlocksAgentAndWakesOnHandBack(t *testing.T) {
	st := New()
	if st.TakeOver("vlad") {
		t.Fatal("expected first takeover to return already=false")
	}

	// Short timeout returns stillHeld=true cleanly without fighting human.
	_, stillHeld, who := st.WaitIfHeld(context.Background(), 40*time.Millisecond)
	if !stillHeld || who != "vlad" {
		t.Fatalf("expected stillHeld=true by vlad, got held=%v who=%q", stillHeld, who)
	}

	// HandBack unblocks waiting agent immediately.
	go func() {
		time.Sleep(40 * time.Millisecond)
		st.HandBack()
	}()
	waited, stillHeld, _ := st.WaitIfHeld(context.Background(), 2*time.Second)
	if stillHeld {
		t.Fatal("expected WaitIfHeld to unblock after HandBack")
	}
	if waited < 30*time.Millisecond {
		t.Fatalf("expected wait >= 30ms, got %v", waited)
	}
}

func TestSteerQueueDrainsOnce(t *testing.T) {
	st := New()
	st.AddSteer("pick K1 plan")
	notes := st.DrainSteer()
	if len(notes) != 1 || notes[0] != "pick K1 plan" {
		t.Fatalf("unexpected notes: %v", notes)
	}
	if again := st.DrainSteer(); len(again) != 0 {
		t.Fatalf("expected empty queue after drain, got %v", again)
	}
}
