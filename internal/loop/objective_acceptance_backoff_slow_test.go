package loop

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// Wall clock, no injected clock: the failed check itself outlasts the delay.
func TestObjectiveAcceptanceBackoffStartsAfterSlowCheck(t *testing.T) {
	f, _ := finishedAcceptance(t, model.ModeManual)
	enableAcceptanceBackoff(f, 1)
	t.Setenv("CARDEX_HOME", f.home)
	runs := 0
	slow := func(ctx context.Context, repo, branch string, commands []string, scratch string) (bool, error) {
		runs++
		time.Sleep(1500 * time.Millisecond)
		return false, nil
	}
	if err := DevStep(WithObjectiveAcceptance(f.ctx, slow), f.obj.ID); err != nil {
		t.Fatal(err)
	}
	rec := latestAcceptanceRecord(t, f)
	until, _ := time.Parse(time.RFC3339Nano, rec.RetryAfter)
	t.Logf("after slow failure: runs=%d retry_after-now=%s", runs, time.Until(until))
	if err := DevStep(WithObjectiveAcceptance(f.ctx, slow), f.obj.ID); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("acceptance reran immediately after a slow failure: runs=%d", runs)
	}
}
