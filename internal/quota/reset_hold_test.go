package quota

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func quotaEvent(t *testing.T, h ResetHold, at time.Time) model.Event {
	t.Helper()
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	return model.Event{Type: ResetHoldEvent, TS: at, Entity: "channel:" + h.Channel, Data: raw}
}

func TestCursorResetEvidenceExactDateAndAmbiguity(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const stem = "Your usage limits will reset when your monthly cycle ends on "
	for _, tc := range []struct {
		label, raw, date, reset string
	}{
		{"date only", stem + "12/17/2026.", "2026-12-17", ""},
		{"locale ambiguous", stem + "04/05/2026.", "", ""},
		{"invalid date", stem + "02/30/2026.", "", ""},
		{"ISO date", stem + "2026-12-17.", "2026-12-17", ""},
		{"exact", "usage limit; reset at 2026-12-17T20:15:00+08:00", "", "2026-12-17T12:15:00Z"},
		{"clock without association", "usage limit; log at 2026-12-17T20:15:00+08:00", "", ""},
		{"conflicting exact times", "usage limit; reset at 2026-12-17T00:00:00Z; reset at 2026-12-17T01:00:00Z", "", ""},
		{"conflicting exact and date", stem + "12/17/2026; reset at 2026-12-18T01:00:00Z", "", ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			h, ok := ObserveCursorReset(ch, "grok-4.7-high", tc.raw)
			if !ok || h.Date != tc.date {
				t.Fatalf("hold=%+v ok=%t", h, ok)
			}
			if tc.reset == "" {
				if !h.Reset.IsZero() {
					t.Fatalf("invented time: %s", h.Reset)
				}
			} else if h.Reset.Format(time.RFC3339Nano) != tc.reset {
				t.Fatalf("reset %s, want %s", h.Reset, tc.reset)
			}
		})
	}
	if _, ok := ObserveCursorReset(ch, "grok-4.7-high", "Authentication forbidden"); ok {
		t.Fatal("authentication is not quota evidence")
	}
}

func TestCursorResetUnknownModelKeepsOwnDateWithoutPoolContext(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const modelName = "synthetic-unmapped-model"
	for _, diagnostic := range []string{
		"quota exhausted; reset on 2026-12-17",
		"Your usage limits will reset when your monthly cycle ends on 12/17/2026.",
		"quota exhausted; reset on 2026-12-17\nCursor Models pool resets at 2026-12-19T12:00:00Z",
		"quota exhausted; reset on 2026-12-17\nOther Models pool reset after 2026-12-19T12:00:00Z",
	} {
		holds := ObserveCursorResets(ch, modelName, diagnostic)
		if len(holds) != 1 || holds[0].Model != modelName || holds[0].Pool != "" || holds[0].Date != "2026-12-17" ||
			holds[0].Unresolved || !holds[0].Reset.IsZero() {
			t.Fatalf("own date was treated as a pool qualifier or borrowed pool timing: %q => %+v", diagnostic, holds)
		}
	}
}

