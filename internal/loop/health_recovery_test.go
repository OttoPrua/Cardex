package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func seedHealthProbe(t *testing.T, db *store.Store, a model.Attempt) {
	t.Helper()
	ctx := context.Background()
	ch, err := db.GetChannel(ctx, a.Route.Channel)
	if err != nil {
		t.Fatal(err)
	}
	ch.Health = model.HealthDegraded
	ch.LastError = model.MarkModelQuarantine("", []string{a.Route.Model}, "unavailable: model "+a.Route.Model)
	if err := db.UpdateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := AppendHealthRecoveryTx(ctx, db, ch.ID, now.Add(-2*time.Hour), model.ModelHealthRecoveryEvent{Action: "degraded", Model: a.Route.Model, NextProbeAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := AppendHealthRecoveryTx(ctx, db, ch.ID, now, model.ModelHealthRecoveryEvent{Action: "probe_claimed", Model: a.Route.Model, AttemptID: a.ID, ExpiresAt: now.Add(15 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
}

func TestHealthRecoveryDispose(t *testing.T) {
	for _, tc := range []struct {
		kind    model.CardKind
		outcome model.Outcome
		action  string
	}{
		{model.KindDev, model.OutcomePassed, "recovered"},
		{model.KindDesign, model.OutcomePassed, "recovered"},
		{model.KindDev, model.OutcomeUnavailable, "degraded"},
		{model.KindDev, model.OutcomeTestsFailed, "probe_released"},
		{model.KindDev, model.OutcomeQuotaHit, "probe_released"},
		{model.KindDev, model.OutcomeAuthFailed, "cleared"},
	} {
		t.Run(string(tc.kind)+"-"+string(tc.outcome), func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			ch := f.channel("ch", "family")
			card := f.card(model.Card{ID: "task", Kind: tc.kind, Status: model.CardRunning, Channel: ch.ID})
			a := f.attempt(card, 0, "", ch.ID, "")
			seedHealthProbe(t, f.db, a)
			ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), a.ID), f.db)
			res := harvest.Result{Outcome: tc.outcome, ResultText: "## 结论\nready\n"}
			for range 2 {
				if err := Dispose(ctx, &card, res); err != nil {
					t.Fatal(err)
				}
			}
			events, err := f.db.ListEntityEvents(ctx, "channel:"+ch.ID, model.EventModelHealthRecovery)
			if err != nil || len(events) != 3 {
				t.Fatalf("events=%+v err=%v", events, err)
			}
			var d model.ModelHealthRecoveryEvent
			if err := json.Unmarshal(events[2].Data, &d); err != nil || d.Action != tc.action {
				t.Fatalf("%+v %v", d, err)
			}
			current, err := f.db.GetChannel(ctx, ch.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.action {
			case "recovered":
				if current.Health != model.HealthOK || current.LastError != "" {
					t.Fatal(current)
				}
			case "cleared":
				if current.Health != model.HealthAuthFailed {
					t.Fatal(current)
				}
			case "degraded":
				if current.Health != model.HealthDegraded || d.BackoffStep != 1 || d.NextProbeAt.Sub(events[2].TS) != 2*time.Hour || card.ReworkCount != 0 {
					t.Fatalf("%+v %+v %+v", current, d, card)
				}
			case "probe_released":
				if current.Health != model.HealthDegraded || d.BackoffStep != 0 || d.NextProbeAt.Sub(events[2].TS) != 5*time.Minute {
					t.Fatalf("%+v %+v", current, d)
				}
			}
		})
	}
}

func TestHealthRecoverySingleShot(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop string
		code int
		want model.CardStatus
	}{
		{"running", "", 0, model.CardRunning},
		{"missing-witness", "", 0, model.CardFailed},
		{"deadline", "deadline", -1, model.CardFailed},
		{"canceled", "canceled", -1, model.CardCanceled},
		{"nonzero", "", 23, model.CardFailed},
		{"catch-up", "", 0, model.CardFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			card, a := prepareDispositionShot(t, f)
			seedHealthProbe(t, f.db, a)
			ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), a.ID), f.db)
			if tc.want != model.CardRunning {
				a.EndedAt = time.Now().UTC()
				if err := f.db.FinishSingleShotHost(ctx, &a, model.SingleShotExit{
					Started: true, GroupGone: true, Elapsed: time.Millisecond, Exit: &tc.code, Stop: tc.stop,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "catch-up" {
				// Simulate a legacy pending pass in the snapshot. Current storage
				// refuses to write an unverified pass to a single-shot attempt.
				err := f.db.WithWriteTx(ctx, func(tx context.Context) error {
					s, err := loadSnap(tx, f.db, f.obj.ID)
					if err != nil {
						return err
					}
					a.Outcome = model.OutcomePassed
					putAttempt(s, a)
					st := step{ctx: tx, db: f.db, snap: s, now: time.Now().UTC()}
					return st.disposeAll()
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				for range 2 {
					if err := Dispose(WithAtomicAttempt(ctx, &a), &card, harvest.Result{Outcome: model.OutcomePassed}); err != nil {
						t.Fatal(err)
					}
				}
			}
			ch, err := f.db.GetChannel(ctx, a.Route.Channel)
			if err != nil || ch.Health != model.HealthDegraded || !ch.HealthBlocksModel(a.Route.Model) {
				t.Fatalf("single-shot pass cleared quarantine: health=%s err=%v", ch.Health, err)
			}
			if got := f.mustCard(card.ID).Status; got != tc.want {
				t.Fatalf("card=%s want %s", got, tc.want)
			}
			saved := mustAttempt(t, f.db, a.ID)
			events, err := f.db.ListEntityEvents(ctx, "channel:"+ch.ID, model.EventModelHealthRecovery)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == model.CardRunning {
				if saved.Outcome != "" || len(events) != 2 {
					t.Fatalf("live attempt settled: outcome=%s events=%d", saved.Outcome, len(events))
				}
				return
			}
			if saved.Outcome != model.OutcomeNoOutput || len(events) != 3 {
				t.Fatalf("outcome=%s events=%d", saved.Outcome, len(events))
			}
			var d model.ModelHealthRecoveryEvent
			if err := json.Unmarshal(events[2].Data, &d); err != nil || d.Action != "probe_released" ||
				d.AttemptID != a.ID || d.Outcome != string(saved.Outcome) || d.BackoffStep != 0 || d.NextProbeAt.Sub(events[2].TS) != 5*time.Minute {
				t.Fatalf("release=%+v err=%v", d, err)
			}
		})
	}
}

func TestHealthRecoverySingleShotVerified(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX acceptance fixture")
	}
	f := newFx(t, model.ModeManual)
	repo, _, head := holdRepo(t)
	dir := t.TempDir()
	holdGit(t, repo, "clone", "--quiet", repo, dir)
	card, a := prepareDispositionShotAt(t, f, dir, head)
	seedHealthProbe(t, f.db, a)
	ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), a.ID), f.db)
	zero := 0
	exit := model.SingleShotExit{Started: true, GroupGone: true, Elapsed: time.Millisecond, Exit: &zero}
	a.EndedAt = time.Now().UTC()
	if err := f.db.FinishSingleShotHost(ctx, &a, exit); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".cardex-result.md"), []byte("## 结论\nverified\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := harvest.Harvest(ctx, harvest.Input{
		Home: f.home, Attempt: a, Card: card, SingleShot: true,
		SingleShotVerifierRepo: repo, SingleShotDuration: 15 * time.Minute, SingleShotExit: exit,
	})
	if err != nil || !res.VerifiesSingleShotPass(a, card) {
		t.Fatalf("harvest=%+v err=%v", res, err)
	}
	if err := Dispose(ctx, &card, res); err != nil {
		t.Fatal(err)
	}
	ch, err := f.db.GetChannel(ctx, a.Route.Channel)
	if err != nil || ch.Health != model.HealthOK || card.Status != model.CardDone || mustAttempt(t, f.db, a.ID).Outcome != model.OutcomePassed {
		t.Fatalf("health=%s card=%s err=%v", ch.Health, card.Status, err)
	}
}

