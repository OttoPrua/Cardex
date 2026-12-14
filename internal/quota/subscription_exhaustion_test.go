package quota

import (
	"os"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestGrokExhaustionIndependentWrites(t *testing.T) {
	home := t.TempDir()
	ch := model.Channel{ID: "grok", Runner: model.RunnerGrok}
	now := time.Now()
	m, err := SaveMappingConfirmation(home, ch, "grok", now)
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	done := make(chan error, 2)
	go func() {
		<-start
		done <- SaveGrokExhaustion(home, ch, now)
	}()
	go func() {
		<-start
		done <- SaveCollectedGrokExhaustion(home, ch, now.Add(time.Minute), m)
	}()
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{exhaustionPath(home, ch.ID), collectedExhaustionPath(home, ch.ID)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}

	recovery := SubscriptionSignal{State: SignalUsable, Provider: "grok", CapturedAt: now.Add(time.Second), Floor: ptr(0.5)}
	if active, recovered := GrokExhaustion(home, ch, recovery); !active || recovered {
		t.Fatalf("older positive balance cleared latest collector evidence: active=%v recovered=%v", active, recovered)
	}
	if err := RevokeMappingConfirmation(home, ch); err != nil {
		t.Fatal(err)
	}
	if active, recovered := GrokExhaustion(home, ch, SubscriptionSignal{}); !active || recovered {
		t.Fatalf("revoking the mapping cleared independent 402 evidence: active=%v recovered=%v", active, recovered)
	}
	if err := ClearGrokExhaustion(home, ch.ID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{exhaustionPath(home, ch.ID), collectedExhaustionPath(home, ch.ID)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("explicit clear left exhaustion record: %s: %v", path, err)
		}
	}
}