func TestCursorResetStrictAfterRetainsExclusivityAtExactEquality(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const pool = "Cursor Models pool exhausted; "
	bound := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	reported := bound.Add(-3 * time.Hour)
	stamp := bound.Format(time.RFC3339Nano)
	observe := func(diagnostic string) ResetHold {
		t.Helper()
		h, ok := ObserveCursorReset(ch, name, diagnostic)
		if !ok {
			t.Fatalf("missing affirmative hold: %q", diagnostic)
		}
		return h
	}
	for _, fixture := range []struct {
		operator string
		strict   bool
	}{{"after", true}, {"not before", false}, {"no earlier than", false}} {
		t.Run(fixture.operator, func(t *testing.T) {
			timing := "reset " + fixture.operator + " " + stamp
			floor := bound
			if fixture.strict {
				floor = floor.Add(time.Nanosecond)
			}
			modelClock := "quota exhausted; reset at " + stamp
			qualifier := "Cursor Models pool " + timing
			for _, fields := range []string{modelClock + "\n" + qualifier, qualifier + "\n" + modelClock} {
				h := observe(fields)
				if h.Model != name || h.Pool != "" || h.Unresolved != fixture.strict ||
					(fixture.strict && !h.Reset.IsZero()) || (!fixture.strict && !h.Reset.Equal(bound)) {
					t.Fatalf("pool lower-bound equality misclassified independent model clock: %+v", h)
				}
			}
			lower := observe(pool + timing)
			if !lower.Unresolved || !lower.Reset.IsZero() || lower.ConstraintReset != floor.Format(time.RFC3339Nano) {
				t.Fatalf("lower bound gained expiry or exclusivity disappeared: %+v", lower)
			}
			var summarized CursorQuotaTimingBounds
			if !summarized.Observe(pool+timing, true, false) {
				t.Fatal("could not summarize a valid lower bound")
			}
			overflow := observe("Cursor Models pool exhausted\n" + strings.Join(summarized.OverflowFacts(), "\n"))
			if !overflow.Unresolved || !overflow.Reset.IsZero() || overflow.ConstraintReset != lower.ConstraintReset {
				t.Fatalf("overflow reconstruction changed bound semantics: %+v", overflow)
			}
			boundOnly := []model.Event{quotaEvent(t, lower, reported)}
			farLater := bound.Add(7 * 24 * time.Hour)
			if _, held := CursorResetHolds(boundOnly, farLater).For(ch, name, farLater); !held {
				t.Fatal("bound-only hold reopened without positive time")
			}
			atEquality := append(boundOnly, quotaEvent(t, observe(pool+"reset at "+stamp), reported.Add(time.Hour)))
			if _, held := CursorResetHolds(atEquality, bound).For(ch, name, bound); held != fixture.strict {
				t.Fatalf("persisted %s equality incorrectly changed availability: held=%v", fixture.operator, held)
			}
			if fixture.strict {
				compatible := observe(pool + "reset at " + floor.Format(time.RFC3339Nano))
				refined := append(atEquality, quotaEvent(t, compatible, reported.Add(2*time.Hour)))
				if _, held := CursorResetHolds(refined, floor).For(ch, name, floor); held {
					t.Fatal("independently affirmed first compatible exact instant was not eligible")
				}
			}
		})
	}
	date := observe(pool + "reset after 2026-12-17")
	if !date.Unresolved || date.Date != "" || date.ConstraintDay != "2026-12-18" || !date.Reset.IsZero() {
		t.Fatalf("exclusive civil day turned into a public expiry or lost its next eligible boundary: %+v", date)
	}
	for _, unsupported := range []string{
		"reset after 9999-12-31T23:59:59.999999999Z",
		"reset at 2026-12-17T12:00:00.0000000001Z",
	} {
		h := observe(pool + unsupported)
		if !h.Unresolved || !h.Reset.IsZero() || h.ConstraintReset != "" {
			t.Fatalf("unrepresentable time became a rounded expiry or bound: %+v", h)
		}
	}
}

func TestCursorResetScopesAndOfflineRenewal(t *testing.T) {
	observed := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	afterDate := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, SourceGroup: "sub", Health: model.HealthOK}
	alias := ch
	alias.ID = "alias"
	other := alias
	other.SourceGroup = "another"
	const title = "Your usage limits will reset when your monthly cycle ends on 12/17/2026."
	h, _ := ObserveCursorReset(ch, "grok-4.7-high", title)
	events := []model.Event{quotaEvent(t, h, observed)}
	view := CursorResetHolds(events, afterDate)
	if _, held := view.For(alias, "grok-4.7-high", afterDate); !held {
		t.Fatal("date-only and login health do not clear the hold")
	}
	if _, held := view.For(alias, "grok-4.6-high", afterDate); held {
		t.Fatal("unrelated model blocked")
	}
	if _, held := view.For(other, "grok-4.7-high", afterDate); held {
		t.Fatal("unrelated account blocked")
	}
	shared, _ := ObserveCursorReset(ch, "grok-4.7-high", "Cursor Models pool exhausted. "+title)
	sharedEvents := []model.Event{quotaEvent(t, shared, observed)}
	if _, held := CursorResetHolds(sharedEvents, afterDate).For(alias, "grok-4.6-high", afterDate); !held {
		t.Fatal("explicit shared pool not shared")
	}
	if _, held := CursorResetHolds(sharedEvents, afterDate).For(alias, "gemini-4-carbon-high", afterDate); held {
		t.Fatal("separate pool blocked")
	}
	for _, pool := range []struct{ text, modelName, scope string }{
		{"Cursor Models pool exhausted", "grok-4.7-high", cursorModels},
		{"Other Models pool exhausted", "gemini-4-carbon-high", otherModels},
	} {
		if got, ok := ObserveCursorReset(ch, pool.modelName, pool.text); !ok || got.Pool != pool.scope || got.Model != "" {
			t.Fatalf("standalone pool evidence: %+v %t", got, ok)
		}
	}
	remaining := .2
	snapshot := Subscription{
		Provider: "cursor", Source: "web", CapturedAt: afterDate, State: "known",
		Windows: []SubscriptionWindow{{Name: "quota", Remaining: &remaining, ResetAt: afterDate.AddDate(0, 1, 0)}},
	}
	if got := CursorResetRenewals(ch, snapshot, events, afterDate); len(got) != 0 {
		t.Fatal("generic remaining cannot release a model hold")
	}
	snapshot.Windows[0].Name = "Other Models"
	if got := CursorResetRenewals(ch, snapshot, sharedEvents, afterDate); len(got) != 0 {
		t.Fatal("third-party pool cannot release included")
	}
	snapshot.Windows[0].Name = "Cursor Models"
	early := snapshot
	early.CapturedAt = afterDate.Add(-48 * time.Hour)
	if got := CursorResetRenewals(ch, early, sharedEvents, early.CapturedAt); len(got) != 0 {
		t.Fatal("positive remaining does not clear a hold before the reported day")
	}
	if got := CursorResetRenewals(ch, snapshot, events, afterDate); len(got) != 0 {
		t.Fatal("pool label cannot release independently limited model")
	}
	releases := CursorResetRenewals(ch, snapshot, sharedEvents, afterDate)
	if len(releases) != 1 {
		t.Fatalf("renewal events: %+v", releases)
	}
	later := afterDate.Add(48 * time.Hour)
	if _, held := CursorResetHolds(append(sharedEvents, releases...), later).For(alias, "grok-4.6-high", later); held {
		t.Fatal("persisted verified renewal did not release the hold")
	}
	snapshot.Windows[0].Name = "grok-4.7-high"
	releases = CursorResetRenewals(ch, snapshot, events, afterDate)
	if len(releases) != 1 {
		t.Fatalf("exact model renewal events: %+v", releases)
	}
	if _, held := CursorResetHolds(append(events, releases...), afterDate).For(ch, h.Model, afterDate); held {
		t.Fatal("exact model renewal did not release")
	}
}