func seedRankingProbe(t *testing.T) (string, *store.Store, model.Attempt) {
	t.Helper()
	home, db := rankingHome(t)
	seedRanking(t, db, "old-model")
	a := mustAttempt(t, db, "a-rank")
	if err := db.CreateChannel(context.Background(), &model.Channel{ID: a.Route.Channel, Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{a.Route.Model}}); err != nil {
		t.Fatal(err)
	}
	seedHealthProbe(t, db, a)
	return home, db, a
}

func TestHealthRecoveryRanking(t *testing.T) {
	home, db, a := seedRankingProbe(t)
	disposeRankingText(t, home, db, a.ID, model.OutcomePassed, model.ErrorPassed, "acceptance=ok", `{"entries":[{"model":"new","family":"f","tiers":["T2"],"capabilities":["web"],"preference":1,"理由":"修正"}]}`)
	ch, err := db.GetChannel(context.Background(), a.Route.Channel)
	if err != nil || ch.Health != model.HealthOK || proposalCount(t) != 1 {
		t.Fatalf("%+v %v", ch, err)
	}
}

func TestHealthRecoveryRankingFailure(t *testing.T) {
	for _, tc := range []struct {
		evidence string
		class    model.ErrorClass
		want     model.Outcome
	}{
		{"acceptance=failed", model.ErrorPassed, model.OutcomeTestsFailed},
		{"acceptance=ok", model.ErrorQuotaHit, model.OutcomeQuotaHit},
		{"acceptance=ok", model.ErrorTimeout, model.OutcomeTimeout},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			home, db, a := seedRankingProbe(t)
			disposeRankingText(t, home, db, a.ID, model.OutcomePassed, tc.class, tc.evidence, "")
			ch, err := db.GetChannel(t.Context(), a.Route.Channel)
			if err != nil || ch.Health != model.HealthDegraded {
				t.Fatalf("failed ranking unblocked model: %+v %v", ch, err)
			}
			events, err := db.ListEntityEvents(t.Context(), "channel:"+ch.ID, model.EventModelHealthRecovery)
			if err != nil || len(events) != 3 {
				t.Fatalf("events=%+v err=%v", events, err)
			}
			var d model.ModelHealthRecoveryEvent
			if err := json.Unmarshal(events[2].Data, &d); err != nil || d.Action != "probe_released" ||
				d.Outcome != string(tc.want) || d.NextProbeAt.Sub(events[2].TS) != 5*time.Minute || d.BackoffStep != 0 {
				t.Fatalf("release=%+v err=%v", d, err)
			}
		})
	}
}

