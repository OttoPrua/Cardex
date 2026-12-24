package route

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

type fixedQuota map[string]quota.Estimate

func (f fixedQuota) Remaining(_ context.Context, id string) (quota.Estimate, error) {
	if est, ok := f[id]; ok {
		return est, nil
	}
	return quota.Estimate{Unknown: true}, nil
}

func TestP0_2_ExcludeUnknownRejectsInvalidConfirmationAndSignalProvider(t *testing.T) {
	ch := model.Channel{
		ID:          "api-or-sub",
		Runner:      model.RunnerCodex,
		SourceGroup: "g1",
	}
	key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)

	// Signal with Provider set but NO confirmation must NOT be treated as subscription.
	req := Request{
		SubscriptionPolicy: &SubscriptionPolicy{
			Signals: map[string]quota.SubscriptionSignal{
				ch.ID: {Key: key, Provider: "codex", State: quota.SignalUnknown, UnknownWhy: quota.ReasonUnconfirmed},
			},
		},
	}
	if !excludeUnknown(req, ch) {
		t.Fatal("unconfirmed signal with Provider set must be excluded under auto unknown-quota policy")
	}

	// Non-nil confirmation with wrong fingerprint must NOT be treated as subscription.
	req.SubscriptionPolicy.Confirmations = map[string]*quota.MappingConfirmation{
		key: {Key: key, Provider: "codex", Fingerprint: "wrong-fp"},
	}
	if !excludeUnknown(req, ch) {
		t.Fatal("confirmation with mismatched fingerprint must be excluded")
	}

	// Non-nil confirmation with wrong key must NOT be treated as subscription.
	req.SubscriptionPolicy.Confirmations = map[string]*quota.MappingConfirmation{
		key: {Key: "channel:other", Provider: "codex", Fingerprint: quota.MappingFingerprint(ch, "codex")},
	}
	if !excludeUnknown(req, ch) {
		t.Fatal("confirmation with mismatched key must be excluded")
	}

	// Valid confirmation matching key, provider, and fingerprint allows subscription treatment.
	req.SubscriptionPolicy.Confirmations = map[string]*quota.MappingConfirmation{
		key: {Key: key, Provider: "codex", Fingerprint: quota.MappingFingerprint(ch, "codex")},
	}
	if excludeUnknown(req, ch) {
		t.Fatal("valid confirmation matching key/provider/fingerprint should be treated as subscription")
	}

	// Valid confirmation but usable signal with different provider must fail.
	req.SubscriptionPolicy.Signals[ch.ID] = quota.SubscriptionSignal{
		Key: key, Provider: "grok", State: quota.SignalUsable,
	}
	if !excludeUnknown(req, ch) {
		t.Fatal("usable signal with mismatched provider must be excluded")
	}
}

func TestP0_2_UncertainLegacyEstimateRejectedForMeteredAPI(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{
		ID:      "metered",
		Runner:  model.RunnerCodex,
		Health:  model.HealthOK,
		Models:  []string{"m1"},
		Redline: 0.2,
	}
	pos := []model.Positioning{{Model: "m1", Tiers: []model.Tier{model.TierT2}}}
	q := fixedQuota{
		"metered": {
			Ratio: 0.9, UsedTokens: 100, LimitTokens: 1000, Confidence: 0.5, Uncertain: true,
		},
	}
	req := Request{
		Card:        model.Card{ID: "c1", Kind: model.KindDev, Tier: model.TierT2},
		Channels:    []model.Channel{ch},
		Positioning: pos,
		Quota:       q,
		Now:         now,
	}
	if _, reason, err := Select(context.Background(), req); err == nil {
		t.Fatalf("expected uncertain legacy estimate to be rejected under auto policy, got %+v", reason)
	} else if len(reason.Filtered) == 0 || reason.Filtered[0].Reason != ReasonUnknownQuota {
		t.Fatalf("expected ReasonUnknownQuota, got err=%v filtered=%+v", err, reason.Filtered)
	}

	// Explicit allow admits when above redline.
	req.UnknownQuota = "allow"
	if _, _, err := Select(context.Background(), req); err != nil {
		t.Fatalf("expected allow policy to admit above-redline uncertain estimate, got %v", err)
	}

	// Even under allow, conservative max(snap, local) below redline is still rejected.
	q["metered"] = quota.Estimate{Ratio: 0.1, UsedTokens: 900, LimitTokens: 1000, Confidence: 0.5, Uncertain: true}
	if _, reason, err := Select(context.Background(), req); err == nil {
		t.Fatalf("expected uncertain estimate below redline to be rejected, got %+v", reason)
	} else if len(reason.Filtered) == 0 || reason.Filtered[0].Reason != ReasonRedline {
		t.Fatalf("expected ReasonRedline, got err=%v filtered=%+v", err, reason.Filtered)
	}
}

func TestP0_1_CandidateQuotaRefusal(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	ch := model.Channel{ID: "ch1", Health: model.HealthOK, Models: []string{"m1"}, Redline: 0.2}

	req := Request{
		UnknownQuota: "exclude",
		Quota:        fixedQuota{"ch1": {Unknown: true}},
		Now:          now,
	}
	if got := CandidateQuotaRefusal(context.Background(), req, ch, "m1"); got != ReasonUnknownQuota {
		t.Fatalf("got %q, want %q", got, ReasonUnknownQuota)
	}

	req.Quota = fixedQuota{"ch1": {Blocked: true, Reset: reset, LimitTokens: 100, UsedTokens: 10, Ratio: 0.9}}
	if got := CandidateQuotaRefusal(context.Background(), req, ch, "m1"); got != ReasonBlocked {
		t.Fatalf("got %q, want %q", got, ReasonBlocked)
	}

	req.Quota = fixedQuota{"ch1": {LimitTokens: 100, UsedTokens: 90, Ratio: 0.1}}
	if got := CandidateQuotaRefusal(context.Background(), req, ch, "m1"); got != ReasonRedline {
		t.Fatalf("got %q, want %q", got, ReasonRedline)
	}
}
