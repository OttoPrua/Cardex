package model

import "testing"

func TestSpeedNormalize(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	got, err := NormalizeSpeed("  Fast ")
	if err != nil || got != SpeedFast {
		t.Fatalf("normalize fast: %q %v", got, err)
	}
	got, err = NormalizeSpeed("  ")
	if err != nil || got != "" {
		t.Fatalf("normalize empty: %q %v", got, err)
	}
	if _, err := NormalizeSpeed("clear"); err == nil {
		t.Fatal("clear is CLI-only")
	}
	if _, err := NormalizeSpeed("turbo"); err == nil {
		t.Fatal("accepted turbo")
	}
}