func TestCursorResetOnlyAffirmedPoolsAndTheirOwnTiming(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const attempted = "grok-4.7-high"
	const otherClaim = "Other Models pool exhausted; reset at 2026-12-17T12:00:00Z"
	const includedClaim = "Cursor Models pool exhausted; reset at 2026-12-18T12:00:00Z"

	for _, diag := range []string{otherClaim, otherClaim + "\n" + CursorQuotaUnresolvedDiagnostic} {
		holds := ObserveCursorResets(ch, attempted, diag)
		if len(holds) != 1 || holds[0].Pool != "other_models" || holds[0].CoversModel(attempted) {
			t.Fatalf("other-pool or timing veto fabricated an attempted-model hold: %+v", holds)
		}
	}
	if h := ObserveCursorResets(ch, attempted, CursorQuotaUnresolvedDiagnostic); len(h) != 0 {
		t.Fatalf("timing veto is not generic exhaustion: %+v", h)
	}
	independent := ObserveCursorResets(ch, attempted, "quota exhausted\n"+otherClaim)
	if len(independent) != 2 || !independent[0].CoversModel(attempted) || independent[0].Pool != "" ||
		!independent[0].Reset.IsZero() || independent[1].Reset.IsZero() {
		t.Fatalf("independent generic exhaustion should protect the attempted model without borrowing the other time: %+v", independent)
	}
	for _, diag := range []string{includedClaim + "\n" + otherClaim, otherClaim + "\n" + includedClaim} {
		holds := ObserveCursorResets(ch, attempted, diag)
		if len(holds) != 2 || holds[0].Pool != "cursor_models" || holds[1].Pool != "other_models" ||
			!holds[0].Reset.After(holds[1].Reset) || holds[1].Reset.IsZero() {
			t.Fatalf("named scope bounded timing was lost or assigned across pools: %+v", holds)
		}
		for _, qualification := range []string{CursorQuotaUnresolvedDiagnostic, "reset at 2026-12-16T12:00:00Z"} {
			for _, h := range ObserveCursorResets(ch, attempted, diag+"\n"+qualification) {
				if !h.Unresolved || !h.Reset.IsZero() {
					t.Fatalf("unscoped timing or uncertainty did not veto expiry: %+v", h)
				}
			}
		}
	}
}

func TestCursorResetMonthlyCalendarCannotProveAttemptedModelBesideNamedPool(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const attempted = "grok-4.7-high"
	const calendar = "Your usage limits will reset when your monthly cycle ends on 12/17/2026."
	const named = "Other Models pool exhausted; reset at 2026-12-17T12:00:00Z"
	legacy := ObserveCursorResets(ch, attempted, calendar)
	if len(legacy) != 1 || legacy[0].Model != attempted || legacy[0].Date != "2026-12-17" {
		t.Fatalf("standalone legacy monthly timing was lost: %+v", legacy)
	}
	for _, diagnostic := range []string{calendar + "\n" + named, named + "\n" + calendar} {
		holds := ObserveCursorResets(ch, attempted, diagnostic)
		if len(holds) != 1 || holds[0].Pool != "other_models" || holds[0].CoversModel(attempted) ||
			!holds[0].Unresolved || !holds[0].Reset.IsZero() {
			t.Fatalf("monthly information created a model hold or authorized time for the named pool: %+v", holds)
		}
		affirmed := ObserveCursorResets(ch, attempted, diagnostic+"\nquota exhausted")
		if len(affirmed) != 2 || affirmed[0].Model != attempted || affirmed[1].Pool != "other_models" {
			t.Fatalf("independent generic exhaustion was not respected: %+v", affirmed)
		}
	}
	terminal := "ActionRequiredError: You've hit your usage limit. " + calendar
	if h := ObserveCursorResets(ch, attempted, named+"\n"+terminal); len(h) != 2 || h[0].Model != attempted {
		t.Fatalf("known positive monthly error envelope should have independent model authority: %+v", h)
	}
}

