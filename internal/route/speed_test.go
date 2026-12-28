package route

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/runner"
)

func TestSpeedSelectFiltersAndManualPin(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	codex := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}}
	fake := model.Channel{ID: "fake", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}}
	pos := []model.Positioning{{Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}}
	support := func(ch model.Channel, speed string) bool {
		return runner.SupportsSpeed(ch, speed, nil)
	}
	rt, reason, err := Select(context.Background(), Request{
		Card: model.Card{Kind: model.KindDev, Tier: model.TierT2}, Channels: []model.Channel{fake, codex},
		Positioning: pos, Now: now, UnknownQuota: "allow", RequestedSpeed: model.SpeedFast, SpeedSource: model.SpeedSourceProfile,
		SpeedSupported: support,
	})
	if err != nil || rt.Channel != "codex" || rt.Speed != model.SpeedFast || reason.Dispatch == nil || reason.Dispatch.SpeedSource != model.SpeedSourceProfile {
		t.Fatalf("select %+v err %v reason %+v", rt, err, reason.Dispatch)
	}
	if !hasSpeedReason(reason.Filtered, "fake") {
		t.Fatalf("filtered %+v", reason.Filtered)
	}
	pinned := markManualPin(model.Card{Kind: model.KindDev, Tier: model.TierT2, Channel: "fake", Model: "m"})
	_, reason, err = Select(context.Background(), Request{
		Card: pinned, Channels: []model.Channel{fake, codex}, Now: now, RequestedSpeed: model.SpeedFast, SpeedSupported: support,
	})
	if !errors.Is(err, ErrPinnedUnavailable) || !hasSpeedReason(reason.Filtered, "fake") {
		t.Fatalf("manual pin err %v filtered %+v", err, reason.Filtered)
	}
	_, _, err = Select(context.Background(), Request{
		Card: pinned, Channels: []model.Channel{fake}, Now: now, RequestedSpeed: model.SpeedFast,
	})
	if !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("nil predicate err %v", err)
	}
}

func TestSpeedModelOnlySkipsUnsupportedChannel(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	slow := model.Channel{ID: "slow", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}}
	fast := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}}
	pos := []model.Positioning{{Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}}
	support := func(ch model.Channel, speed string) bool {
		return runner.SupportsSpeed(ch, speed, nil)
	}
	card := model.Card{Kind: model.KindDev, Tier: model.TierT2, Model: "m"}
	rt, reason, err := Select(context.Background(), Request{
		Card: card, Channels: []model.Channel{slow, fast}, Positioning: pos, Now: now,
		UnknownQuota: "allow", RequestedSpeed: model.SpeedFast, SpeedSource: model.SpeedSourceCard, SpeedSupported: support,
	})
	if err != nil || rt.Channel != "codex" || rt.Model != "m" || rt.Speed != model.SpeedFast {
		t.Fatalf("model pin %+v %v %+v", rt, err, reason.Filtered)
	}
	if !hasSpeedReason(reason.Filtered, "slow") {
		t.Fatalf("filtered %+v", reason.Filtered)
	}
	manual := markManualPin(card)
	rt, reason, err = Select(context.Background(), Request{
		Card: manual, Channels: []model.Channel{slow, fast}, Now: now, RequestedSpeed: model.SpeedFast, SpeedSupported: support,
	})
	if err != nil || rt.Channel != "codex" || rt.Speed != model.SpeedFast || !hasSpeedReason(reason.Filtered, "slow") {
		t.Fatalf("manual model pin %+v %v %+v", rt, err, reason.Filtered)
	}
	_, reason, err = Select(context.Background(), Request{
		Card: manual, Channels: []model.Channel{slow}, Now: now, RequestedSpeed: model.SpeedFast, SpeedSupported: support,
	})
	if !errors.Is(err, ErrPinnedUnavailable) || !hasSpeedReason(reason.Filtered, "slow") {
		t.Fatalf("all unsupported %+v %v", reason.Filtered, err)
	}
	for _, item := range reason.Filtered {
		if item.Channel == "" {
			t.Fatalf("empty channel %+v", reason.Filtered)
		}
	}
}

