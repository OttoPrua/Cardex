package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// disposeSingleShot never enters the ordinary rework/reroute/review decision.
// A passed result needs both matching durable executor evidence and a witness
// from the acceptance process this caller actually ran. Catch-up can close
// failures, but cannot reconstruct successful acceptance from an outcome row.
// Only a newly consumed attempt can settle a probe, using its persisted outcome.
func disposeSingleShot(ctx context.Context, db *store.Store, card model.Card, attemptID string, res harvest.Result) (model.Card, *model.Attempt, error) {
	var consumed *model.Attempt
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		fresh, err := db.GetCard(tx, card.ID)
		if err != nil {
			return err
		}
		card = fresh
		shot, err := db.SingleShot(tx, card.ID)
		if err != nil {
			return err
		}
		if !shot.Enabled() || shot.AttemptID != attemptID {
			// An unrelated or stale callback has no authority to advance the
			// card, even if it reports that acceptance passed.
			return nil
		}
		a, err := db.GetAttempt(tx, attemptID)
		if err != nil {
			return err
		}
		done, err := attemptDisposed(tx, db, a.ID)
		if err != nil || done {
			return err
		}
		if a.Card != card.ID || a.EndedAt.IsZero() {
			return nil // host has not settled; do not consume a live attempt
		}
		exit, err := db.SingleShotExit(tx, a.ID)
		if err != nil {
			return err
		}
		obj, err := db.GetObjective(tx, card.Objective)
		if err != nil {
			return err
		}
		outcome := res.Outcome
		authorized := card.Kind == model.KindSpike && obj.Mode == model.ModeManual && a.Route == shot.Route
		live := card.Status == model.CardRunning || card.Status == model.CardHarvesting
		canceled := card.Status == model.CardCanceled || obj.Status == model.ObjectiveCanceled || exit.Stop == "canceled"
		passed := !canceled && !shot.Stopped && shot.HostClaimed && shot.LaunchIssued && authorized && live && outcome == model.OutcomePassed &&
			exit.Started && exit.GroupGone && exit.Elapsed > 0 && exit.Elapsed <= shot.Duration && exit.Stop == "" && exit.Exit != nil && *exit.Exit == 0 &&
			a.Exit != nil && *a.Exit == 0 && a.ErrorClass == model.ErrorNone && res.ErrorClass == model.ErrorNone &&
			res.VerifiesSingleShotPass(a, card)
		reason := ""
		switch {
		case passed:
			// The schema also checks this witness; a scheduler already
			// holding a pre-migration connection cannot promote legacy receipts.
			if err := db.AppendEvent(tx, &model.Event{Entity: "attempt:" + a.ID, Type: "single_shot_verified_acceptance", Data: json.RawMessage(`{}`)}); err != nil {
				return err
			}
			card.Status, card.WaitReason = model.CardDone, ""
		case canceled:
			card.Status = model.CardCanceled
			reason = "single-shot run canceled; no retry authorized"
			if outcome == model.OutcomePassed || outcome == "" {
				outcome = model.OutcomeNoOutput
			}
		case shot.Stopped || card.Status == model.CardPaused:
			// A preflight stop or explicit pause remains visible; consuming
			// an ended attempt must not replace it or create a new question.
			reason = card.WaitReason
			if outcome == model.OutcomePassed || outcome == "" {
				outcome = model.OutcomeNoOutput
			}
		default:
			if outcome == model.OutcomePassed || outcome == "" {
				outcome = model.OutcomeNoOutput
			}
			detail := strings.TrimSpace(exit.Stop)
			if detail == "" {
				switch {
				case !authorized:
					detail = "authorization changed"
				case !exit.Started || exit.Exit == nil || a.Exit == nil:
					detail = "missing executor exit receipt"
				case *exit.Exit != 0:
					detail = fmt.Sprintf("executor exit %d", *exit.Exit)
				default:
					detail = string(outcome)
				}
			}
			card.Status = model.CardFailed
			reason = "single-shot blocked: " + detail + "; no retry authorized"
		}
		if reason != "" && (card.WaitReason == "" || card.Status == model.CardFailed) {
			card.WaitReason = reason
		}
		a.Outcome = outcome
		if a.ErrorExcerpt == "" {
			a.ErrorExcerpt = res.Excerpt
		}
		if err := db.UpdateAttempt(tx, &a); err != nil {
			return err
		}
		if err := db.UpdateCard(tx, &card); err != nil {
			return err
		}
		data, err := json.Marshal(map[string]any{"card": card.ID, "status": card.Status, "outcome": outcome,
			"reason": reason, "exit": a.Exit, "error_class": a.ErrorClass, "verifier_error_class": res.ErrorClass, "stop": exit.Stop})
		if err != nil {
			return err
		}
		if err := db.AppendEvent(tx, &model.Event{Entity: "attempt:" + a.ID, Type: "single_shot_disposed", Data: data}); err != nil {
			return err
		}
		if err := markDevDisposed(tx, db, a, outcome); err != nil {
			return err
		}
		consumed = &a
		return nil
	})
	return card, consumed, err
}
