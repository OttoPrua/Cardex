package sched

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestHeldReviewDoesNotDropPin(t *testing.T) {
	home, db, repo := newHome(t)
	ctx := context.Background()
	_, obj := seedRepo(t, db, repo, "true")
	addPinChannel(t, db, pinChannel{id: "cha", modelName: "model-a", health: model.HealthAuthFailed, pref: 0})
	addPinChannel(t, db, pinChannel{id: "chb", modelName: "model-b", pref: 9})
	dev := model.Card{ID: "dev", Objective: obj, Kind: model.KindDev, Title: "dev", Status: model.CardReviewing}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID: "rv", Objective: obj, Kind: model.KindReview, Title: "rework review", Tier: model.TierT1,
		Status: model.CardReady, Channel: "cha", Model: "model-a",
		Body:       loop.AppendReviewHold("复核模式：review，档位 T1。", model.TierT1, "cha", "model-a"),
		Deps:       []string{"dev"},
		Acceptance: []string{"true"},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Prompt = func(context.Context, prompt.Input) (string, error) { return "PROMPT", nil }
	stopLaunchHosts(t, r)
	if err := r.Tick(ctx); err != nil {
		t.Fatal(readLog(home, err))
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(readLog(home, err))
	}
	got, err := db.GetCard(ctx, "rv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardNeedsInput || got.Channel != "cha" || got.Model != "model-a" {
		t.Fatalf("card %+v", got)
	}
	attempts, err := db.ListAttempts(ctx, "rv")
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 0 {
		t.Fatalf("attempts %+v", attempts)
	}
	assertOneQuestion(t, ctx, db, obj, "rv", "review hold unmet")
	assertNoPinEvent(t, ctx, db, "rv")
	assertObjectiveUntouched(t, ctx, db, obj, "", "")
}

func TestHeldReviewRouteDoesNotLowerModel(t *testing.T) {
	home, db, repo := newHome(t)
	ctx := context.Background()
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	channels := []model.Channel{{
		ID: "cha", Runner: model.RunnerFake, Family: "fam", SourceGroup: "fam",
		Models: []string{"low", "high"}, Concurrency: 2, Health: model.HealthOK, Tier: model.TierT3,
	}}
	pos := []model.Positioning{
		{Model: "low", Family: "fam", Tiers: []model.Tier{model.TierT3}},
		{Model: "high", Family: "fam", Tiers: []model.Tier{model.TierT1}},
	}
	r := New(home)
	body := loop.AppendReviewHold("复核模式：review，档位 T1。", model.TierT1, "cha", "low")

	t.Run("pinned model below the floor asks", func(t *testing.T) {
		card := model.Card{
			ID: "rv-low", Objective: obj.ID, Kind: model.KindReview, Title: "rework review", Tier: model.TierT1,
			Status: model.CardReady, Channel: "cha", Model: "low", Body: body, Deps: []string{"dev"},
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		rt, _, _, asked, err := r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierT1)
		if err != nil || !asked || rt.Channel != "" || rt.Model != "" {
			t.Fatalf("route %+v asked %v err %v", rt, asked, err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != model.CardNeedsInput || got.Channel != "cha" || got.Model != "low" {
			t.Fatalf("card %+v", got)
		}
		assertOneQuestion(t, ctx, db, obj.ID, card.ID, "review hold unmet")
		assertNoPinEvent(t, ctx, db, card.ID)
	})

	t.Run("channel pin uses a model that meets the floor", func(t *testing.T) {
		card := model.Card{
			ID: "rv-ch", Objective: obj.ID, Kind: model.KindReview, Title: "rework review", Tier: model.TierT1,
			Status: model.CardReady, Channel: "cha",
			Body: loop.AppendReviewHold("复核模式：review，档位 T1。", model.TierT1, "cha", ""),
		}
		before := append([]string(nil), channels[0].Models...)
		rt, _, _, asked, err := r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierT1)
		if err != nil || asked || rt.Channel != "cha" || rt.Model != "high" {
			t.Fatalf("route %+v asked %v err %v", rt, asked, err)
		}
		if strings.Join(channels[0].Models, ",") != strings.Join(before, ",") {
			t.Fatalf("channels mutated %v", channels[0].Models)
		}
	})

	t.Run("pinned model at the floor stays", func(t *testing.T) {
		card := model.Card{
			ID: "rv-high", Objective: obj.ID, Kind: model.KindReview, Title: "rework review", Tier: model.TierT1,
			Status: model.CardReady, Channel: "cha", Model: "high",
			Body: loop.AppendReviewHold("复核模式：review，档位 T1。", model.TierT1, "cha", "high"),
		}
		rt, _, _, asked, err := r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierT1)
		if err != nil || asked || rt.Channel != "cha" || rt.Model != "high" {
			t.Fatalf("route %+v asked %v err %v", rt, asked, err)
		}
	})

	t.Run("old marker restores a missing model pin", func(t *testing.T) {
		card := model.Card{
			ID: "rv-marker", Objective: obj.ID, Kind: model.KindReview, Tier: model.TierT1,
			Status: model.CardReady, Channel: "cha",
			Body: loop.AppendReviewHold("held", model.TierT1, "cha", "low"),
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		rt, _, _, asked, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierT1)
		if err != nil || !asked || rt.Model != "" {
			t.Fatalf("route %+v asked %v err %v", rt, asked, err)
		}
		assertOneQuestion(t, ctx, db, obj.ID, card.ID, "review hold unmet")
	})
}