func TestCursorResetNamedUncertaintyOnlyVetoesItsOwnClock(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const attempted = "grok-4.7-high"
	const included = "Cursor Models pool exhausted; reset at 2026-12-17T12:00:00Z"
	for _, tc := range []struct {
		context      string
		includedTime bool
		otherHold    bool
	}{
		{"Other Models pool exhausted; reset unknown", true, true},
		{"Other Models pool exhausted\n" + CursorQuotaOtherTimingUnresolved, true, true},
		{CursorQuotaOtherTimingUnresolved, true, false},
		{CursorQuotaIncludedTimingUnresolved, false, false},
		{CursorQuotaUnresolvedDiagnostic, false, false},
	} {
		for _, diag := range []string{included + "\n" + tc.context, tc.context + "\n" + included} {
			holds := ObserveCursorResets(ch, attempted, diag)
			if len(holds) == 0 || holds[0].Pool != "cursor_models" ||
				(!holds[0].Reset.IsZero()) != tc.includedTime ||
				(len(holds) == 2) != tc.otherHold {
				t.Fatalf("wrong scope or timer for %q: %+v", diag, holds)
			}
			if tc.otherHold && (holds[1].Pool != "other_models" || !holds[1].Unresolved || !holds[1].Reset.IsZero()) {
				t.Fatalf("other pool uncertainty borrowed a positive timer: %+v", holds)
			}
		}
	}
	if h := ObserveCursorResets(ch, attempted, CursorQuotaOtherTimingUnresolved); len(h) != 0 {
		t.Fatalf("scope-only timing context invented exhaustion: %+v", h)
	}
}

func TestCursorResetNewerUnverifiedObservationDoesNotExpireWithOldExact(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	observed := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	exact, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T23:00:00-08:00")
	for _, text := range []string{
		"Your usage limits will reset when your monthly cycle ends on 2027-01-17.",
		"Your usage limits will reset when your monthly cycle ends on 01/02/2027.",
	} {
		h, _ := ObserveCursorReset(ch, name, text)
		events := []model.Event{quotaEvent(t, exact, observed), quotaEvent(t, h, observed.Add(time.Hour))}
		now := exact.Reset.Add(time.Hour)
		got, held := CursorResetHolds(events, now).For(ch, name, now)
		if !held || !got.Reset.IsZero() || got.Date != h.Date {
			t.Fatalf("prior window expired incompatible new evidence: got=%+v held=%t", got, held)
		}
	}
}

