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
