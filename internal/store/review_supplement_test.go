package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestReviewSupplementBoundedAndCandidateScoped(t *testing.T) {
	db, ctx := openDB(t), t.Context()
	for _, bad := range []model.ReviewSupplement{
		{Note: "no head"}, {CandidateHead: " ", Note: "no head"},
		{CandidateHead: "headA", Note: " ", EvidencePaths: []string{"", " ", strings.Repeat("x", 513)}},
	} {
		if err := db.AppendReviewSupplement(ctx, "parent", bad); err == nil {
			t.Fatalf("accepted invalid supplement %+v", bad)
		}
	}
	hint := model.ReviewSupplement{
		CandidateHead: "headA", SourceAttemptID: "a1", AddedBy: "manager",
		Note: strings.Repeat("证据", 5000), EvidencePaths: []string{" ./report ", "report", "", "proof", strings.Repeat("x", 513)},
	}
	if err := db.AppendReviewSupplement(ctx, "parent", hint); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendReviewSupplement(ctx, "other", hint); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendReviewSupplement(ctx, "parent", model.ReviewSupplement{CandidateHead: "headB", EvidencePaths: []string{"b"}}); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListReviewSupplements(ctx, "parent", "headA")
	if err != nil || len(got) != 1 {
		t.Fatalf("supplements %d, err %v", len(got), err)
	}
	a := got[0]
	if a.CandidateHead != "headA" || a.AddedBy != "manager" || a.At.IsZero() || a.SourceAttemptID != "a1" ||
		!slices.Equal(a.EvidencePaths, []string{"report", "proof"}) ||
		len(a.Note) == 0 || len(a.Note) > 1024 || !utf8.ValidString(a.Note) || !strings.HasPrefix(hint.Note, a.Note) {
		t.Fatalf("unexpected supplement %+v", a)
	}
	if got, err := db.ListReviewSupplements(ctx, "parent", "heada"); err != nil || len(got) != 0 {
		t.Fatalf("inexact match %+v, err %v", got, err)
	}
	if version, err := db.SchemaVersion(ctx); err != nil || version != 20 {
		t.Fatalf("schema %d, err %v", version, err)
	}
}

func TestAcceptanceSpecBindingFirstRangePerAttempt(t *testing.T) {
	db, ctx := openDB(t), t.Context()
	card := model.Card{ID: "subject", Kind: model.KindDev, Title: "task"}
	spec := model.AcceptanceSpec{Version: 1, Purpose: "verify", Requirements: []string{"check"}, NonGoals: []string{"publish"}}
	if err := db.SaveAcceptanceSpec(ctx, card, spec); err != nil {
		t.Fatal(err)
	}
	digest, _ := spec.Digest()
	first := model.AcceptanceSpecBinding{SubjectCard: card.ID, TaskVersion: model.AcceptanceTaskVersion(card), SpecDigest: digest,
		SourceAttempt: "a1", Base: strings.Repeat("a", 40), Candidate: strings.Repeat("b", 40)}
	tampered := first
	tampered.SpecDigest = first.TaskVersion
	if err := db.SaveAcceptanceSpecBinding(ctx, tampered); !errors.Is(err, ErrAcceptanceSpecBindingConflict) {
		t.Fatalf("mismatched first spec digest returned %v", err)
	}
	second := first
	second.SourceAttempt, second.Candidate = "a2", strings.Repeat("c", 40)
	for _, want := range []model.AcceptanceSpecBinding{first, second, first, second} {
		if err := db.SaveAcceptanceSpecBinding(ctx, want); err != nil {
			t.Fatal(err)
		}
	}
	for _, mutate := range []func(*model.AcceptanceSpecBinding){
		func(b *model.AcceptanceSpecBinding) { b.Base = first.Candidate },
		func(b *model.AcceptanceSpecBinding) { b.Candidate = first.Candidate },
		func(b *model.AcceptanceSpecBinding) { b.SourceAttempt = first.SourceAttempt },
		func(b *model.AcceptanceSpecBinding) { b.SourceAttempt, b.SpecDigest = "a3", first.TaskVersion },
		func(b *model.AcceptanceSpecBinding) { b.SourceAttempt, b.TaskVersion = "a3", digest },
	} {
		bad := second
		mutate(&bad)
		if err := db.SaveAcceptanceSpecBinding(ctx, bad); !errors.Is(err, ErrAcceptanceSpecBindingConflict) {
			t.Fatalf("drift %+v returned %v", bad, err)
		}
	}
	if events, err := db.ListEntityEvents(ctx, "card:"+card.ID, model.AcceptanceSpecBindingEvent); err != nil || len(events) != 2 {
		t.Fatalf("binding count %d, err %v", len(events), err)
	}
}