func TestCursorResetSequentialEvidenceNeverMovesCalendarHoldEarlier(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const dated = "reset on 2026-12-17"
	const unknown = ""
	const exact = "reset at 2026-12-17T12:00:00Z"
	const earlierExact = "reset at 2026-12-16T10:00:00Z"
	const laterExact = "reset at 2026-12-19T00:00:00Z"
	for _, tc := range []struct {
		name, prior, next, date string
		wantExact, unresolved   bool
	}{
		{"calendar_then_earlier_date", dated, "reset on 2026-12-16", "", false, true},
		{"calendar_then_later_date", dated, "reset on 2027-01-17", "2027-01-17", false, false},
		{"calendar_then_unknown", dated, unknown, "", false, false},
		{"calendar_then_earlier_exact", dated, earlierExact, "", false, true},
		{"calendar_then_unknown_offset", dated, "reset at 2026-12-17T12:00:00-00:00", "", false, true},
		{"calendar_then_later_local_day_inside_bound", dated, "reset at 2026-12-18T00:00:00+23:00", "", false, true},
		{"calendar_then_corroborating_exact", dated, exact, "2026-12-17", true, false},
		{"calendar_then_later_exact", dated, laterExact, "", true, false},
		{"unknown_then_calendar", unknown, dated, "2026-12-17", false, false},
		{"unknown_then_exact", unknown, exact, "", true, false},
		{"exact_then_calendar", exact, dated, "2026-12-17", true, false},
		{"exact_then_unknown", exact, unknown, "", false, false},
		{"exact_then_earlier_exact", exact, earlierExact, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observe := func(detail string) ResetHold {
				text := "quota exhausted"
				if detail != "" {
					text += "; " + detail
				}
				h, ok := ObserveCursorReset(ch, name, text)
				if !ok {
					t.Fatal("invalid fixture evidence")
				}
				return h
			}
			before := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
			at := before.Add(time.Hour)
			prior, next := observe(tc.prior), observe(tc.next)
			if !next.SameEpisode(prior, at) {
				t.Fatal("different evidence before known rollover created another episode")
			}
			events := []model.Event{quotaEvent(t, prior, before), quotaEvent(t, next, at)}
			h, held := CursorResetHolds(events, at).For(ch, name, at)
			if !held || tc.wantExact != !h.Reset.IsZero() || h.Unresolved != tc.unresolved || h.Date != tc.date {
				t.Fatalf("unexpected hold projection: got=%+v held=%v", h, held)
			}
		})
	}
	const day = "quota exhausted; reset on 2026-12-17"
	prior, _ := ObserveCursorReset(ch, name, day)
	bare, _ := ObserveCursorReset(ch, name, "quota exhausted")
	shorter, _ := ObserveCursorReset(ch, name, "quota exhausted; "+earlierExact)
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	evidence := []model.Event{quotaEvent(t, prior, at), quotaEvent(t, bare, at.Add(time.Hour)), quotaEvent(t, shorter, at.Add(2*time.Hour))}
	between := at.Add(11 * time.Hour)
	if h, held := CursorResetHolds(evidence, between).For(ch, name, between); !held || !h.Unresolved || !h.Reset.IsZero() {
		t.Fatalf("weak bare evidence displaced the previous calendar constraint: %+v held=%v", h, held)
	}
}

func TestCursorResetConflictingSingleDiagnosticPreservesSameBoundAsBatch(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const short = "quota exhausted; reset at 2026-12-17T10:00:00Z"
	const long = "quota exhausted; reset at 2026-12-17T14:00:00Z"
	const date = "quota exhausted; reset on 2026-12-19"
	observe := func(diagnostic string) ResetHold {
		t.Helper()
		h, ok := ObserveCursorReset(ch, name, diagnostic)
		if !ok {
			t.Fatal("invalid fixture diagnostic")
		}
		return h
	}
	before := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, second, bound, boundDay, corroborated string
	}{
		{"exact_vs_exact", long, "2026-12-17T14:00:00Z", "", long},
		{"exact_vs_calendar", date, "2026-12-17T10:00:00Z", "2026-12-19", "quota exhausted; reset at 2026-12-19T12:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := observe(short + "\n" + tc.second)
			if !one.Unresolved || !one.Reset.IsZero() || one.Date != "" || one.ResetDay != "" || one.ConstraintReset != tc.bound || one.ConstraintDay != tc.boundDay {
				t.Fatalf("ambiguous diagnostic lost its bounded constraint or gained a public reset: %+v", one)
			}
			for _, seed := range [][]model.Event{{quotaEvent(t, one, before)}, {quotaEvent(t, observe(short), before), quotaEvent(t, observe(tc.second), before)}} {
				seed = append(seed, quotaEvent(t, observe(short), before.Add(time.Hour)))
				between := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
				if h, held := CursorResetHolds(seed, between).For(ch, name, between); !held || !h.Unresolved || !h.Reset.IsZero() {
					t.Fatalf("earlier repeated clock reopened conflicting window: %+v held=%v", h, held)
				}
				seed = append(seed, quotaEvent(t, observe(tc.corroborated), between))
				if h, held := CursorResetHolds(seed, between).For(ch, name, between); !held || h.Unresolved || h.Reset.IsZero() {
					t.Fatalf("later compatible exact evidence failed to refine pause: %+v held=%v", h, held)
				}
			}
		})
	}
}

