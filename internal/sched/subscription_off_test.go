package sched

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestSubscriptionAllOffDispatchBaseline(t *testing.T) {
	ctx := t.Context()
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")
	addPinChannel(t, db, pinChannel{id: "preferred", modelName: "ma", pref: 1, redline: .8})
	addPinChannel(t, db, pinChannel{id: "alternate", modelName: "mb", pref: 2})
	cards := []model.Card{
		{ID: "automatic", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady},
		{ID: "explicit", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, Channel: "alternate"},
	}
	for _, c := range cards {
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"schedules":[],"subscription_routing":{"mode":"off","redline_mode":"off","reset_boost_mode":"off","groups":["*"],"rules":[{"id":"disabled","mode":"off","match":{"channel":"preferred","provider":"codex","window":{"period":"weekly"}},"exclude_below":0.99}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	ch, err := db.GetChannel(ctx, "preferred")
	if err != nil {
		t.Fatal(err)
	}
	remaining := 0.04
	snapshot := quota.Subscription{Provider: "codex", Source: "codex-cli", CapturedAt: r.Now(), Windows: []quota.SubscriptionWindow{
		{ID: "secondary", Period: "weekly", Remaining: &remaining, ResetAt: r.Now().Add(time.Hour)},
	}}
	if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, snapshot.Provider, r.Now()); err != nil {
		t.Fatal(err)
	}
	r.Prompt = func(context.Context, prompt.Input) (string, error) { return "synthetic", nil }
	r.Launch = func(ctx context.Context, _, id string) (int, error) {
		a, err := db.GetAttempt(ctx, id)
		if err != nil {
			return 0, err
		}
		a.PID = os.Getpid()
		return a.PID, db.UpdateAttempt(ctx, &a)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	type decision struct {
		Status model.CardStatus
		Route  model.Route
		Reason model.RouteReason
	}
	got := make([]decision, 0, len(cards))
	for _, c := range cards {
		card, err := db.GetCard(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		attempts, err := db.ListAttempts(ctx, c.ID)
		if err != nil || len(attempts) != 1 {
			t.Fatalf("%s: attempts=%+v err=%v", c.ID, attempts, err)
		}
		got = append(got, decision{card.Status, attempts[0].Route, attempts[0].RouteReason})
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	const baseline = `[{"Status":"running","Route":{"channel":"preferred","model":"ma"},"Reason":{"candidates":[{"channel":"preferred","model":"ma","family":"preferred","tier":"T2","preference":1,"remaining":0},{"channel":"alternate","model":"mb","family":"alternate","tier":"T2","preference":2,"remaining":0}],"filtered":[],"scores":[{"channel":"preferred","model":"ma","score":0},{"channel":"alternate","model":"mb","score":0}],"dispatch":{"runner":"fake"}}},{"Status":"running","Route":{"channel":"alternate","model":"mb"},"Reason":{"candidates":[{"channel":"alternate","model":"mb","family":"alternate","tier":"T2","preference":0,"remaining":0}],"filtered":[],"scores":[{"channel":"alternate","model":"mb","score":0}],"dispatch":{"runner":"fake","expected_channel":"alternate"}}}]`
	if string(data) != baseline {
		t.Fatalf("dispatch changed from baseline:\n%s", data)
	}
}