func TestHeldReviewWaitsForConcurrency(t *testing.T) {
	home, db, repo := newHome(t)
	ctx := context.Background()
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	channels := []model.Channel{{ID: "reviewer", Family: "reviewer", Runner: model.RunnerFake, Models: []string{"strong"}, Health: model.HealthOK, Concurrency: 1}}
	pos := []model.Positioning{{Model: "strong", Tiers: []model.Tier{model.TierT1}}}
	r := New(home)
	for _, pin := range []struct{ id, channel, name string }{
		{"auto", "", ""}, {"pinned", "reviewer", "strong"},
	} {
		t.Run(pin.id, func(t *testing.T) {
			card := model.Card{ID: pin.id, Objective: objID, Kind: model.KindReview, Status: model.CardReady, Tier: model.TierT1,
				Body: loop.AppendReviewHold("held", model.TierT1, pin.channel, pin.name)}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			rt, _, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, map[string]int{"reviewer": 1}, nil, model.TierNone)
			if (!errors.Is(err, route.ErrNoCandidate) && !errors.Is(err, route.ErrPinnedUnavailable)) || settled || rt.Channel != "" {
				t.Fatalf("busy route %+v settled %v err %v", rt, settled, err)
			}
			if got, err := db.GetCard(ctx, card.ID); err != nil || got.Status != model.CardReady {
				t.Fatalf("card %+v err %v", got, err)
			}
			if questions, err := db.ListQuestions(ctx, objID); err != nil || len(questions) != 0 {
				t.Fatalf("questions %+v err %v", questions, err)
			}
			rt, reason, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierNone)
			if err != nil || settled || rt.Channel != "reviewer" || reason.SelectedTier(rt) != model.TierT1 {
				t.Fatalf("free route %+v reason %+v settled %v err %v", rt, reason, settled, err)
			}
		})
	}
}