func TestCursorResetConflictingExactEvidenceCannotInheritEarlierExpiry(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const monthly = "Your usage limits will reset when your monthly cycle ends on 12/17/2026."
	observed := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	exact, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00Z")
	conflict, ok := ObserveCursorReset(ch, name, monthly+" quota exhausted; reset at 2026-12-17T12:00:00Z; reset at 2026-12-17T13:00:00Z.")
	if !ok || !conflict.Unresolved || conflict.Date != "" || !conflict.Reset.IsZero() {
		t.Fatalf("same-dated contradictory exact evidence must persist as unresolved: %+v", conflict)
	}
	events := []model.Event{quotaEvent(t, exact, observed), quotaEvent(t, conflict, observed.Add(time.Hour))}
	date, _ := ObserveCursorReset(ch, name, monthly)
	events = append(events, quotaEvent(t, date, observed.Add(2*time.Hour)))
	at := exact.Reset.Add(2 * time.Hour)
	if got, held := CursorResetHolds(events, at).For(ch, name, at); !held || !got.Unresolved || !got.Reset.IsZero() {
		t.Fatalf("older exact time came back through a weaker report: %+v held=%t", got, held)
	}
	now := at.Add(72 * time.Hour)
	remaining := .3
	s := Subscription{Provider: "cursor", Source: "web", CapturedAt: now, State: "known",
		Windows: []SubscriptionWindow{{Name: name, Remaining: &remaining, ResetAt: now.AddDate(0, 1, 0)}}}
	if got := CursorResetRenewals(ch, s, events, now); len(got) != 0 {
		t.Fatal("unresolved contradictory evidence cannot establish the previous cycle")
	}
	newExact, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2027-01-17T12:00:00Z")
	events = append(events, quotaEvent(t, newExact, now))
	got, held := CursorResetHolds(events, now).For(ch, name, now)
	if !held || got.Unresolved || !got.Reset.Equal(newExact.Reset) {
		t.Fatalf("later independent coherent exact report did not refine hold: %+v held=%t", got, held)
	}
}

func TestCursorResetSimultaneousDistinctExactReportsConflictInBothOrders(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	first, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00Z")
	second, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T13:00:00Z")
	for _, observed := range []time.Time{first.Reset.Add(-time.Hour), first.Reset} {
		a, b := quotaEvent(t, first, observed), quotaEvent(t, second, observed)
		a.ID, b.ID = "a", "b"
		for _, events := range [][]model.Event{{a, b}, {b, a}} {
			now := second.Reset.Add(time.Hour)
			got, held := CursorResetHolds(events, now).For(ch, name, now)
			if !held || !got.Unresolved || !got.Reset.IsZero() {
				t.Fatalf("simultaneous conflicting evidence selected a reset: got=%+v held=%t", got, held)
			}
		}
	}
}

func TestCursorResetIncompleteResetClauseCannotBeIgnored(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const valid = "quota exhausted; reset at 2026-12-17T12:00:00+08:00"
	for _, local := range []string{"reset at 2026-12-17T13:00:00", "reset on 2026-12-17 13:00:00", "reset at 2026-12-17T13"} {
		for _, diagnostic := range []string{valid + "; " + local, local + "; " + valid} {
			got, ok := ObserveCursorReset(ch, name, diagnostic)
			if !ok || !got.Unresolved || !got.Reset.IsZero() {
				t.Fatalf("incomplete reset clause ignored: %+v", got)
			}
		}
	}
	got, ok := ObserveCursorReset(ch, name, valid+"\nreported at 2026-12-17 13:00:00")
	if !ok || got.Unresolved || got.Reset.IsZero() {
		t.Fatalf("unrelated log clock became reset evidence: %+v", got)
	}
}

func TestCursorResetISOCalendarClauseMustAgreeWithExactEvidence(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const exact = "quota exhausted; reset at 2026-12-17T23:00:00-08:00"
	for _, tc := range []struct {
		diagnostic string
		date       string
		exact      bool
		unresolved bool
	}{
		{"quota exhausted; reset on 2026-12-17.", "2026-12-17", false, false},
		{exact + "\nreset on 2026-12-17.", "2026-12-17", true, false},
		{exact + "\nreset on 2026-12-18.", "", false, true},
		{"quota exhausted; reset on 2026-12-18\nreset at 2026-12-17T23:00:00-08:00", "", false, true},
		{"quota exhausted; reset on 2026-12-17; resets on 2027-01-17", "", false, true},
		{exact + "\naudit log dated 2026-12-18.", "", true, false},
	} {
		h, ok := ObserveCursorReset(ch, name, tc.diagnostic)
		if !ok || h.Date != tc.date || (!h.Reset.IsZero()) != tc.exact || h.Unresolved != tc.unresolved {
			t.Fatalf("diagnostic %q: got=%+v", tc.diagnostic, h)
		}
	}
}

func TestCursorResetUnsupportedExplicitValueIsUnresolved(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const exact = "quota exhausted; reset at 2026-12-17T12:00:00Z"
	for _, claim := range []string{
		"reset on 12/18/2026", "resets 12/18/2026", "reset: 12/18/2026", "reset date is December 18", "reset in 3 hours", "reset at 13:00", "reset on:",
		"Your usage limits will reset when your monthly cycle ends on December 17",
	} {
		for _, diagnostic := range []string{exact + "; " + claim, claim + "; " + exact} {
			h, ok := ObserveCursorReset(ch, name, diagnostic)
			if !ok || !h.Unresolved || !h.Reset.IsZero() || h.Date != "" {
				t.Fatalf("claimed but unsupported value %q was ignored: %+v", diagnostic, h)
			}
		}
	}
	h, ok := ObserveCursorReset(ch, name, exact+"\naudit log at 12/18/2026\ndo not rerun this replay manually")
	if !ok || h.Unresolved || h.Reset.IsZero() {
		t.Fatalf("unrelated prose or audit date counted as a reset claim: %+v", h)
	}
}

