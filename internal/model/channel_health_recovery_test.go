package model

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func TestHealthRecoveryScopeAndCooldown(t *testing.T) {
	for step, hours := range []time.Duration{1, 2, 4, 6, 6} {
		if got := ModelDegradedCooldown(step); got != hours*time.Hour {
			t.Fatalf("step %d: %s", step, got)
		}
	}
	const a, b = "a,b[0]", "b],x"
	for _, diag := range []string{"quota blocked", RecordUnavailableModels([]string{a, b}, "error")} {
		names, updated := RemoveModelQuarantine(MarkModelQuarantine("", []string{a, b}, diag), a)
		if !slices.Equal(names, []string{b}) || !slices.Equal(QuarantinedModels(updated), names) {
			t.Fatal(updated)
		}
		names, updated = RemoveModelQuarantine(updated, b)
		if len(names) != 0 || len(UnavailableModels(updated)) != 0 || (diag == "quota blocked" && updated != diag) {
			t.Fatal(updated)
		}
	}
}

func TestHealthRecoveryProvenanceAndLease(t *testing.T) {
	now := time.Now().UTC()
	ch := Channel{ID: "c", Models: []string{"a"}, Health: HealthDegraded}
	strikes := []Event{{Type: "unavailable_strike", Entity: "channel:c", TS: now.Add(-time.Hour), Data: json.RawMessage(`{"model":"a"}`)}}
	event := func(d ModelHealthRecoveryEvent) Event {
		data, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return Event{Type: EventModelHealthRecovery, Entity: "channel:c", TS: now, Data: data}
	}
	for _, diag := range []string{"unavailable: model a: err", MarkModelQuarantine("", []string{"a"}, "quota")} {
		ch.LastError = diag
		if s := EvaluateChannelHealthRecovery(ch, nil, nil, nil, now)[0]; s.Status != HealthManualRecovery {
			t.Fatal(s)
		}
		s := EvaluateChannelHealthRecovery(ch, nil, strikes, nil, now)[0]
		if s.Status != HealthProbeEligible || !s.NextProbeAt.Equal(now) || !s.DegradedAt.Equal(strikes[0].TS) {
			t.Fatal(s)
		}
		if s := EvaluateChannelHealthRecovery(ch, []Event{event(ModelHealthRecoveryEvent{Action: "cleared"})}, strikes, nil, now)[0]; s.Status != HealthManualRecovery {
			t.Fatal(s)
		}
	}
	events := []Event{event(ModelHealthRecoveryEvent{Action: "probe_claimed", Model: "a", AttemptID: "p", ExpiresAt: now.Add(ModelDegradedProbeLeaseTTL)})}
	live := Attempt{PID: 1234, StartedAt: now}
	exit := 0
	for _, tc := range []struct {
		minutes int
		holder  Attempt
		active  bool
	}{
		{14, Attempt{}, true}, {15, Attempt{}, false}, {16, Attempt{}, false}, {16, Attempt{StartedAt: now}, false},
		{16, Attempt{PID: 1234, StartedAt: now, Exit: &exit}, false}, {16, Attempt{PID: 1234, StartedAt: now, EndedAt: now}, false},
		{25, live, true}, {65, live, false}, {66, live, false},
	} {
		open := map[string]Attempt{}
		if !tc.holder.StartedAt.IsZero() {
			open["p"] = tc.holder
		}
		view := EvaluateChannelHealthRecovery(ch, events, strikes, open, now.Add(time.Duration(tc.minutes)*time.Minute))
		if (view[0].Status == HealthProbing) != tc.active || HealthProbeEligibleSet(view)[Route{Channel: "c", Model: "a"}] == tc.active {
			t.Fatalf("%+v: %+v", tc, view)
		}
	}
	for _, diag := range []string{"", MarkManualDegraded("unavailable: model a"), "unavailable: model a"} {
		ch.LastError = diag
		if diag == "unavailable: model a" {
			ch.Health = HealthAuthFailed
		}
		if s := EvaluateChannelHealthRecovery(ch, events, strikes, nil, now)[0]; s.Status != HealthManualRecovery || !ch.HealthBlocksRoute("a", map[Route]bool{{Channel: "c", Model: "a"}: true}) {
			t.Fatal(s)
		}
	}
}
