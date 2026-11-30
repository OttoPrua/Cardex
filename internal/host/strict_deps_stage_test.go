package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestStrictHostRechecksAfterClaimWithoutTouchingAnotherHost(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	up := model.Card{ID: "up", Kind: model.KindDev, Status: model.CardDone}
	seedStrictHostObjective(t, db)
	card := model.Card{ID: "down", Objective: "strict-objective", Kind: model.KindDev, Status: model.CardRunning, StrictDeps: true, Deps: []string{up.ID}}
	for _, c := range []*model.Card{&up, &card} {
		if err := db.CreateCard(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	a := model.Attempt{ID: "a", Card: card.ID, StartedAt: time.Now().Add(-24 * time.Hour).UTC()}
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	claimFloor := time.Now().UTC()
	if allowed, err := strictLaunchGate(ctx, db, &a, strictClaim); err != nil || !allowed || a.PID != os.Getpid() ||
		a.StartedAt.Before(claimFloor) || a.StartedAt.After(time.Now().UTC()) {
		t.Fatalf("first claim allowed %t pid %d started %s err %v", allowed, a.PID, a.StartedAt, err)
	}
	up.Status = model.CardWaiting
	if err := db.UpdateCard(ctx, &up); err != nil {
		t.Fatal(err)
	}
	if allowed, err := strictLaunchGate(ctx, db, &a, strictProbe); err == nil || allowed {
		t.Fatalf("duplicate launch handled existing owner: allowed %t err %v", allowed, err)
	}
	owned, err := db.GetAttempt(ctx, a.ID)
	if err != nil || owned.PID != os.Getpid() || !owned.StartedAt.Equal(a.StartedAt) {
		t.Fatalf("duplicate changed owned attempt: %+v err %v", owned, err)
	}
	if allowed, err := strictLaunchGate(ctx, db, &a, strictExec); err != nil || allowed {
		t.Fatalf("current recheck did not defer: allowed %t err %v", allowed, err)
	}
	got, err := db.GetAttempt(ctx, a.ID)
	if err != nil || got.PID != 0 || !got.StartedAt.IsZero() || got.Exit != nil || !got.EndedAt.IsZero() {
		t.Fatalf("deferred attempt %+v err %v", got, err)
	}

	up.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &up); err != nil {
		t.Fatal(err)
	}
	resumeFloor := time.Now().UTC()
	if allowed, err := strictLaunchGate(ctx, db, &got, strictClaim); err != nil || !allowed ||
		got.PID != os.Getpid() || got.StartedAt.Before(resumeFloor) || got.StartedAt.After(time.Now().UTC()) {
		t.Fatalf("second claim allowed %t attempt %+v err %v", allowed, got, err)
	}
}

func TestStrictDirectHostDoesNotRewindNewerAttempt(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seedStrictHostObjective(t, db)
	card := model.Card{ID: "strict", Objective: "strict-objective", Kind: model.KindDev, Status: model.CardRunning, StrictDeps: true}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	old := model.Attempt{ID: "old", Card: card.ID, Index: 0}
	newer := model.Attempt{ID: "newer", Card: card.ID, Index: 1, Outcome: model.OutcomePassed, EndedAt: time.Now().UTC()}
	for _, attempt := range []*model.Attempt{&old, &newer} {
		if err := db.CreateAttempt(ctx, attempt); err != nil {
			t.Fatal(err)
		}
	}
	if allowed, err := strictLaunchGate(ctx, db, &old, strictClaim); err != nil || allowed {
		t.Fatalf("obsolete direct host allowed %t err %v", allowed, err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardRunning {
		t.Fatalf("obsolete host changed newer attempt's card %+v err %v", got, err)
	}
	prepared, err := db.GetAttempt(ctx, old.ID)
	if err != nil || prepared.PID != 0 || prepared.Outcome != "" {
		t.Fatalf("obsolete preparation claimed %+v err %v", prepared, err)
	}
	receipt, err := db.GetAttempt(ctx, newer.ID)
	if err != nil || receipt.Outcome != model.OutcomePassed {
		t.Fatalf("newer receipt changed %+v err %v", receipt, err)
	}
}

func seedStrictHostObjective(t *testing.T, db *store.Store) {
	t.Helper()
	if err := db.CreateObjective(t.Context(), &model.Objective{ID: "strict-objective", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
}

func TestStrictHostDefersObjectivePausedAfterClaim(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seedStrictHostObjective(t, db)
	card := model.Card{ID: "strict", Objective: "strict-objective", Status: model.CardRunning, Kind: model.KindDev, StrictDeps: true}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: "prepared", Card: card.ID}
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	ok, err := strictLaunchGate(ctx, db, &a, strictClaim)
	if err != nil || !ok {
		t.Fatalf("initial claim %t %v", ok, err)
	}
	obj, err := db.GetObjective(ctx, card.Objective)
	if err != nil {
		t.Fatal(err)
	}
	obj.Status = model.ObjectivePaused
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	ok, err = strictLaunchGate(ctx, db, &a, strictExec)
	if err != nil || ok {
		t.Fatalf("paused objective reached final admission: %t %v", ok, err)
	}
	saved, err := db.GetAttempt(ctx, a.ID)
	if err != nil || saved.PID != 0 || !saved.StartedAt.IsZero() || saved.Exit != nil || saved.Outcome != "" {
		t.Fatalf("deferred preparation not reusable: %+v %v", saved, err)
	}
	current, err := db.GetObjective(ctx, obj.ID)
	if err != nil || current.Status != model.ObjectivePaused {
		t.Fatalf("host altered objective: %+v %v", current, err)
	}
	ok, err = strictLaunchGate(ctx, db, &saved, strictProbe)
	if err != nil || ok {
		t.Fatalf("paused direct host probe: %t %v", ok, err)
	}
	obj.Status = model.ObjectiveDoneCandidate
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	if ok, err := strictLaunchGate(ctx, db, &saved, strictClaim); err != nil || !ok {
		t.Fatalf("resume after objective reopened: %t %v", ok, err)
	}
}

func TestPreparedNativeBillingHoldBeforeExec(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(map[bool]string{true: "strict-dependency", false: "ordinary"}[strict], func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			seedStrictHostObjective(t, db)
			card := model.Card{ID: "billing-card", Objective: "strict-objective", Status: model.CardRunning, Kind: model.KindDev, StrictDeps: strict}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			ch := model.Channel{ID: "billing-route", Runner: model.RunnerGrok, Health: model.HealthOK}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			a := model.Attempt{ID: "billing-prepared", Card: card.ID, Route: model.Route{Channel: ch.ID}}
			if !strict {
				a.PID = os.Getpid()
			}
			if err := db.CreateAttempt(ctx, &a); err != nil {
				t.Fatal(err)
			}
			if strict {
				if ok, err := strictLaunchGate(ctx, db, &a, strictClaim); !ok || err != nil {
					t.Fatalf("claim %t %v", ok, err)
				}
			}
			ch.Health, ch.LastError = model.HealthDegraded, model.HardBillingHoldPrefix+"HTTP 402 Payment Required"
			if err := db.UpdateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			var ok bool
			if strict {
				ok, err = strictLaunchGate(ctx, db, &a, strictExec)
			} else {
				ok, err = admitOrdinaryBilling(ctx, db, &a)
			}
			if ok || err != nil {
				t.Fatalf("billing hold allowed admission %t %v", ok, err)
			}
			got, err := db.GetAttempt(ctx, a.ID)
			if err != nil || got.EndedAt.IsZero() || got.Exit != nil || !strings.Contains(got.ErrorExcerpt, "HTTP 402") {
				t.Fatalf("attempt %+v %v", got, err)
			}
			held, err := db.GetCard(ctx, card.ID)
			if err != nil || held.Status != model.CardNeedsInput {
				t.Fatalf("card %+v %v", held, err)
			}
		})
	}
}

func TestHostFinishRetainsHardBillingDiagnosticAndStatus(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := model.Card{ID: "billing", Kind: model.KindDev, Status: model.CardRunning}
	if err := db.CreateCard(ctx, &c); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "grok-billing", Runner: model.RunnerGrok, Health: model.HealthOK, SourceGroup: "fixture-account"}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: "billing-attempt", Card: c.ID, Route: model.Route{Channel: ch.ID}}
	late := model.Attempt{ID: "billing-late", Card: c.ID, Index: 1, Route: a.Route}
	if err := db.CreateAttempt(ctx, &late); err != nil {
		t.Fatal(err)
	}
	c.Status = model.CardCanceled
	if err := db.UpdateCard(ctx, &c); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	output := []byte("startup banner\n" + `{"type":"error","error":{"status":402,"message":"original account diagnostic"}}`)
	if err := finish(ctx, db, &a, c, ch, output, 1, runner.Grok{HeadlessInputKnown: true}, nil, nil, false, ""); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetAttempt(ctx, a.ID)
	if err != nil || got.ErrorClass != model.ErrorHardBilling || got.ErrorExcerpt != "HTTP 402 Payment Required: original account diagnostic" {
		t.Fatalf("lost original diagnostic: %+v %v", got, err)
	}
	held, err := db.GetChannel(ctx, ch.ID)
	if err != nil || !held.HardBillingHeld() || !strings.Contains(held.LastError, "original account diagnostic") {
		t.Fatalf("host did not persist hold independently of canceled card: %+v %v", held, err)
	}
	held.Health = model.HealthOK // explicit operator recovery keeps the diagnosis
	if err := db.UpdateChannel(ctx, &held); err != nil {
		t.Fatal(err)
	}
	// A distinct later authentication diagnostic must survive an old
	// in-flight billing terminal, even when no marker remains.
	held.Health, held.LastError = model.HealthAuthFailed, "new unrelated auth diagnostic"
	if err := db.UpdateChannel(ctx, &held); err != nil {
		t.Fatal(err)
	}
	if err := finish(ctx, db, &late, c, ch, []byte(`{"type":"error","error":{"status":402,"message":"late diagnostic"}}`), 1, runner.Grok{HeadlessInputKnown: true}, nil, nil, false, ""); err != nil {
		t.Fatal(err)
	}
	recovered, err := db.GetChannel(ctx, ch.ID)
	if err != nil || recovered.Health != held.Health || recovered.LastError != held.LastError {
		t.Fatalf("older host undid recovery: %+v %v", recovered, err)
	}

	// A truly later admission can establish a new episode after the old
	// ones are resolved. A later non-billing health transition cannot
	// permanently disable trustworthy billing classification.
	recovered.Health = model.HealthOK
	if err := db.UpdateChannel(ctx, &recovered); err != nil {
		t.Fatal(err)
	}
	fresh := model.Attempt{ID: "fresh-billing", Card: c.ID, Index: 2, Route: a.Route, StartedAt: time.Now().Add(time.Second).UTC()}
	if err := db.CreateAttempt(ctx, &fresh); err != nil {
		t.Fatal(err)
	}
	if err := finish(ctx, db, &fresh, c, recovered, output, 1, runner.Grok{HeadlessInputKnown: true}, nil, nil, false, ""); err != nil {
		t.Fatal(err)
	}
	again, err := db.GetChannel(ctx, ch.ID)
	if err != nil || !again.HardBillingHeld() {
		t.Fatalf("new admission could not hold a genuinely failing channel: %+v %v", again, err)
	}

	events, err := db.ListEvents(ctx, "attempt:"+a.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type != "host_finish" {
			continue
		}
		var terminal struct {
			Status int `json:"http_status"`
		}
		if err := json.Unmarshal(e.Data, &terminal); err != nil || terminal.Status != 402 {
			t.Fatalf("lost numeric billing status: %s %v", e.Data, err)
		}
		return
	}
	t.Fatal("host_finish missing")
}