func TestHealthRecoveryHeldAttemptDoesNotSettle(t *testing.T) {
	home, db, a := seedRankingProbe(t)
	ctx := t.Context()
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + a.ID, Type: model.EventStrictBudgetStopped, TS: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	disposeRankingText(t, home, db, a.ID, model.OutcomePassed, model.ErrorPassed, "acceptance=ok", "")
	events, err := db.ListEntityEvents(ctx, "channel:"+a.Route.Channel, model.EventModelHealthRecovery)
	if err != nil || len(events) != 2 {
		t.Fatalf("held attempt settled a probe: events=%+v err=%v", events, err)
	}
}

func TestHealthRecoveryAuthAndMultiModel(t *testing.T) {
	for _, order := range []string{"auth", "recover-first", "degrade-first"} {
		t.Run(order, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			ch := f.channel("ch", "family", "fake", "b")
			if order == "auth" {
				ch.Health, ch.LastError = model.HealthAuthFailed, "sign in"
				if err := f.db.UpdateChannel(f.ctx, &ch); err != nil {
					t.Fatal(err)
				}
			}
			recoverA := func() {
				c := f.card(model.Card{ID: "a", Channel: ch.ID})
				a := f.attempt(c, 0, model.OutcomePassed, ch.ID, "")
				seedHealthProbe(t, f.db, a)
			}
			if order != "auth" {
				recoverA()
			}
			for i := range 2 {
				c := f.card(model.Card{ID: "b" + itoa(i), Channel: ch.ID, Model: "b"})
				f.attemptModel(c, 0, ch.ID, "b", "unknown")
				if order == "degrade-first" {
					ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), c.ID+"-0"), f.db)
					if err := Dispose(ctx, &c, harvest.Result{Outcome: model.OutcomeUnavailable}); err != nil {
						t.Fatal(err)
					}
				} else {
					f.step()
				}
				current, err := f.db.GetChannel(f.ctx, ch.ID)
				if err != nil {
					t.Fatal(err)
				}
				if order == "auth" && (current.Health != ch.Health || current.LastError != ch.LastError) {
					t.Fatal(current)
				}
			}
			if order == "auth" {
				return
			}
			if order == "degrade-first" {
				f.step()
			}
			current, err := f.db.GetChannel(f.ctx, ch.ID)
			if err != nil || current.Health != model.HealthDegraded || !slices.Equal(model.QuarantinedModels(current.LastError), []string{"b"}) {
				t.Fatalf("%+v %v", current, err)
			}
			// The second model was degraded by real strikes. Check its initial
			// cooldown and then complete the remaining probe via batch catchup.
			events, err := f.db.ListEntityEvents(f.ctx, "channel:"+ch.ID, model.EventModelHealthRecovery)
			if err != nil {
				t.Fatal(err)
			}
			state := model.EvaluateChannelHealthRecovery(current, events, nil, nil, time.Now()).ForModel("b")
			if state.BackoffStep != 0 || state.NextProbeAt.Sub(state.DegradedAt) != time.Hour || state.Status != model.HealthCooldown {
				t.Fatal(state)
			}
			c := f.card(model.Card{ID: "last", Channel: ch.ID, Model: "b"})
			a := model.Attempt{ID: "last-probe", Card: c.ID, Route: model.Route{Channel: ch.ID, Model: "b"}, Outcome: model.OutcomePassed, EndedAt: state.NextProbeAt.Add(time.Minute)}
			if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
				t.Fatal(err)
			}
			if err := AppendHealthRecoveryTx(f.ctx, f.db, ch.ID, state.NextProbeAt, model.ModelHealthRecoveryEvent{Action: "probe_claimed", Model: "b", AttemptID: a.ID, ExpiresAt: state.NextProbeAt.Add(15 * time.Minute)}); err != nil {
				t.Fatal(err)
			}
			f.stepAt(a.EndedAt)
			current, err = f.db.GetChannel(f.ctx, ch.ID)
			if err != nil || current.Health != model.HealthOK || len(model.UnavailableModels(current.LastError)) != 0 {
				t.Fatalf("last probe %+v %v", current, err)
			}
		})
	}
}

