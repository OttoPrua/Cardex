package loop

import (
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestPR3LaunchFailureBackoff(t *testing.T) {
	f := newFx(t, model.ModeManual)
	baseWait := LoadConfig(f.home).RetryBackoff
	if baseWait <= 0 {
		t.Fatalf("expected positive default RetryBackoff, got %v", baseWait)
	}
	card := f.card(model.Card{ID: "launch-card", Status: model.CardHarvesting, ReworkCount: 0})

	// 1st consecutive launch failure: 1x backoff, no rework/no_output spent.
	f.attempt(card, 0, model.OutcomeLaunchFailed, "ch", "exec not found")
	before1 := time.Now().UTC()
	f.step()
	c1 := f.mustCard(card.ID)
	if c1.Status != model.CardWaiting || !strings.HasPrefix(c1.WaitReason, "backoff:") || c1.ReworkCount != 0 {
		t.Fatalf("after 1st launch failure: %+v", c1)
	}
	until1, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(c1.WaitReason, "backoff:"))
	if err != nil {
		t.Fatalf("bad wait_reason %q: %v", c1.WaitReason, err)
	}
	if d1 := until1.Sub(before1); d1 < baseWait-2*time.Second || d1 > baseWait+5*time.Second {
		t.Fatalf("expected ~1x (%v) backoff, got %v", baseWait, d1)
	}

	// 2nd consecutive launch failure: 2x backoff.
	c1.Status = model.CardHarvesting
	c1.WaitReason = ""
	if err := f.db.UpdateCard(f.ctx, &c1); err != nil {
		t.Fatal(err)
	}
	f.attempt(card, 1, model.OutcomeLaunchFailed, "ch", "exec still missing")
	before2 := time.Now().UTC()
	f.step()
	c2 := f.mustCard(card.ID)
	if c2.Status != model.CardWaiting || !strings.HasPrefix(c2.WaitReason, "backoff:") || c2.ReworkCount != 0 {
		t.Fatalf("after 2nd launch failure: %+v", c2)
	}
	until2, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(c2.WaitReason, "backoff:"))
	if err != nil {
		t.Fatalf("bad wait_reason %q: %v", c2.WaitReason, err)
	}
	if d2 := until2.Sub(before2); d2 < 2*baseWait-2*time.Second || d2 > 2*baseWait+5*time.Second {
		t.Fatalf("expected ~2x (%v) backoff, got %v", 2*baseWait, d2)
	}

	// 3rd consecutive launch failure: NeedsInput + opens human question.
	c2.Status = model.CardHarvesting
	c2.WaitReason = ""
	if err := f.db.UpdateCard(f.ctx, &c2); err != nil {
		t.Fatal(err)
	}
	f.attempt(card, 2, model.OutcomeLaunchFailed, "ch", "exec missing 3rd time")
	f.step()
	c3 := f.mustCard(card.ID)
	if c3.Status != model.CardNeedsInput || c3.ReworkCount != 0 {
		t.Fatalf("after 3rd launch failure: %+v", c3)
	}
	if len(f.questions()) == 0 {
		t.Fatal("expected human question to be opened after 3 consecutive launch failures")
	}
}

func TestLaunchFailureZeroBackoffStillAsksOnThird(t *testing.T) {
	f := newFx(t, model.ModeManual)
	f.writeConfig(`{"loop":{"retry_backoff_seconds":0}}`)
	card := f.card(model.Card{ID: "dev", Channel: "ch", ReworkCount: 1})
	for i, want := range []model.CardStatus{model.CardReady, model.CardReady, model.CardNeedsInput} {
		f.attempt(card, i, model.OutcomeLaunchFailed, "ch", "prompt down")
		f.step()
		got := f.mustCard(card.ID)
		if got.Status != want || got.WaitReason != "" || got.Channel != card.Channel || got.ReworkCount != card.ReworkCount {
			t.Fatalf("failure %d: got %+v, want %s without a wait or reroute", i+1, got, want)
		}
	}
	if qs := f.questions(); len(qs) != 1 || qs[0].Text != "launch failed 3 consecutive times: prompt down" {
		t.Fatalf("unexpected questions: %+v", qs)
	}
}

func TestPR3SandboxKnownTopConfig(t *testing.T) {
	if !knownTop("sandbox") {
		t.Fatal("expected knownTop(\"sandbox\") == true")
	}
}
