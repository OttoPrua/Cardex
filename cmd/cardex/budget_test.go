package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestStrictBudgetCLIOptIn(t *testing.T) {
	home := t.TempDir()
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	mustHome(t, home, "project", "add", "--id", "p", "--repo", home)
	for _, flags := range [][]string{
		{"--strict-attempt-tokens", "6"},
		{"--strict-attempt-tokens", "0", "--strict-objective-tokens", "20"},
		{"--strict-attempt-tokens", "garbage", "--strict-objective-tokens", "20"},
	} {
		args := append([]string{"--home", home, "objective", "add", "--id", "invalid", "--project", "p", "--title", "Fixture", "--mode", "manual"}, flags...)
		if code, out, errText := runMain(t, args...); code == 0 {
			t.Fatalf("accepted invalid strict flags %v: %s %s", flags, out, errText)
		}
	}
	mustHome(t, home, "objective", "add", "--id", "fixture", "--project", "p", "--title", "Fixture", "--mode", "manual",
		"--strict-attempt-tokens", "6", "--strict-objective-tokens", "20")
	raw := mustHome(t, home, "--json", "objective", "budget", "fixture")
	var report store.StrictBudgetReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil || report.Policy == nil ||
		report.Policy.AttemptTokens != 6 || report.Policy.ObjectiveTokens != 20 || report.Remaining != 20 || report.Spent != 0 {
		t.Fatalf("budget %s, parse %v", raw, err)
	}
	mustHome(t, home, "card", "add", "--id", "fixture-card", "--objective", "fixture", "--title", "Fixture card", "--body", "Synthetic")
	raw = mustHome(t, home, "--json", "card", "usage", "fixture-card")
	if !strings.Contains(raw, `"attempts": []`) {
		t.Fatalf("usage %s", raw)
	}
}

func TestStrictBudgetApprovedRetryStillUsesNonCacheBalance(t *testing.T) {
	for _, mode := range []model.ObjectiveMode{model.ModeManual, model.ModeAuto} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			db := openBriefDB(t, home)
			t.Cleanup(func() { _ = db.Close() })
			o := model.Objective{ID: "fixture", Project: "p", Status: model.ObjectiveActive, Mode: mode, FreezeMode: model.FreezeSafe}
			if err := db.CreateObjective(ctx, &o); err != nil {
				t.Fatal(err)
			}
			if err := db.ConfigureStrictAttemptBudget(ctx, o.ID, model.StrictAttemptBudget{AttemptTokens: 6, ObjectiveTokens: 6}); err != nil {
				t.Fatal(err)
			}
			ch := model.Channel{ID: "fake-fixture", Runner: model.RunnerFake, Health: model.HealthOK}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			rt := model.Route{Channel: ch.ID, Model: "fixture-model"}
			c := model.Card{ID: "fixture-card", Objective: o.ID, Kind: model.KindDev, Status: model.CardReady, Channel: ch.ID, Model: rt.Model}
			if err := db.CreateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			a := model.Attempt{ID: "fixture-attempt", Card: c.ID, Route: rt, StartedAt: time.Now().UTC()}
			if err := db.WithWriteTx(ctx, func(tx context.Context) error {
				if err := db.ReserveStrictBudget(tx, c, a); err != nil {
					return err
				}
				if err := db.CreateAttempt(tx, &a); err != nil {
					return err
				}
				if err := db.ClaimStrictBudgetPreparation(tx, a); err != nil {
					return err
				}
				used := int64(6)
				if err := db.SettleStrictBudget(tx, a, &used); err != nil {
					return err
				}
				a.Outcome = model.OutcomeNoOutput
				a.EndedAt = time.Now().UTC()
				return db.UpdateAttempt(tx, &a)
			}); err != nil {
				t.Fatal(err)
			}
			q := model.Question{ID: "fixture-question", Objective: o.ID, Scope: c.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "no output after switching channel", Options: []string{"approve", "reject"}}
			if err := db.CreateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
			c.Status, c.WaitQuestionID = model.CardNeedsInput, q.ID
			if err := db.UpdateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(model.CardRetryOffer{Card: c.ID, Attempt: a.ID, Reason: model.CardRetryNoOutput})
			if err := db.AppendEvent(ctx, &model.Event{Entity: "question:" + q.ID, Type: model.EventCardRetryOffered, Data: raw}); err != nil {
				t.Fatal(err)
			}
			if code, _, errText := runMain(t, "--home", home, "question", "answer", q.ID, "approve", "--retry"); code == 0 || !strings.Contains(errText, "no available balance") {
				t.Fatalf("retry %d: %s", code, errText)
			}
			saved, err := db.GetQuestion(ctx, q.ID)
			if err != nil || saved.Answer != "" {
				t.Fatalf("budget refusal consumed approval: %+v %v", saved, err)
			}
		})
	}
}
