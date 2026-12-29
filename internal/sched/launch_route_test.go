package sched

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func unknownQuotaFixture(t *testing.T, config string) (*Runner, *store.Store, route.Request) {
	t.Helper()
	now := time.Now().UTC()
	home, db, obj, r := speedWorld(t, now)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "sub", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"worker"}, Tier: model.TierT2}
	row := model.Positioning{ID: "p-worker", Model: "worker", Tiers: []model.Tier{model.TierT2}, Preference: 2}
	if err := db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.CreatePositioning(t.Context(), &row); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "work", Kind: model.KindDev, Objective: obj.ID, Status: model.CardReady, Tier: model.TierT2}
	return r, db, launchRequest(card, obj, []model.Channel{ch}, []model.Positioning{row}, nil, nil, "", now)
}

func TestPreviewDispatchUnknownQuotaAndBalance(t *testing.T) {
	ctx := t.Context()
	r, db, req := unknownQuotaFixture(t, `{"channel_billing":{"sub":"subscription"}}`)
	check := func(want string) {
		t.Helper()
		got, err := r.PreviewDispatch(ctx, db, req.Objective.ID, []model.Card{req.Card})
		if err != nil || got[req.Card.ID].Status != want || want == "parallel" && got[req.Card.ID].Channel != "sub" {
			t.Fatalf("preview want %s, got %+v, err %v", want, got, err)
		}
	}
	check("parallel")
	cfg := `{"channel_billing":{"sub":"subscription"},"subscription_routing":{"balance":{"mode":"balanced","pools":[
		{"id":"shared","match":{"channels":["sub"]},"max_inflight":1,"windows":[{"id":"week","estimated_cost":0.05}]}
	]}}}`
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	other := req.Card
	other.ID = "other"
	got, err := r.PreviewDispatch(ctx, db, req.Objective.ID, []model.Card{req.Card, other})
	if err != nil || got["work"].Status == got["other"].Status || r.balanceOccReady {
		t.Fatalf("first wave must share one slot without changing runner occupancy: %+v %v", got, err)
	}
	other.Status = model.CardRunning
	if err := db.CreateCard(ctx, &other); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "open", Card: other.ID, StartedAt: req.Now, Route: model.Route{Channel: "sub", Model: "worker"}}); err != nil {
		t.Fatal(err)
	}
	check("queued")
}

func TestPreviewDispatchStrictBudgetBalanceBypass(t *testing.T) {
	r, db, req := unknownQuotaFixture(t, `{"channel_billing":{"sub":"subscription"},"subscription_routing":{"balance":{"mode":"balanced","pools":[
		{"id":"shared","match":{"channels":["sub"]},"windows":[{"id":"week","reserve":0.2,"estimated_cost":0.05}]}
	]}}}`)
	if err := db.ConfigureStrictAttemptBudget(t.Context(), req.Objective.ID, model.StrictAttemptBudget{AttemptTokens: 100, ObjectiveTokens: 200}); err != nil {
		t.Fatal(err)
	}
	got, err := r.PreviewDispatch(t.Context(), db, req.Objective.ID, []model.Card{req.Card})
	if err != nil || got[req.Card.ID].Status != "parallel" {
		t.Fatalf("strict budget preview: %+v %v", got, err)
	}
}

func TestSavedRouteUnknownQuotaPositioning(t *testing.T) {
	for _, mode := range []string{"confirmed", "allow"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cfg := `{}`
			if mode == "allow" {
				cfg = `{"unknown_quota":"allow"}`
			}
			r, db, req := unknownQuotaFixture(t, cfg)
			ch := req.Channels[0]
			if mode == "confirmed" {
				if _, err := quota.SaveMappingConfirmation(r.Home, ch, string(ch.Runner), req.Now); err != nil {
					t.Fatal(err)
				}
			}
			// A fresh selection would prefer a different route.
			alt := model.Channel{ID: "alt", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"other"}}
			row := model.Positioning{ID: "p-other", Model: "other", Tiers: []model.Tier{model.TierT2}, Preference: 1}
			if err := db.CreateChannel(ctx, &alt); err != nil {
				t.Fatal(err)
			}
			if err := db.CreatePositioning(ctx, &row); err != nil {
				t.Fatal(err)
			}
			req.Channels = append(req.Channels, alt)
			req.Positioning = append(req.Positioning, row)
			if err := db.CreateCard(ctx, &req.Card); err != nil {
				t.Fatal(err)
			}
			saved := model.Route{Channel: ch.ID, Model: ch.Models[0]}
			if err := db.AppendEvent(ctx, &model.Event{TS: req.Now, Entity: "card:" + req.Card.ID, Type: model.EventLaunchFailed,
				Data: json.RawMessage(`{"channel":"sub","model":"worker","step":"checkout"}`)}); err != nil {
				t.Fatal(err)
			}
			if retryNeedsSelection(ctx, req, saved) || automaticCandidateTier(ctx, req, ch, saved) != model.TierT2 {
				t.Fatal("positioning check rejected eligible saved route")
			}
			got, _, _, settled, err := r.reuseSavedRoute(ctx, db, req.Card, req.Objective, saved, req.Channels, req.Positioning, nil, nil, "")
			if err != nil || settled || got != saved {
				t.Fatalf("reuse: %+v settled=%v %v", got, settled, err)
			}
			sim, err := r.SimulateRoute(ctx, db, req.Card.ID, "current")
			if err != nil || sim.Path != "saved_route" {
				t.Fatalf("simulate: %+v %v", sim, err)
			}
			if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(`{"channel_billing":{"sub":"metered_api"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			got, _, _, _, err = r.reuseSavedRoute(ctx, db, req.Card, req.Objective, saved, req.Channels, req.Positioning, nil, nil, "")
			if err != nil || got.Channel != alt.ID {
				t.Fatalf("positioning bypass leaked into real admission: %+v %v", got, err)
			}
		})
	}
}

func TestNoCandidateUnknownQuotaFallback(t *testing.T) {
	ctx := t.Context()
	r, db, req := unknownQuotaFixture(t, `{"channel_billing":{"sub":"subscription"},"subscription_routing":{"balance":{"mode":"balanced","pools":[
		{"id":"shared","match":{"channels":["sub"]},"windows":[{"id":"week","reserve":0.2,"estimated_cost":0.05}]}
	]}}}`)
	if err := db.CreateCard(ctx, &req.Card); err != nil {
		t.Fatal(err)
	}
	r.noteNoCandidate(ctx, db, req.Card, req.Objective, req.Channels, req.Positioning, nil, nil, route.ErrPinnedUnavailable)
	events, err := db.ListEvents(ctx, "card:"+req.Card.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == EventRouteNoCandidate {
			data := string(event.Data)
			if !strings.Contains(data, "sub/worker: missing") || strings.Contains(data, route.ReasonUnknownQuota) {
				t.Fatalf("wrong fallback reason: %s", data)
			}
			return
		}
	}
	t.Fatal("no route_no_candidate event")
}
