package sched

import (
	"context"
	"os"
	"path/filepath"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

// cachedAcceptancePass is a resume that already passed for this pending record.
// The caller delivers the result stored with that pass and does not Harvest,
// so stage evidence is not invalidated and acceptance is not run again.
func (r *Runner) cachedAcceptancePass(ctx context.Context, db *store.Store, attempt model.Attempt) (harvest.Result, bool, error) {
	pending, err := harvest.LoadAcceptancePending(r.Home, attempt)
	if err != nil {
		return harvest.Result{}, false, nil
	}
	note, ok, err := loop.MatchingAcceptanceResume(ctx, db, pending)
	if err != nil || !ok || note.Outcome != string(model.OutcomePassed) {
		return harvest.Result{}, false, err
	}
	return resultFromResumeNote(note), true, nil
}

// resumeAcceptance reruns acceptance for one pending record and, when that
// run produced a result, returns it for the ordinary disposition path.
// A refusal leaves the harvested result in place and records a stable reason.
// The development executor is not started.
func (r *Runner) resumeAcceptance(ctx context.Context, db *store.Store, attempt model.Attempt, harvested harvest.Result) (harvest.Result, bool, error) {
	if !harvest.ResumePendingEnabled(r.Home) {
		return harvested, false, nil
	}
	if err := ctx.Err(); err != nil {
		return harvested, false, err
	}
	attempt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		return harvested, false, err
	}
	card, err := db.GetCard(ctx, attempt.Card)
	if err != nil {
		return harvested, false, err
	}
	obj, err := db.GetObjective(ctx, card.Objective)
	if err != nil {
		return harvested, false, err
	}
	// Cancellation is decided before resume input, acceptance, or a cached pass.
	if card.Status == model.CardCanceled || obj.Status == model.ObjectiveCanceled {
		pending, pendErr := harvest.LoadAcceptancePending(r.Home, attempt)
		if pendErr != nil {
			return harvested, false, nil
		}
		note, ok, noteErr := loop.MatchingAcceptanceResume(ctx, db, pending)
		if noteErr != nil {
			return harvested, false, noteErr
		}
		if ok && note.Outcome != "" {
			return harvested, false, nil
		}
		reason := harvest.AcceptanceResumeBlock(ctx, harvest.Input{Card: card, Attempt: attempt}, pending, obj.Status)
		if reason == "" {
			reason = harvest.ResumeReasonCanceled
		}
		if err := loop.NoteAcceptanceResume(ctx, db, resumeNote(pending, harvest.Result{}, reason)); err != nil {
			return harvested, false, err
		}
		return harvested, false, nil
	}
	pending, err := harvest.LoadAcceptancePending(r.Home, attempt)
	if err != nil {
		return harvested, false, nil
	}
	note, noted, err := loop.MatchingAcceptanceResume(ctx, db, pending)
	if err != nil {
		return harvested, false, err
	}
	if noted && note.Outcome != "" {
		if note.Outcome == string(model.OutcomePassed) {
			return resultFromResumeNote(note), true, nil
		}
		return harvested, false, nil
	}
	in := r.resumeInput(ctx, db, card, attempt)
	if reason := harvest.AcceptanceResumeBlock(ctx, in, pending, obj.Status); reason != "" {
		if err := loop.NoteAcceptanceResume(ctx, db, resumeNote(pending, harvest.Result{}, reason)); err != nil {
			return harvested, false, err
		}
		return harvested, false, nil
	}
	res, err := harvest.ExecuteAcceptanceResume(ctx, in, pending)
	if err != nil {
		return harvested, false, err
	}
	// The pending file stays pending. Pass, failure, and a second timeout are
	// all recorded on the event; only a pass is disposed as a pass.
	// The event is written before deliver, so it keeps the result a later
	// cache hit must hand to disposition without harvesting again.
	if err := loop.NoteAcceptanceResume(ctx, db, resumeNote(pending, res, "")); err != nil {
		return harvested, false, err
	}
	return res, true, nil
}

func resumeNote(pending model.AcceptancePending, res harvest.Result, reason string) loop.AcceptanceResumeNote {
	note := loop.AcceptanceResumeNote{
		AttemptID:        pending.AttemptID,
		CardID:           pending.CardID,
		CandidateHead:    pending.CandidateHead,
		AcceptanceDigest: pending.AcceptanceDigest,
		Outcome:          string(res.Outcome),
		Reason:           reason,
	}
	if res.Outcome == "" {
		return note
	}
	note.ResultText = res.ResultText
	note.Claims = append([]model.Claim(nil), res.Claims...)
	note.Evidence = res.Evidence
	note.Excerpt = res.Excerpt
	note.ErrorClass = string(res.ErrorClass)
	note.TimeoutSource = res.TimeoutSource
	return note
}

func resultFromResumeNote(note loop.AcceptanceResumeNote) harvest.Result {
	return harvest.Result{
		Outcome:       model.Outcome(note.Outcome),
		ErrorClass:    model.ErrorClass(note.ErrorClass),
		TimeoutSource: note.TimeoutSource,
		Excerpt:       note.Excerpt,
		Claims:        append([]model.Claim(nil), note.Claims...),
		Evidence:      note.Evidence,
		ResultText:    note.ResultText,
	}
}

func (r *Runner) resumeInput(ctx context.Context, db *store.Store, card model.Card, attempt model.Attempt) harvest.Input {
	exitCode := 1
	if attempt.Exit != nil {
		exitCode = *attempt.Exit
	}
	output, _ := os.ReadFile(filepath.Join(roots.AttemptDir(r.Home, attempt.ID, attempt.PromptPath), "output.log"))
	return r.harvestInput(ctx, db, card, attempt, exitCode, output)
}