func TestReviewSummaryIgnoresAuthorPinAndRetainsRetryTier(t *testing.T) {
	home, db, repo := newHome(t)
	ctx := context.Background()
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Channel, obj.Model = "author", "draft"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	addPinChannel(t, db, pinChannel{id: "author", modelName: "draft"})
	addPinChannel(t, db, pinChannel{id: "reviewer", modelName: "strong"})
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The cross-family review has to borrow T2 from its requested T3.
	pos := []model.Positioning{
		{Model: "draft", Family: "author", Tiers: []model.Tier{model.TierT3}},
		{Model: "strong", Family: "reviewer", Tiers: []model.Tier{model.TierT2}},
	}
	for _, row := range pos {
		row.ID = "pos-" + row.Family
		if err := db.UpdatePositioning(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	card := model.Card{ID: "rv", Objective: objID, Kind: model.KindReview, Title: "review", Status: model.CardReady,
		Tier: model.TierT3, AuthorFamily: "author", Deps: []string{"dev"}}
	dev := model.Card{ID: "dev", Objective: objID, Kind: model.KindDev, Title: "dev", Status: model.CardReviewing}
	for _, c := range []*model.Card{&dev, &card} {
		if err := db.CreateCard(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	r := New(home)
	r.Prompt = func(context.Context, prompt.Input) (string, error) { return "PROMPT", nil }
	r.Launch = func(context.Context, string, string) (int, error) { return 0, errors.New("fake launch failure") }
	if _, err := r.launchCard(ctx, db, card, obj, channels, pos, nil, nil); err != nil {
		t.Fatal(err)
	}
	loadSummary := func(id string) {
		t.Helper()
		sum, err := harvest.LoadSummary(harvest.SummaryPath(home, model.Attempt{ID: id}))
		if err != nil || !sum.Match || sum.Runner != string(model.RunnerFake) || sum.Channel != "reviewer" || sum.Model != "strong" ||
			sum.Tier != model.TierT2 || sum.Expected != (harvest.ExpectedRun{Tier: "T3"}) {
			t.Fatalf("summary %+v err %v", sum, err)
		}
	}
	if failed, err := db.ListAttempts(ctx, card.ID); err != nil || len(failed) != 1 || failed[0].Outcome != model.OutcomeLaunchFailed {
		t.Fatalf("failed attempts %+v err %v", failed, err)
	} else {
		loadSummary(failed[0].ID)
	}
	r.Launch = func(context.Context, string, string) (int, error) { return 84, nil }
	// The failed launch committed a Waiting/backoff revision. A retained
	// Ready snapshot must not authorize another host/attempt. Release backoff
	// through the same step as dispatch and then load its new Ready revision.
	if ch, err := r.launchCard(ctx, db, card, obj, channels, pos, nil, nil); err != nil || ch != "" {
		t.Fatalf("stale review retry launched %q, err %v", ch, err)
	}
	now := r.now().Add(time.Hour)
	if err := releaseDueBackoff(ctx, db, now); err != nil {
		t.Fatal(err)
	}
	r.Now = func() time.Time { return now }
	card, err = db.GetCard(ctx, card.ID)
	if err != nil || card.Status != model.CardReady {
		t.Fatalf("review retry did not become ready: %+v %v", card, err)
	}
	if ch, err := r.launchCard(ctx, db, card, obj, channels, pos, nil, nil); err != nil || ch != "reviewer" {
		t.Fatalf("retry channel %q err %v", ch, err)
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil || len(attempts) != 2 {
		t.Fatalf("attempts %+v err %v", attempts, err)
	}
	attempt := newestAttempt(attempts)
	if err := os.WriteFile(filepath.Join(attempt.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []bool{false, true} {
		if legacy {
			attempt.RouteReason.Dispatch = nil
		}
		res, err := harvest.Harvest(ctx, r.harvestInput(ctx, db, card, attempt, 0, nil))
		if err != nil || res.EvidenceErr != nil || res.Outcome != model.OutcomePassed {
			t.Fatalf("legacy %v result %+v err %v", legacy, res, err)
		}
		loadSummary(attempt.ID)
	}
	card.Body = loop.AppendReviewHold("held", model.TierT2, "", "")
	rt, reason, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierNone)
	if err != nil || settled || rt.Channel != "reviewer" || reason.SelectedTier(rt) != model.TierT2 {
		t.Fatalf("held route %+v reason %+v settled %v err %v", rt, reason, settled, err)
	}
}

type stubHeldQuotas map[string]quota.Estimate

func (s stubHeldQuotas) Remaining(_ context.Context, channelID string) (quota.Estimate, error) {
	if est, ok := s[channelID]; ok {
		return est, nil
	}
	return quota.Estimate{Ratio: 1, Unknown: true}, nil
}

func TestHeldReviewUnmetPreservesFilteredReasons(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	const baseText = "no available channel/model meets the retained tier and pins"

	t.Run("unpinned redline preserves all filtered candidates and prefers without-occupancy probe", func(t *testing.T) {
		home, db, repo := newHome(t)
		ctx := context.Background()
		_, objID := seedRepo(t, db, repo, "true")
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		channels := []model.Channel{
			{ID: "ch-beta", Runner: model.RunnerFake, Family: "fam-b", Models: []string{"m-beta"}, Health: model.HealthOK, Concurrency: 1, Redline: 0.2},
			{ID: "ch-alpha", Runner: model.RunnerFake, Family: "fam-a", Models: []string{"m-alpha"}, Health: model.HealthOK, Concurrency: 1, Redline: 0.2},
		}
		pos := []model.Positioning{
			{Model: "m-beta", Family: "fam-b", Tiers: []model.Tier{model.TierT1}},
			{Model: "m-alpha", Family: "fam-a", Tiers: []model.Tier{model.TierT1}},
		}
		quotas := stubHeldQuotas{
			"ch-alpha": {Ratio: 0.05, LimitTokens: 100, UsedTokens: 95, Reset: now.Add(time.Hour)},
			"ch-beta":  {Ratio: 0.10, LimitTokens: 100, UsedTokens: 90, Reset: now.Add(time.Hour)},
		}
		card := model.Card{
			ID: "rv-redline", Objective: objID, Kind: model.KindReview, Tier: model.TierT1, Status: model.CardReady,
			Body: loop.AppendReviewHold("held", model.TierT1, "", ""),
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.Now = func() time.Time { return now }
		// Mark ch-alpha busy too; without-occupancy probe still fails with redline and should be preferred.
		_, _, _, asked, err := r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, map[string]int{"ch-alpha": 1}, quotas, model.TierT1)
		if err != nil || !asked {
			t.Fatalf("asked=%v err=%v", asked, err)
		}
		qs, err := db.ListQuestions(ctx, objID)
		if err != nil || len(qs) != 1 {
			t.Fatalf("questions=%+v err=%v", qs, err)
		}
		text := qs[0].Text
		wantSuffix := baseText + "; filtered: ch-alpha/m-alpha: redline; ch-beta/m-beta: redline"
		if !strings.Contains(text, wantSuffix) {
			t.Fatalf("question text = %q, want substring %q", text, wantSuffix)
		}
		if strings.Contains(text, "concurrency") {
			t.Fatalf("transient concurrency leaked into settled question: %q", text)
		}
	})

	t.Run("unpinned health degraded appears in question text", func(t *testing.T) {
		home, db, repo := newHome(t)
		ctx := context.Background()
		_, objID := seedRepo(t, db, repo, "true")
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		channels := []model.Channel{
			{ID: "ch-deg", Runner: model.RunnerFake, Family: "fam-d", Models: []string{"m-deg"}, Health: model.HealthDegraded, Concurrency: 1},
		}
		pos := []model.Positioning{
			{Model: "m-deg", Family: "fam-d", Tiers: []model.Tier{model.TierT1}},
		}
		card := model.Card{
			ID: "rv-deg", Objective: objID, Kind: model.KindReview, Tier: model.TierT1, Status: model.CardReady,
			Body: loop.AppendReviewHold("held", model.TierT1, "", ""),
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.Now = func() time.Time { return now }
		_, _, _, asked, err := r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierT1)
		if err != nil || !asked {
			t.Fatalf("asked=%v err=%v", asked, err)
		}
		qs, err := db.ListQuestions(ctx, objID)
		if err != nil || len(qs) != 1 {
			t.Fatalf("questions=%+v err=%v", qs, err)
		}
		if !strings.Contains(qs[0].Text, baseText) || !strings.Contains(qs[0].Text, "ch-deg/m-deg: health degraded") {
			t.Fatalf("question text = %q", qs[0].Text)
		}
	})

	t.Run("pinned health degraded appears in question text", func(t *testing.T) {
		home, db, repo := newHome(t)
		ctx := context.Background()
		_, objID := seedRepo(t, db, repo, "true")
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		channels := []model.Channel{
			{ID: "ch-deg", Runner: model.RunnerFake, Family: "fam-d", Models: []string{"m-deg"}, Health: model.HealthDegraded, Concurrency: 1},
		}
		pos := []model.Positioning{
			{Model: "m-deg", Family: "fam-d", Tiers: []model.Tier{model.TierT1}},
		}
		card := model.Card{
			ID: "rv-pin-deg", Objective: objID, Kind: model.KindReview, Tier: model.TierT1, Status: model.CardReady,
			Channel: "ch-deg", Model: "m-deg",
			Body: loop.AppendReviewHold("held", model.TierT1, "ch-deg", "m-deg"),
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.Now = func() time.Time { return now }
		_, _, _, asked, err := r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierT1)
		if err != nil || !asked {
			t.Fatalf("asked=%v err=%v", asked, err)
		}
		qs, err := db.ListQuestions(ctx, objID)
		if err != nil || len(qs) != 1 {
			t.Fatalf("questions=%+v err=%v", qs, err)
		}
		if !strings.Contains(qs[0].Text, baseText) || !strings.Contains(qs[0].Text, "ch-deg/m-deg: health degraded") {
			t.Fatalf("question text = %q", qs[0].Text)
		}
	})

	t.Run("pinned quotaBlocked surfaces quota_blocked reason", func(t *testing.T) {
		home, db, repo := newHome(t)
		ctx := context.Background()
		_, objID := seedRepo(t, db, repo, "true")
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		channels := []model.Channel{
			{ID: "ch-q", Runner: model.RunnerFake, Family: "fam-q", Models: []string{"m-q"}, Health: model.HealthOK, Concurrency: 1},
		}
		pos := []model.Positioning{
			{Model: "m-q", Family: "fam-q", Tiers: []model.Tier{model.TierT1}},
		}
		quotas := stubHeldQuotas{
			"ch-q": {Blocked: true, Reset: now.Add(time.Hour)},
		}
		card := model.Card{
			ID: "rv-pin-qb", Objective: objID, Kind: model.KindReview, Tier: model.TierT1, Status: model.CardReady,
			Channel: "ch-q", Model: "m-q",
			Body: loop.AppendReviewHold("held", model.TierT1, "ch-q", "m-q"),
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.Now = func() time.Time { return now }
		_, _, _, asked, err := r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, nil, quotas, model.TierT1)
		if err != nil || !asked {
			t.Fatalf("asked=%v err=%v", asked, err)
		}
		qs, err := db.ListQuestions(ctx, objID)
		if err != nil || len(qs) != 1 {
			t.Fatalf("questions=%+v err=%v", qs, err)
		}
		if !strings.Contains(qs[0].Text, baseText) || !strings.Contains(qs[0].Text, "ch-q: quota_blocked") {
			t.Fatalf("question text = %q", qs[0].Text)
		}
	})

	t.Run("negative case without filtered candidates omits filtered suffix", func(t *testing.T) {
		home, db, repo := newHome(t)
		ctx := context.Background()
		_, objID := seedRepo(t, db, repo, "true")
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		channels := []model.Channel{
			{ID: "ch-low", Runner: model.RunnerFake, Family: "fam-l", Models: []string{"m-low"}, Health: model.HealthOK, Concurrency: 1},
		}
		pos := []model.Positioning{
			{Model: "m-low", Family: "fam-l", Tiers: []model.Tier{model.TierT3}},
		}
		card := model.Card{
			ID: "rv-no-filter", Objective: objID, Kind: model.KindReview, Tier: model.TierT1, Status: model.CardReady,
			Channel: "ch-low", Model: "m-low",
			Body: loop.AppendReviewHold("held", model.TierT1, "ch-low", "m-low"),
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.Now = func() time.Time { return now }
		_, _, _, asked, err := r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierT1)
		if err != nil || !asked {
			t.Fatalf("asked=%v err=%v", asked, err)
		}
		qs, err := db.ListQuestions(ctx, objID)
		if err != nil || len(qs) != 1 {
			t.Fatalf("questions=%+v err=%v", qs, err)
		}
		if !strings.Contains(qs[0].Text, baseText) {
			t.Fatalf("missing base text in %q", qs[0].Text)
		}
		if strings.Contains(qs[0].Text, "; filtered:") {
			t.Fatalf("unexpected filtered suffix in %q", qs[0].Text)
		}
	})

	t.Run("formatHeldReviewFiltered deduplicates sorts and bounds length", func(t *testing.T) {
		var many []model.FilteredCandidate
		for i := 0; i < 30; i++ {
			id := "channel-" + string(rune('a'+(i%26))) + "-" + string(rune('0'+(i/10)))
			many = append(many,
				model.FilteredCandidate{Channel: id, Model: "long-model-name-for-bounds-test", Reason: route.ReasonRedline},
				model.FilteredCandidate{Channel: id, Model: "long-model-name-for-bounds-test", Reason: route.ReasonRedline},
			)
		}
		got := formatHeldReviewFiltered(nil, many)
		if len(got) > maxHeldReviewFilteredLen {
			t.Fatalf("formatted length %d exceeds bound %d: %q", len(got), maxHeldReviewFilteredLen, got)
		}
		if !strings.Contains(got, " more") {
			t.Fatalf("expected truncation summary in %q", got)
		}

		// Boundary cases: single oversized item, multiple oversized items,
		// exact-boundary first item + trailing items, and multi-byte UTF-8.
		cases := []struct {
			name       string
			candidates []model.FilteredCandidate
			wantSuffix string
		}{
			{
				name: "single oversized ASCII item",
				candidates: []model.FilteredCandidate{
					{Channel: "ch-a", Model: strings.Repeat("m", 450), Reason: route.ReasonRedline},
				},
				wantSuffix: "...",
			},
			{
				name: "multiple oversized ASCII items",
				candidates: []model.FilteredCandidate{
					{Channel: "ch-a", Model: strings.Repeat("m", 450), Reason: route.ReasonRedline},
					{Channel: "ch-b", Model: strings.Repeat("n", 450), Reason: route.ReasonRedline},
				},
				wantSuffix: "...; +1 more",
			},
			{
				name: "exact 400-byte first item with second item",
				candidates: []model.FilteredCandidate{
					// "ch-a/" (5) + model + ": redline" (9) = 400 => len(model) = 386
					{Channel: "ch-a", Model: strings.Repeat("x", 386), Reason: route.ReasonRedline},
					{Channel: "ch-b", Model: "short", Reason: route.ReasonRedline},
				},
				wantSuffix: "...; +1 more",
			},
			{
				name: "398-byte first item with second item",
				candidates: []model.FilteredCandidate{
					// "ch-a/" (5) + model + ": redline" (9) = 398 => len(model) = 384
					{Channel: "ch-a", Model: strings.Repeat("x", 384), Reason: route.ReasonRedline},
					{Channel: "ch-b", Model: "short", Reason: route.ReasonRedline},
				},
				wantSuffix: "...; +1 more",
			},
			{
				name: "391-byte first item fits exactly with '; +1 more'",
				candidates: []model.FilteredCandidate{
					// "ch-a/" (5) + model + ": redline" (9) = 391 => len(model) = 377; 391 + len("; +1 more") (9) = 400
					{Channel: "ch-a", Model: strings.Repeat("x", 377), Reason: route.ReasonRedline},
					{Channel: "ch-b", Model: "short", Reason: route.ReasonRedline},
				},
				wantSuffix: "; +1 more",
			},
			{
				name: "multi-byte UTF-8 oversized item with more remaining",
				candidates: []model.FilteredCandidate{
					{Channel: "ch-a", Model: strings.Repeat("界", 200), Reason: route.ReasonRedline},
					{Channel: "ch-b", Model: "m-b", Reason: route.ReasonRedline},
					{Channel: "ch-c", Model: "m-c", Reason: route.ReasonRedline},
				},
				wantSuffix: "...; +2 more",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out := formatHeldReviewFiltered(nil, tc.candidates)
				if len(out) > maxHeldReviewFilteredLen {
					t.Fatalf("len=%d exceeds %d: %q", len(out), maxHeldReviewFilteredLen, out)
				}
				if !utf8.ValidString(out) {
					t.Fatalf("invalid UTF-8 output: %q", out)
				}
				if !strings.HasSuffix(out, tc.wantSuffix) {
					t.Fatalf("output %q missing suffix %q", out, tc.wantSuffix)
				}
			})
		}
	})
}
