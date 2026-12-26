package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestDispatchProfileConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	path := filepath.Join(home, "config.json")
	raw := `{"active_profile":"burst","dispatch_profiles":{
		"burst":{"kinds":{"dev":{"channel":"c","model":"m"},"invented":{"channel":"x","model":"y"},"review":{"channel":"x"}},
		"review_focus":"  <!-- cardex-card -->` + strings.Repeat("界", 1000) + `  ","expires_at":"2030-01-01T08:00:00+08:00"},
		"bad":{"expires_at":"tomorrow"},"roles":{"roles":{"author":"x"}}}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	p := cfg.DispatchProfile(cfg.ActiveProfile)
	if len(cfg.Warnings) != 4 || len(cfg.DispatchProfiles) != 1 || p == nil || len(p.Kinds) != 1 ||
		p.Kinds[model.KindDev] != (model.Route{Channel: "c", Model: "m"}) {
		t.Fatalf("profile %+v warnings %v", p, cfg.Warnings)
	}
	focus := cfg.DispatchProfiles["burst"].ReviewFocus
	if len(focus) > 2048 || !strings.HasPrefix(focus, "&lt;!--") {
		t.Fatalf("focus not normalized, bytes=%d", len(focus))
	}
	end := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if p.Status(end.Add(-time.Nanosecond)) != "active" || p.Status(end) != "expired" || p.Status(end.Add(time.Second)) != "expired" {
		t.Fatal("wrong expiry boundary")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != raw {
		t.Fatalf("profile resolution changed config: %v", err)
	}
}

func TestDispatchProfileDevRoute(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	f := newFx(t, model.ModeAuto)
	t.Setenv("CARDEX_HOME", f.home)
	f.channel("a", "first", "shared")
	f.channel("b", "second", "shared")
	f.writeConfig(`{"active_profile":"global","dispatch_profiles":{
		"global":{"kinds":{"dev":{"channel":"a","model":"shared"}}},
		"burst":{"kinds":{"dev":{"channel":"b","model":"shared"}},"expires_at":"2030-01-01T00:00:00Z"}}}`)
	card := f.card(model.Card{ID: "dev", Tier: model.TierT2})
	if err := f.db.SetObjectiveProfile(f.ctx, f.obj.ID, "burst"); err != nil {
		t.Fatal(err)
	}
	end := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	req, err := routeRequestFrom(f.ctx, f.db, card, f.obj, end.Add(-time.Second), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if ch, name := route.EffectivePin(req); ch != "" || name != "" {
		t.Fatalf("unexpected pin %q %q", ch, name)
	}
	got, why, err := route.Select(f.ctx, req)
	if err != nil || got.Channel != "b" || why.Profile == nil || !why.Profile.Applied {
		t.Fatalf("override route %+v profile %+v err %v", got, why.Profile, err)
	}
	req.Now = end
	got, why, err = route.Select(f.ctx, req)
	if err != nil || got.Channel != "a" || why.Profile.Name != "burst" || why.Profile.Status != "expired" || why.Profile.Applied {
		t.Fatalf("expired route %+v profile %+v err %v", got, why.Profile, err)
	}
}

func TestDispatchProfileDevRouteRetainsReviewHold(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	f := newFx(t, model.ModeAuto)
	t.Setenv("CARDEX_HOME", f.home)
	f.channel("a", "first", "original")
	f.channel("b", "second", "other")
	f.writeConfig(`{"active_profile":"burst","dispatch_profiles":{"burst":{"kinds":{"review":{"channel":"b","model":"other"}}}}}`)
	card := f.card(model.Card{ID: "review", Kind: model.KindReview, Tier: model.TierT3,
		Body: AppendReviewHold("held", model.TierT2, "a", "original")})
	req, err := routeRequestFrom(f.ctx, f.db, card, f.obj, time.Now(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	rt, why, err := route.Select(f.ctx, req)
	if err != nil || rt.Channel != "a" || rt.Model != "original" || req.Card.Tier != model.TierT2 ||
		why.Profile == nil || why.Profile.Applied {
		t.Fatalf("held review route %+v profile %+v err %v", rt, why.Profile, err)
	}
}
