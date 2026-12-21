package model

import "testing"

func TestMatchModelPattern(t *testing.T) {
	if !MatchModelPattern("alpha-one", "alpha-one") || MatchModelPattern("alpha-one", "alpha-two") {
		t.Fatal("exact match")
	}
	if !MatchModelPattern("alpha-*", "alpha-one") || MatchModelPattern("alpha-*", "beta-one") {
		t.Fatal("glob match")
	}
	if ValidModelPattern("[") || MatchModelPattern("[", "x") {
		t.Fatal("invalid glob must not match")
	}
	if !MatchAnyModelPattern([]string{"keep", "alpha-*"}, "alpha-z") {
		t.Fatal("any pattern")
	}
}