func TestHealthRecoveryLateAfterClear(t *testing.T) {
	for _, outcome := range []model.Outcome{model.OutcomePassed, model.OutcomeUnavailable, model.OutcomeTestsFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			ch := f.channel("ch", "family")
			card := f.card(model.Card{ID: "old", Channel: ch.ID})
			a := f.attempt(card, 0, "", ch.ID, "")
			seedHealthProbe(t, f.db, a)
			if err := f.db.UpdateChannel(f.ctx, &ch); err != nil {
				t.Fatal(err)
			}
			if err := AppendHealthRecoveryTx(f.ctx, f.db, ch.ID, time.Now(), model.ModelHealthRecoveryEvent{Action: "cleared"}); err != nil {
				t.Fatal(err)
			}
			ch.Health, ch.LastError = model.HealthDegraded, model.MarkModelQuarantine("", []string{"fake"}, "new")
			if err := f.db.UpdateChannel(f.ctx, &ch); err != nil {
				t.Fatal(err)
			}
			if err := AppendHealthRecoveryTx(f.ctx, f.db, ch.ID, time.Now(), model.ModelHealthRecoveryEvent{Action: "degraded", Model: "fake", NextProbeAt: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), a.ID), f.db)
			if err := Dispose(ctx, &card, harvest.Result{Outcome: outcome}); err != nil {
				t.Fatal(err)
			}
			current, err := f.db.GetChannel(f.ctx, ch.ID)
			if err != nil || current.LastError != ch.LastError || current.Health != ch.Health {
				t.Fatalf("%+v %v", current, err)
			}
			ev, err := f.db.ListEntityEvents(ctx, "channel:"+ch.ID, model.EventModelHealthRecovery)
			if err != nil || len(ev) != 4 {
				t.Fatalf("events=%v err=%v", ev, err)
			}
		})
	}
}
