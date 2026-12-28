package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestVerifyCX33AllSkipped(t *testing.T) {
	home := t.TempDir()
	card := model.Card{ID: "dev", Kind: model.KindDev, Acceptance: []string{"go test -json ."}}
	a := model.Attempt{ID: "attempt-1", Card: card.ID, EndedAt: time.Now(), Outcome: model.OutcomePassed}
	zero, one := 0, 1
	sum := harvest.Summary{AttemptID: a.ID, Match: true, Acceptance: []harvest.AcceptanceResult{{
		Command: card.Acceptance[0], Exit: 0, Passed: &zero, Failed: &zero, Skipped: &one,
	}}}
	path := harvest.SummaryPath(home, a)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if got := verifyAttempt(home, card, a); got.Result != "failed" || got.AcceptanceFailed != 1 {
		t.Fatalf("verification %+v", got)
	}
	if got := oneLineHarvestSummary(sum); got != "match acceptance=0/1" {
		t.Fatalf("objective brief %q", got)
	}
}