func TestSpeedModelOnlyBlockedCarrierWaits(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	slow := model.Channel{ID: "slow", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}}
	fast := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}}
	support := func(ch model.Channel, speed string) bool {
		return runner.SupportsSpeed(ch, speed, nil)
	}
	card := model.Card{Kind: model.KindDev, Tier: model.TierT2, Model: "m"}
	blocked := quota.ExhaustionScopes{"*": true}
	policy := &SubscriptionPolicy{PoolBlocks: map[string]PoolBlock{
		slow.ID: {Scopes: blocked},
		fast.ID: {Scopes: blocked},
	}}
	_, reason, err := Select(context.Background(), Request{
		Card: card, Channels: []model.Channel{slow, fast}, Now: now, SubscriptionPolicy: policy,
		RequestedSpeed: model.SpeedFast, SpeedSupported: support,
	})
	if !errors.Is(err, ErrNoCandidate) || errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("pool wait err %v", err)
	}
	if !hasReason(reason.Filtered, fast.ID, ReasonExhaustionPool) || !hasSpeedReason(reason.Filtered, slow.ID) {
		t.Fatalf("pool filtered %+v", reason.Filtered)
	}
	_, reason, err = Select(context.Background(), Request{
		Card: card, Channels: []model.Channel{slow, fast}, Now: now, Quota: blockedQuotas{reset: now.Add(time.Hour)},
		RequestedSpeed: model.SpeedFast, SpeedSupported: support,
	})
	if !errors.Is(err, ErrNoCandidate) || errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("quota wait err %v", err)
	}
	if !hasReason(reason.Filtered, fast.ID, ReasonBlocked) || !hasSpeedReason(reason.Filtered, slow.ID) {
		t.Fatalf("quota filtered %+v", reason.Filtered)
	}
}

type blockedQuotas struct{ reset time.Time }

func (q blockedQuotas) Remaining(context.Context, string) (quota.Estimate, error) {
	return quota.Estimate{Blocked: true, Reset: q.reset}, nil
}

func TestSpeedReleasedPinIgnoresSpeed(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	card := model.Card{ID: "c", Channel: "new", Model: "m"}
	payload, err := json.Marshal(map[string]any{
		"pin_channel": "old", "pin_model": "m", "channel": "new", "model": "m", "speed": "fast",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := ReleasedPinForReplacement(card, []model.Event{{
		Type: "pin_released", Entity: "card:c", Data: payload,
	}})
	if !ok || got.Channel != "old" || got.Model != "m" {
		t.Fatalf("released %+v %v", got, ok)
	}
}

func TestSpeedPrecedence(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	now := time.Now()
	profile := &DispatchProfile{Name: "burst", Kinds: map[model.CardKind]model.Route{
		model.KindDev: {Channel: "codex", Model: "m", Speed: model.SpeedFast},
	}}
	card := model.Card{Kind: model.KindDev, Speed: model.SpeedFast}
	speed, source := ResolveRequestedSpeed(card, profile, now)
	if speed != model.SpeedFast || source != model.SpeedSourceCard {
		t.Fatalf("card wins %q %q", speed, source)
	}
	card.Speed = ""
	speed, source = ResolveRequestedSpeed(card, profile, now)
	if speed != model.SpeedFast || source != model.SpeedSourceProfile {
		t.Fatalf("profile speed %q %q", speed, source)
	}
	card.Speed = ""
	profile.ExpiresAt = ptrTime(now.Add(-time.Minute))
	speed, source = ResolveRequestedSpeed(card, profile, now)
	if speed != "" || source != "" {
		t.Fatalf("expired profile %q %q", speed, source)
	}
}

func hasSpeedReason(filtered []model.FilteredCandidate, channel string) bool {
	return hasReason(filtered, channel, ReasonSpeedUnsupported)
}

func hasReason(filtered []model.FilteredCandidate, channel, reason string) bool {
	for _, item := range filtered {
		if item.Channel == channel && item.Reason == reason {
			return true
		}
	}
	return false
}

func ptrTime(v time.Time) *time.Time { return &v }
