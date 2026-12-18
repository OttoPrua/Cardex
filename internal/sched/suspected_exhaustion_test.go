package sched

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestSuspectedRecheckLoserSelectsAlternateBeforePreparation(t *testing.T) {
	assertSuspectedRecheckLoserSelectsAlternate(t, false)
}

func TestSpikeRecheckLoserSelectsAnotherModelOnObjectiveChannel(t *testing.T) {
	assertSuspectedRecheckLoserSelectsAlternate(t, true)
}

func assertSuspectedRecheckLoserSelectsAlternate(t *testing.T, spike bool) {
	t.Helper()
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "preferred", modelName: "limited", pref: 1})
	alternate := "alternate"
	if spike {
		alternate = "preferred"
		ch, err := db.GetChannel(ctx, alternate)
		if err != nil {
			t.Fatal(err)
		}
		ch.Models = append(ch.Models, "other")
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		if err := db.CreatePositioning(ctx, &model.Positioning{Model: "other", Tiers: []model.Tier{model.TierT2}, Capabilities: []string{"exec"}}); err != nil {
			t.Fatal(err)
		}
	} else {
		addPinChannel(t, db, pinChannel{id: alternate, modelName: "other", pref: 2})
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ch, _ := channelByID(channels, "preferred")
	pool := quota.PoolForChannel(r.Home, ch)
	if err := quota.ObserveSuspectedExhaustion(r.Home, pool, "limited", "failed", now.Add(-time.Hour), true, false, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "race-loser", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if spike {
		card.Kind, card.Channel = model.KindSpike, ch.ID
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	if spike {
		obj.Channel = ch.ID
		if err := db.UpdateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + card.ID, Type: "retry_backoff",
			Data: []byte(`{"channel":"preferred","pin":""}`)}); err != nil {
			t.Fatal(err)
		}
	}
	pos, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if spike {
		for i := range pos {
			if pos[i].Model == "limited" {
				pos[i].Capabilities = append(pos[i].Capabilities, "exec")
			}
		}
	}
	other, err := store.Open(filepath.Join(r.Home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	original := chooseRoute
	t.Cleanup(func() { chooseRoute = original })
	raced := false
	chooseRoute = func(ctx context.Context, req route.Request) (model.Route, model.RouteReason, error) {
		rt, reason, err := original(ctx, req)
		if err == nil && rt.Channel == ch.ID && !raced {
			raced = true
			if err := other.WithWriteTx(ctx, func(context.Context) error {
				ok, err := quota.ClaimSuspectedExhaustion(r.Home, pool, rt.Model, "competing-attempt", *now, time.Hour, true)
				if err != nil || !ok {
					t.Fatalf("competing claim = %v, %v", ok, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		return rt, reason, err
	}
	started, err := r.launchCard(ctx, db, card, obj, channels, pos, map[string]int{}, nil)
	if !raced || err != nil || started != alternate {
		t.Fatalf("lost claim did not start alternate: raced=%v started=%q err=%v", raced, started, err)
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil || len(attempts) != 1 || attempts[0].Route != (model.Route{Channel: alternate, Model: "other"}) || attempts[0].PID == 0 {
		t.Fatalf("denied route left a preparation: attempts=%+v err=%v", attempts, err)
	}
}

func TestCursorUndatedExhaustionRechecksOnlyOneTaskAndClearsOnPass(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"limited", "auto"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "cursor-recheck", Objective: objID, Kind: model.KindDev, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	dir := roots.AttemptDirFor(r.Home, "cursor-empty")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const diagnostic = "ActionRequiredError: Increase limits for faster responses You're out of usage. Switch to Auto for more requests."
	promptPath := filepath.Join(dir, "prompt.txt")
	for path, content := range map[string]string{promptPath: "normal task", filepath.Join(dir, "output.log"): diagnostic} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	target := model.Route{Channel: ch.ID, Model: "limited"}
	failure := model.Attempt{ID: "cursor-empty", Card: card.ID, Route: target, PromptPath: promptPath,
		EndedAt: *now, Outcome: model.OutcomeQuotaHit, ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: diagnostic}
	if err := r.observePoolFailure(ctx, db, failure); err != nil {
		t.Fatal(err)
	}
	if err := r.observeSuspectedPoolResult(ctx, db, failure); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(r.Home, ch)
	const interval = 12 * time.Hour
	assertDue := func(want time.Time) {
		t.Helper()
		states := quota.SuspectedExhaustions(r.Home, pool)
		if len(states) != 1 || states[0].RecheckAt == nil || !states[0].RecheckAt.Equal(want) {
			t.Fatalf("recheck due = %+v, want %v", states, want)
		}
	}
	assertDue(now.Add(interval))
	early := r.poolPolicy(ctx, []model.Channel{ch})
	if !early.PoolBlocked(ch.ID, target.Model) || early.PoolBlocked(ch.ID, "auto") {
		t.Fatal("undated Cursor hold did not block only its model")
	}
	other, err := store.Open(filepath.Join(r.Home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	probe := model.Attempt{ID: "first-probe", Card: card.ID, Route: target}
	*now = now.Add(interval)
	if ok, err := r.claimPoolRecheck(ctx, db, probe); err != nil || !ok {
		t.Fatalf("due probe claim = %v, %v", ok, err)
	}
	second := probe
	second.ID = "second-probe"
	if ok, err := r.claimPoolRecheck(ctx, other, second); err != nil || ok {
		t.Fatalf("second connection got an active probe = %v, %v", ok, err)
	}
	*now = now.Add(time.Minute)
	failure.ID, failure.EndedAt = probe.ID, *now
	if err := r.observePoolFailure(ctx, db, failure); err != nil {
		t.Fatal(err)
	}
	if err := r.observeSuspectedPoolResult(ctx, db, failure); err != nil {
		t.Fatal(err)
	}
	assertDue(now.Add(interval))
	*now = now.Add(interval)
	if ok, err := r.claimPoolRecheck(ctx, other, second); err != nil || !ok {
		t.Fatalf("rearmed probe claim = %v, %v", ok, err)
	}
	second.EndedAt, second.Outcome = now.Add(time.Minute), model.OutcomePassed
	if err := r.observeSuspectedPoolResult(ctx, other, second); err != nil {
		t.Fatal(err)
	}
	if states := quota.SuspectedExhaustions(r.Home, pool); len(states) != 0 ||
		r.poolPolicy(ctx, []model.Channel{ch}).PoolBlocked(ch.ID, target.Model) {
		t.Fatalf("successful probe left the model held: %+v", states)
	}
}

func TestCursorRecheckUsesReportedResetInsteadOfRearming(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"limited", "auto"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "cursor-reset", Objective: objID, Kind: model.KindDev, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(r.Home, ch)
	const interval = 12 * time.Hour
	if err := quota.ObserveModelExhaustionForRecheck(r.Home, pool, "limited", "initial", now.Add(-interval), interval); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: "dated-probe", Card: card.ID, Route: model.Route{Channel: ch.ID, Model: "limited"}}
	if ok, err := r.claimPoolRecheck(ctx, db, a); err != nil || !ok {
		t.Fatalf("due probe claim = %v, %v", ok, err)
	}
	a.EndedAt, a.Outcome, a.ErrorClass = now.Add(time.Minute), model.OutcomeQuotaHit, model.ErrorQuotaHit
	reset := a.EndedAt.Add(time.Hour)
	a.ErrorExcerpt = "ActionRequiredError: Increase limits for faster responses You're out of usage. Switch to Auto for more requests. Resets at " + reset.Format(time.RFC3339)
	dir := roots.AttemptDirFor(r.Home, a.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	a.PromptPath = filepath.Join(dir, "prompt.txt")
	for path, content := range map[string]string{a.PromptPath: "normal task", filepath.Join(dir, "output.log"): a.ErrorExcerpt} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.observePoolFailure(ctx, db, a); err != nil {
		t.Fatal(err)
	}
	if err := r.observeSuspectedPoolResult(ctx, db, a); err != nil {
		t.Fatal(err)
	}
	if states := quota.SuspectedExhaustions(r.Home, pool); len(states) != 0 {
		t.Fatalf("dated probe rearmed the old hold: %+v", states)
	}
	*now = reset.Add(-time.Second)
	if p := r.poolPolicy(ctx, []model.Channel{ch}); !p.PoolBlocked(ch.ID, "limited") || p.PoolBlocked(ch.ID, "auto") {
		t.Fatal("only the failed model should be held until its reset")
	}
	*now = reset
	if r.poolPolicy(ctx, []model.Channel{ch}).PoolBlocked(ch.ID, "limited") {
		t.Fatal("dated hold remained in effect at reset")
	}
}

func TestSuspectedQuotaHarvestsInCompletionOrder(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.GetProject(ctx, obj.Project)
	if err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"limited"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	r.Dispose = func(context.Context, *model.Card, harvest.Result) error { return nil }
	exit := 1
	for i, id := range []string{"z-first", "a-second"} {
		card := model.Card{ID: id, Objective: objID, Kind: model.KindDev, Status: model.CardHarvesting}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		dir := roots.AttemptDirFor(r.Home, id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte("usage limit"), 0600); err != nil {
			t.Fatal(err)
		}
		a := model.Attempt{ID: id, Card: card.ID, Route: model.Route{Channel: ch.ID, Model: "limited"},
			Worktree: project.RepoPath, Exit: &exit, ErrorClass: model.ErrorQuotaHit, EndedAt: now.Add(time.Duration(i) * time.Second)}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	states := quota.SuspectedExhaustions(r.Home, quota.PoolForChannel(r.Home, ch))
	if len(states) != 1 || states[0].Count != 2 || states[0].RecheckAt == nil {
		t.Fatalf("out-of-ID-order failures did not mark the pool: %+v", states)
	}
}

func TestSuspectedQuotaMarksAndClaimsOneTask(t *testing.T) {
	r, db, obj, now := subscriptionDispatch(t)
	ctx := t.Context()
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"limited", "auto"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(r.Home, ch)
	record := func(id, output string, class model.ErrorClass, outcome model.Outcome) {
		t.Helper()
		dir := roots.AttemptDirFor(r.Home, id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "prompt.txt")
		if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte(output), 0600); err != nil {
			t.Fatal(err)
		}
		a := model.Attempt{ID: id, PromptPath: path, Route: model.Route{Channel: ch.ID, Model: "limited"}, EndedAt: *now, ErrorClass: class, Outcome: outcome}
		if err := r.observeSuspectedPoolResult(ctx, db, a); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		class   model.ErrorClass
		outcome model.Outcome
		output  string
	}{
		{model.ErrorQuotaHit, model.OutcomeQuotaHit, "429"},
		{model.ErrorTransport, model.OutcomeTransport, "usage limit"},
		{model.ErrorTimeout, model.OutcomeTimeout, "usage limit"},
		{model.ErrorQuotaHit, model.OutcomeNoOutput, "usage limit"},
		{"", model.OutcomeQuotaHit, "usage limit"},
	} {
		record("ignored", c.output, c.class, c.outcome)
		if states := quota.SuspectedExhaustions(r.Home, pool); len(states) != 0 {
			t.Fatalf("unqualified result counted: %+v", states)
		}
	}
	record("first", "usage limit", model.ErrorQuotaHit, model.OutcomeQuotaHit)
	record("first", "usage limit", model.ErrorQuotaHit, model.OutcomeQuotaHit)
	if states := quota.SuspectedExhaustions(r.Home, pool); len(states) != 1 || states[0].Count != 1 || states[0].RecheckAt != nil {
		t.Fatalf("first observation: %+v", states)
	}
	*now = now.Add(time.Second)
	record("interrupted", "usage limit", model.ErrorTransport, model.OutcomeTransport)
	if states := quota.SuspectedExhaustions(r.Home, pool); len(states) != 0 {
		t.Fatalf("non-quota failure did not break the streak: %+v", states)
	}
	*now = now.Add(time.Second)
	record("restart", "usage limit", model.ErrorQuotaHit, model.OutcomeQuotaHit)
	*now = now.Add(time.Second)
	record("second", "usage limit", model.ErrorQuotaHit, model.OutcomeQuotaHit)
	policy := r.poolPolicy(ctx, []model.Channel{ch})
	if !policy.PoolBlocked(ch.ID, "limited") || policy.PoolBlocked(ch.ID, "auto") {
		t.Fatal("incorrect model hold")
	}
	other, err := store.Open(filepath.Join(r.Home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	card := model.Card{ID: "probe-card", Objective: obj, Kind: model.KindDev, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{ID: "probe-a", Card: card.ID, Route: model.Route{Channel: ch.ID, Model: "limited"}}
	if ok, err := r.claimPoolRecheck(ctx, db, attempt); err != nil || ok {
		t.Fatalf("early claim = %v, %v", ok, err)
	}
	*now = now.Add(12 * time.Hour)
	var wg sync.WaitGroup
	winners := make(chan string, 2)
	for i, conn := range []*store.Store{db, other} {
		a := attempt
		if i == 1 {
			a.ID = "probe-b"
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := r.claimPoolRecheck(ctx, conn, a)
			if err != nil {
				t.Error(err)
			} else if ok {
				winners <- a.ID
			}
		}()
	}
	wg.Wait()
	close(winners)
	if len(winners) != 1 {
		t.Fatalf("claims=%d, want 1", len(winners))
	}
	*now = now.Add(time.Minute)
	record(<-winners, "", model.ErrorTimeout, model.OutcomeTimeout)
	states := quota.SuspectedExhaustions(r.Home, pool)
	if len(states) != 1 || states[0].RecheckAt == nil || !states[0].RecheckAt.Equal(now.Add(12*time.Hour)) {
		t.Fatalf("failed probe did not rearm: %+v", states)
	}
	card.Channel = ch.ID
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.claimPoolRecheck(ctx, db, attempt); err != nil || !ok {
		t.Fatalf("explicit pin claim = %v, %v", ok, err)
	}
	if err := quota.ClearExhaustionPool(r.Home, pool, *now); err != nil {
		t.Fatal(err)
	}
	if states := quota.SuspectedExhaustions(r.Home, pool); len(states) != 0 {
		t.Fatalf("clear left states: %+v", states)
	}
}
