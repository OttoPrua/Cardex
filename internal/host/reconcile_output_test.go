package host_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestReconcileLostHostReadsOutputLog(t *testing.T) {
	t.Run("usage_present", func(t *testing.T) {
		home, id := seedLostHost(t, model.RunnerKimi, []byte(`{"role":"assistant","content":"ok"}`+"\n"+
			`{"type":"usage.record","usage":{"inputOther":10,"output":4,"inputCacheRead":2,"inputCacheCreation":1}}`+"\n"))
		if err := host.Reconcile(context.Background(), home); err != nil {
			t.Fatal(err)
		}
		got, events := loadAttempt(t, home, id)
		if host.LiveHost(got) || got.EndedAt.IsZero() {
			t.Fatalf("lost host still live: %+v", got)
		}
		if got.Usage.Tokens != 17 || got.Usage.Source != "kimi" || got.Usage.Confidence != 1 {
			t.Fatalf("recovered usage %+v", got.Usage)
		}
		receipt := lostHostReceipt(t, events)
		if receipt.Total == nil || *receipt.Total != 17 || receipt.Coverage == runner.UsageCoverageUnknown {
			t.Fatalf("recovered receipt %+v", receipt)
		}
	})
	t.Run("diagnostic_only", func(t *testing.T) {
		home, id := seedLostHost(t, model.RunnerKimi, []byte("kimi: connection reset by peer\npartial assistant text\n"))
		if err := host.Reconcile(context.Background(), home); err != nil {
			t.Fatal(err)
		}
		got, events := loadAttempt(t, home, id)
		if got.Usage.Source != "" || got.Usage.Confidence != 0 {
			t.Fatalf("diagnostic output must leave usage unknown: %+v", got.Usage)
		}
		if got.ErrorExcerpt != "kimi: connection reset by peer" {
			t.Fatalf("excerpt %q", got.ErrorExcerpt)
		}
		receipt := lostHostReceipt(t, events)
		if receipt.Total != nil || receipt.Coverage != runner.UsageCoverageUnknown {
			t.Fatalf("diagnostic receipt must stay unknown: %+v", receipt)
		}
	})
	t.Run("missing_output_log", func(t *testing.T) {
		home, id := seedLostHost(t, model.RunnerKimi, nil)
		if err := host.Reconcile(context.Background(), home); err != nil {
			t.Fatal(err)
		}
		got, events := loadAttempt(t, home, id)
		if got.ErrorExcerpt != "host process exited before recording a result" {
			t.Fatalf("excerpt %q", got.ErrorExcerpt)
		}
		if got.Usage.Source != "" || got.Usage.Tokens != 0 {
			t.Fatalf("missing log usage %+v", got.Usage)
		}
		receipt := lostHostReceipt(t, events)
		if receipt.Total != nil || receipt.Coverage != runner.UsageCoverageUnknown {
			t.Fatalf("missing log receipt %+v", receipt)
		}
	})
	t.Run("utf8_diagnostic_excerpt", func(t *testing.T) {
		line := "诊断:" + string([]rune{'中'})
		for len(line) <= 400 {
			line += "中"
		}
		home, id := seedLostHost(t, model.RunnerFake, []byte(line+"\n"))
		if err := host.Reconcile(context.Background(), home); err != nil {
			t.Fatal(err)
		}
		got, _ := loadAttempt(t, home, id)
		if !utf8.ValidString(got.ErrorExcerpt) {
			t.Fatalf("excerpt produced invalid UTF-8: %q", got.ErrorExcerpt)
		}
		if len(got.ErrorExcerpt) > 400 {
			t.Fatalf("excerpt len %d", len(got.ErrorExcerpt))
		}
	})
}

func seedLostHost(t *testing.T, rn model.RunnerName, output []byte) (home, id string) {
	t.Helper()
	home = t.TempDir()
	id = "dead"
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ch := model.Channel{
		ID: "ch1", Runner: rn, Health: model.HealthOK, Tier: model.TierT2,
		Family: "kimi", Models: []string{"channel-model"},
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c1", Kind: model.KindDev, Status: model.CardRunning, Title: "t", Objective: "o", Node: "n"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "attempts", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if output != nil {
		if err := os.WriteFile(filepath.Join(dir, "output.log"), output, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deadPID := 0
	for pid := 1_000_000; pid < 1_000_400; pid++ {
		if host.SignalProcess(pid, 0) == syscall.ESRCH {
			deadPID = pid
			break
		}
	}
	if deadPID == 0 {
		t.Fatal("no dead pid")
	}
	attempt := model.Attempt{
		ID: id, Card: card.ID, Route: model.Route{Channel: "ch1", Model: "channel-model"},
		PID: deadPID, Worktree: filepath.Join(home, "work"), StartedAt: time.Now().UTC().Add(-time.Minute),
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return home, id
}

func lostHostReceipt(t *testing.T, events []model.Event) runner.UsageReceipt {
	t.Helper()
	for _, ev := range events {
		if ev.Type != "host_lost" {
			continue
		}
		var payload struct {
			Receipt runner.UsageReceipt `json:"usage_receipt"`
		}
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Receipt
	}
	t.Fatal("missing host_lost")
	return runner.UsageReceipt{}
}
