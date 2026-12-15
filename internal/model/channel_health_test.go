package model

import "testing"

func TestUnavailableModel(t *testing.T) {
	cases := map[string]string{
		`unavailable: model gemini-4-carbon-high: error: invalid model selection`: "gemini-4-carbon-high",
		"unavailable: model grok-4.7": "grok-4.7",
		"auth failed":                 "",
		"":                            "",
	}
	for in, want := range cases {
		if got := UnavailableModel(in); got != want {
			t.Fatalf("UnavailableModel(%q)=%q want %q", in, got, want)
		}
	}
}

func TestHealthBlocksModel(t *testing.T) {
	agy := Channel{
		ID:        "agy",
		Models:    []string{"gemini-4-carbon-high", "gemini-4-neon-high", "gemini-pro-orchestrator-neon"},
		Health:    HealthDegraded,
		LastError: "unavailable: model gemini-4-carbon-high: error: invalid model selection",
	}
	if !agy.HealthBlocksModel("gemini-4-carbon-high") {
		t.Fatal("failed model should stay excluded")
	}
	if agy.HealthBlocksModel("gemini-4-neon-high") || agy.HealthBlocksModel("gemini-pro-orchestrator-neon") {
		t.Fatal("other models on a model-scoped degradation should stay eligible")
	}
	if agy.HealthBlocksModel("") {
		t.Fatal("channel with another usable model should not be blocked as a whole")
	}
	if got := agy.FirstUsableModel(); got != "gemini-4-neon-high" {
		t.Fatalf("first usable %q", got)
	}

	manual := agy
	manual.LastError = ""
	if !manual.HealthBlocksModel("gemini-4-neon-high") || !manual.HealthBlocksModel("") {
		t.Fatal("manual degraded without a named model should exclude the whole channel")
	}

	auth := agy
	auth.Health = HealthAuthFailed
	if !auth.HealthBlocksModel("gemini-4-neon-high") {
		t.Fatal("auth_failed should exclude every model")
	}

	ok := agy
	ok.Health = HealthOK
	if ok.HealthBlocksModel("gemini-4-carbon-high") {
		t.Fatal("ok channel should not exclude a model because of an old last error")
	}
}

func TestUnavailableModelsKeepsEveryNamedModel(t *testing.T) {
	got := UnavailableModels("unavailable: model gemini-4-carbon-high, gemini-4-neon-high: later failure")
	if len(got) != 2 || got[0] != "gemini-4-carbon-high" || got[1] != "gemini-4-neon-high" {
		t.Fatalf("models %v", got)
	}
	ch := Channel{
		ID:        "agy",
		Models:    []string{"gemini-4-carbon-high", "gemini-4-neon-high", "gemini-pro-orchestrator-neon"},
		Health:    HealthDegraded,
		LastError: RecordUnavailableModels([]string{"gemini-4-carbon-high", "gemini-4-neon-high"}, "later failure"),
	}
	if !ch.HealthBlocksModel("gemini-4-carbon-high") || !ch.HealthBlocksModel("gemini-4-neon-high") {
		t.Fatalf("named models should stay excluded: %s", ch.LastError)
	}
	if ch.HealthBlocksModel("gemini-pro-orchestrator-neon") {
		t.Fatal("unnamed healthy model should stay eligible")
	}
}

func TestHealthScopeSurvivesDiagnosticOverwrite(t *testing.T) {
	quarantined := MarkModelQuarantine("", []string{"gemini-4-carbon-high"}, "unavailable: model gemini-4-carbon-high: invalid")
	afterQuota := PreserveHealthScope(quarantined, "quota blocked until 2026-12-15T12:00:00Z")
	ch := Channel{
		ID:        "agy",
		Models:    []string{"gemini-4-carbon-high", "gemini-4-neon-high"},
		Health:    HealthDegraded,
		LastError: afterQuota,
	}
	if !ch.HealthBlocksModel("gemini-4-carbon-high") {
		t.Fatalf("quota overwrite dropped the quarantined model: %s", ch.LastError)
	}
	if ch.HealthBlocksModel("gemini-4-neon-high") {
		t.Fatalf("quota overwrite blocked a healthy sibling: %s", ch.LastError)
	}

	manual := Channel{
		ID:        "agy",
		Models:    []string{"gemini-4-carbon-high", "gemini-4-neon-high"},
		Health:    HealthDegraded,
		LastError: MarkManualDegraded("unavailable: model gemini-4-carbon-high: invalid"),
	}
	if !manual.HealthBlocksModel("gemini-4-neon-high") || !manual.HealthBlocksModel("gemini-4-carbon-high") {
		t.Fatalf("manual degradation should exclude every model: %s", manual.LastError)
	}
	cleared := ClearHealthScope(manual.LastError)
	if cleared != "unavailable: model gemini-4-carbon-high: invalid" {
		t.Fatalf("clear scope kept %q", cleared)
	}
}

func TestBracketedModelIDStaysQuarantined(t *testing.T) {
	bracketed := "claude-fable-5-1-reversed[1m]"
	comma := "model,with,commas"
	stored := MarkModelQuarantine("", []string{bracketed, comma}, "unavailable: model "+bracketed+": unknown model")
	stored = PreserveHealthScope(stored, "quota blocked until 2026-12-15T12:00:00Z")
	ch := Channel{
		ID:        "claude",
		Models:    []string{bracketed, comma, "healthy"},
		Health:    HealthDegraded,
		LastError: stored,
	}
	if !ch.HealthBlocksModel(bracketed) || !ch.HealthBlocksModel(comma) {
		t.Fatalf("encoded quarantine lost a model id: %s", ch.LastError)
	}
	if ch.HealthBlocksModel("healthy") {
		t.Fatalf("healthy sibling blocked: %s", ch.LastError)
	}

	legacy := Channel{
		ID:        "agy",
		Models:    []string{"gemini-4-carbon-high", "gemini-4-neon-high"},
		Health:    HealthDegraded,
		LastError: "[health-scope:models=gemini-4-carbon-high] unavailable: model gemini-4-carbon-high",
	}
	if !legacy.HealthBlocksModel("gemini-4-carbon-high") || legacy.HealthBlocksModel("gemini-4-neon-high") {
		t.Fatalf("legacy comma scope changed: %s", legacy.LastError)
	}
}