func TestCursorResetOnlyCompletePositiveAssertionAuthorizesAnExpiry(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const stamp = "2026-12-17T12:00:00Z"
	exact, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at "+stamp)
	observed := exact.Reset.Add(-time.Hour)
	for _, phrase := range []string{
		"will not reset at " + stamp,
		"reset after " + stamp,
		"reset no sooner than " + stamp,
		"reset at " + stamp + " or later",
		"reset at " + stamp + "; this is only an estimate",
		"quota may reset at " + stamp,
		"Your usage limits will reset when your monthly cycle ends on 12/17/2026 or 12/18/2026",
		"no reset scheduled",
		"reset unknown",
		"reset canceled",
		"resetting disabled",
	} {
		for _, fields := range []string{"quota exhausted; " + phrase, "quota exhausted; reset at " + stamp + "\n" + phrase} {
			h, ok := ObserveCursorReset(ch, name, fields)
			if !ok || !h.Unresolved || !h.Reset.IsZero() {
				t.Fatalf("qualified assertion %q became an exact reset: %+v", fields, h)
			}
			now := exact.Reset.Add(24 * time.Hour)
			if _, held := CursorResetHolds([]model.Event{quotaEvent(t, h, observed)}, now).For(ch, name, now); !held {
				t.Fatal("qualifying prose unblocked the model")
			}
		}
	}
	if _, held := CursorResetHolds([]model.Event{quotaEvent(t, exact, observed)}, exact.Reset).For(ch, name, exact.Reset); held {
		t.Fatal("complete positive exact assertion did not expire")
	}
}

func TestCursorResetUnknownOffsetCannotCorroborateSameTimeCalendar(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	exact, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00-00:00")
	date, _ := ObserveCursorReset(ch, name, "quota exhausted; reset on 2026-12-17")
	if exact.Reset.IsZero() || exact.ResetDay != "" {
		t.Fatalf("fixture requires a valid instant but unknown local representation: %+v", exact)
	}
	observed := exact.Reset.Add(-time.Hour)
	a, b := quotaEvent(t, exact, observed), quotaEvent(t, date, observed)
	for _, events := range [][]model.Event{{a, b}, {b, a}} {
		now := exact.Reset.Add(time.Hour)
		if got, held := CursorResetHolds(events, now).For(ch, name, now); !held || !got.Unresolved || !got.Reset.IsZero() {
			t.Fatalf("simultaneous calendar date improperly matched unknown timezone: %+v, held=%v", got, held)
		}
	}
}

func TestCursorResetTiedCalendarAndTwoOffsetRepresentationsAreOrderIndependent(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	date, _ := ObserveCursorReset(ch, name, "quota exhausted; reset on 2026-12-17")
	local, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T23:00:00-08:00")
	utc, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-18T07:00:00Z")
	if local.Reset.IsZero() || !local.Reset.Equal(utc.Reset) || local.ResetDay == utc.ResetDay {
		t.Fatal("fixture needs one instant with two reported calendar representations")
	}
	observed, now := local.Reset.Add(-48*time.Hour), local.Reset.Add(time.Hour)
	claims := []model.Event{quotaEvent(t, date, observed), quotaEvent(t, local, observed), quotaEvent(t, utc, observed)}
	for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		events := make([]model.Event, 0, len(order))
		for i, index := range order {
			row := claims[index]
			row.ID = string(rune('a' + i))
			events = append(events, row)
		}
		if h, held := CursorResetHolds(events, now).For(ch, name, now); !held || !h.Unresolved || !h.Reset.IsZero() {
			t.Fatalf("tie order %v lost the calendar authority conflict: %+v held=%v", order, h, held)
		}
	}
	if _, held := CursorResetHolds(claims[1:], now).For(ch, name, now); held {
		t.Fatal("when no calendar is asserted, two representations of the same instant may corroborate it")
	}
}

func TestCursorResetAmbiguousMonthlyConflictsWithSimultaneousExactBothOrders(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	exact, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00Z")
	observed := exact.Reset.Add(-time.Hour)
	ambiguous, ok := ObserveCursorReset(ch, name, "Your usage limits will reset when your monthly cycle ends on 04/05/2026.")
	if !ok || !ambiguous.Unresolved || ambiguous.Date != "" {
		t.Fatalf("supplied ambiguous monthly date must serialize as unresolved: %+v", ambiguous)
	}
	a, b := quotaEvent(t, exact, observed), quotaEvent(t, ambiguous, observed)
	for _, events := range [][]model.Event{{a, b}, {b, a}} {
		now := exact.Reset.Add(time.Hour)
		if h, held := CursorResetHolds(events, now).For(ch, name, now); !held || !h.Unresolved || !h.Reset.IsZero() {
			t.Fatalf("coincident exact timestamp overrode unresolved date: %+v %v", h, held)
		}
	}
}

func TestCursorResetRenewalNeedsDistinctWindowNotUTCDateChange(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	observed := time.Date(2026, 12, 15, 22, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	date, _ := ObserveCursorReset(ch, name, "Your usage limits will reset when your monthly cycle ends on 12/17/2026.")
	unknown, _ := ObserveCursorReset(ch, name, "Your usage limits will reset when your monthly cycle ends on 01/02/2027.")
	exact, _ := ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-19T18:00:00Z")
	remaining := .1
	s := Subscription{Provider: "cursor", Source: "web", CapturedAt: now, State: "known",
		Windows: []SubscriptionWindow{{Name: name, Remaining: &remaining, ResetAt: now.Add(5 * time.Hour)}}}
	if got := CursorResetRenewals(ch, s, []model.Event{quotaEvent(t, date, observed)}, now); len(got) != 0 {
		t.Fatal("the same late local-cycle reset crossed UTC midnight, not a new cycle")
	}
	now = time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	s.CapturedAt, s.Windows[0].ResetAt = now, exact.Reset
	priorExact := []model.Event{quotaEvent(t, exact, observed), quotaEvent(t, date, observed.Add(time.Hour))}
	if got := CursorResetRenewals(ch, s, priorExact, now); len(got) != 0 {
		t.Fatal("a newer incompatible date must not authorize release while old exact cycle could still be active")
	}
	s.Windows[0].ResetAt = now.AddDate(0, 1, 0)
	if got := CursorResetRenewals(ch, s, []model.Event{quotaEvent(t, unknown, observed)}, now); len(got) != 0 {
		t.Fatal("the prior cycle cannot be proved different when its calendar date was ambiguous")
	}
	now = exact.Reset.Add(time.Hour)
	s.CapturedAt = now
	if got := CursorResetRenewals(ch, s, priorExact, now); len(got) != 1 {
		t.Fatalf("trusted different rollover should release: %+v", got)
	}
}

func TestCursorResetCalendarTooOldAtExhaustionCannotAnchorRollover(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	h, _ := ObserveCursorReset(ch, name, "quota exhausted; reset on 2026-12-17")
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	remaining := .2
	s := Subscription{Provider: "cursor", Source: "web", CapturedAt: now, State: "known",
		Windows: []SubscriptionWindow{{Name: name, Remaining: &remaining, ResetAt: now.AddDate(0, 1, 0)}}}
	for _, observed := range []time.Time{
		time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), // definitively stale at exhaustion
		time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), // date may already have reset in unknown zone
	} {
		events := []model.Event{quotaEvent(t, h, observed)}
		if got := CursorResetRenewals(ch, s, events, now); len(got) != 0 {
			t.Fatal("a fresh snapshot did not establish a new rollover after the actual exhaustion")
		}
		if _, held := CursorResetHolds(events, now).For(ch, name, now); !held {
			t.Fatal("claimed calendar date must remain held by itself")
		}
	}
	old := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	if got := CursorResetRenewals(ch, s, []model.Event{quotaEvent(t, h, old)}, now); len(got) != 1 {
		t.Fatalf("coherent anchor preceding every possible local reset should allow distinct verified rollover: %+v", got)
	}
}

func TestCursorExactRefinementRetainsAnnouncedDate(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	before := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	date, _ := ObserveCursorReset(ch, "grok-4.7-high", "Your usage limits will reset when your monthly cycle ends on 12/17/2026.")
	exact, _ := ObserveCursorReset(ch, date.Model, "quota exhausted; reset at 2026-12-17T23:00:00-08:00")
	if exact.Reset.Format("2006-01-02") != "2026-12-18" || exact.ResetDay != "2026-12-17" {
		t.Fatalf("fixture must cross UTC midnight: %+v", exact)
	}
	if !exact.SameEpisode(date, before) {
		t.Fatal("exact reset of same window cannot create a second notice")
	}
	evidence := []model.Event{quotaEvent(t, date, before), quotaEvent(t, exact, before.Add(time.Hour)), quotaEvent(t, date, before.Add(2*time.Hour))}
	view := CursorResetHolds(evidence, before)
	if h, held := view.For(ch, date.Model, before); !held || !h.Reset.Equal(exact.Reset) {
		t.Fatalf("exact refinement not retained: %+v held=%t", h, held)
	}
	if _, held := view.For(ch, date.Model, exact.Reset); held {
		t.Fatal("trusted exact time should expire")
	}
}
