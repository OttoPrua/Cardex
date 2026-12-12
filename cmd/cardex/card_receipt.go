package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

type cardReceipt struct {
	ID                string           `json:"id"`
	Status            model.CardStatus `json:"status"`
	Outcome           model.Outcome    `json:"outcome"`
	ReviewVerdict     string           `json:"review_verdict"`
	ReviewHead        string           `json:"review_head"`
	Merged            bool             `json:"merged"`
	SummaryFirstLine  string           `json:"summary_first_line"`
	PendingQuestionID string           `json:"pending_question_id"`
}

func isCardReceipt(args []string) bool {
	if len(args) < 3 || args[0] != "card" || args[1] != "show" {
		return false
	}
	args = args[2:]
	on := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		_, value, explicit := strings.Cut(arg, "=")
		switch flagToken(arg) {
		case "attempts", "origin":
			if !explicit {
				i++
			}
		case "receipt":
			enabled, err := strconv.ParseBool(value)
			on = !explicit || err != nil || enabled
		}
	}
	return on
}

func showCardReceipts(home string, ids []string, evidence bool, stdout, stderr io.Writer) int {
	if evidence {
		return showEvidenceReceipts(home, ids, stdout, stderr)
	}
	dir, err := homePath(home)
	if err == nil {
		err = homeguard.Check(dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	receipts := make([]cardReceipt, 0, len(ids))
	var readErr error
	err = store.Inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
		readErr = db.WithTx(context.Background(), func(ctx context.Context) error {
			for _, id := range ids {
				receipt, err := loadCardReceipt(ctx, db, dir, id)
				if err != nil {
					return fmt.Errorf("card %s: %w", id, err)
				}
				receipts = append(receipts, receipt)
			}
			return nil
		})
	})
	if err == nil {
		err = readErr
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeJSON(stdout, receipts)
}

func loadCardReceipt(ctx context.Context, db *store.Store, home, id string) (cardReceipt, error) {
	c, err := db.GetCard(ctx, id)
	if err != nil {
		return cardReceipt{}, err
	}
	attempts, err := db.ListAttempts(ctx, id)
	if err != nil {
		return cardReceipt{}, err
	}
	r := cardReceipt{
		ID: c.ID, Status: c.Status, Merged: c.Status == model.CardMerged,
		ReviewVerdict: "unknown", ReviewHead: harvest.VerdictUnknown,
	}
	var latest model.Attempt
	for _, a := range attempts {
		if a.Outcome != "" && (latest.ID == "" || a.Index > latest.Index ||
			(a.Index == latest.Index && a.EndedAt.After(latest.EndedAt))) {
			latest = a
		}
	}
	if latest.ID != "" {
		r.Outcome = latest.Outcome
		r.SummaryFirstLine = receiptSummaryLine(home, latest, c.Kind)
	}
	q, err := db.FindPendingCardQuestion(ctx, id)
	if err != nil {
		return cardReceipt{}, err
	}
	if q != nil {
		r.PendingQuestionID = q.ID
	}
	progress, err := db.ReviewProgress(ctx, id)
	if err != nil {
		return cardReceipt{}, err
	}
	if progress.Verdict != "" {
		r.ReviewVerdict = progress.Verdict
		if latest.ID != "" {
			r.ReviewHead, err = receiptReviewHead(ctx, db, home, latest, progress)
		}
	}
	return r, err
}

func receiptReviewHead(ctx context.Context, db *store.Store, home string, candidate model.Attempt, progress store.ReviewProgress) (string, error) {
	pack, err := harvest.LoadShortEvidence(home, candidate)
	if err != nil {
		return harvest.VerdictUnknown, nil
	}
	events, err := db.ListEvents(ctx, "card:"+candidate.Card)
	if err != nil {
		return harvest.VerdictUnknown, err
	}
	for _, e := range slices.Backward(events) {
		if e.Type != "review_verdict" {
			continue
		}
		var verdict struct {
			ReviewCard    string                    `json:"review_card_id"`
			ReviewAttempt string                    `json:"review_attempt_id"`
			Verdict       string                    `json:"verdict"`
			Coordinate    harvest.VerdictCoordinate `json:"verdict_coordinate"`
		}
		if json.Unmarshal(e.Data, &verdict) != nil || verdict.ReviewCard != progress.ReviewCardID ||
			verdict.ReviewAttempt != progress.AttemptID {
			continue
		}
		if verdict.Verdict == progress.Verdict && verdict.Coordinate.Status == harvest.VerdictBound &&
			verdict.Coordinate.Base == pack.Base && verdict.Coordinate.Head == pack.Head {
			return pack.Head, nil
		}
		break
	}
	return harvest.VerdictUnknown, nil
}

const evidenceReceiptVersion = 2

// evidenceReceipt is the --receipt --evidence projection. It reports the
// newest attempt and the shared recorded-evidence judgment. It does not
// reuse an older pass, an older review verdict, or a historical head as the
// current candidate.
type evidenceReceipt struct {
	Version           int              `json:"version"`
	ID                string           `json:"id"`
	Status            model.CardStatus `json:"status"`
	AttemptID         string           `json:"attempt_id"`
	AttemptIndex      int              `json:"attempt_index"`
	AttemptState      string           `json:"attempt_state"`
	Outcome           model.Outcome    `json:"outcome"`
	BaseCommit        string           `json:"base_commit"`
	AttemptHead       string           `json:"attempt_head"`
	CandidateHead     string           `json:"candidate_head"`
	AcceptanceState   string           `json:"acceptance_state"`
	AcceptanceTotal   int              `json:"acceptance_total"`
	AcceptanceFailed  int              `json:"acceptance_failed"`
	AcceptanceMissing int              `json:"acceptance_missing"`
	VerifyResult      string           `json:"verify_result"`
	ReviewVerdict     string           `json:"review_verdict"`
	ReviewHead        string           `json:"review_head"`
	ReviewState       string           `json:"review_state"`
	ReviewRequired    *bool            `json:"review_required,omitempty"`
	ReviewPhase       string           `json:"review_phase,omitempty"`
	Merged            bool             `json:"merged"`
	PendingQuestionID string           `json:"pending_question_id"`
	Attention         []string         `json:"attention"`
	SummaryFirstLine  string           `json:"summary_first_line"`
}

func showEvidenceReceipts(home string, ids []string, stdout, stderr io.Writer) int {
	dir, err := homePath(home)
	if err == nil {
		err = homeguard.Check(dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	receipts, err := readEvidenceReceipts(dir, ids, false)
	if snapshotUnconfirmed(err) {
		receipts, err = readEvidenceReceipts(dir, ids, true)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeJSON(stdout, receipts)
}

func readEvidenceReceipts(dir string, ids []string, unconfirmed bool) ([]evidenceReceipt, error) {
	receipts := make([]evidenceReceipt, 0, len(ids))
	var readErr error
	inspect := store.InspectClean
	if unconfirmed {
		inspect = store.Inspect
	}
	err := inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
		readErr = db.WithTx(context.Background(), func(ctx context.Context) error {
			receipts = receipts[:0]
			for _, id := range ids {
				evidence, err := inspectRecordedEvidence(ctx, db, dir, id)
				if err != nil {
					return fmt.Errorf("card %s: %w", id, err)
				}
				if unconfirmed {
					evidence = degradeUnconfirmed(evidence)
				}
				receipts = append(receipts, projectEvidenceReceipt(dir, evidence))
			}
			return nil
		})
	})
	if err == nil {
		err = readErr
	}
	if err != nil {
		return nil, err
	}
	return receipts, nil
}

func projectEvidenceReceipt(home string, ev RecordedEvidence) evidenceReceipt {
	attention := ev.Attention
	if attention == nil {
		attention = []string{}
	}
	row := evidenceReceipt{
		Version:           evidenceReceiptVersion,
		ID:                ev.Card.ID,
		Status:            ev.Card.Status,
		AttemptID:         ev.Latest.ID,
		AttemptIndex:      ev.Latest.Index,
		AttemptState:      evidenceAttemptState(ev.Latest),
		Outcome:           ev.Latest.Outcome,
		BaseCommit:        ev.Latest.BaseCommit,
		AttemptHead:       ev.AttemptHead,
		CandidateHead:     ev.CandidateHead,
		AcceptanceState:   ev.AcceptanceState,
		AcceptanceTotal:   ev.Verify.AcceptanceCount,
		AcceptanceFailed:  ev.Verify.AcceptanceFailed,
		AcceptanceMissing: ev.Verify.AcceptanceMissing,
		VerifyResult:      ev.Verify.Result,
		ReviewVerdict:     ev.ReviewVerdict,
		ReviewHead:        ev.ReviewHead,
		ReviewState:       ev.ReviewState,
		Merged:            ev.Card.Status == model.CardMerged,
		PendingQuestionID: ev.PendingQuestionID,
		Attention:         attention,
	}
	if cardSafeID(ev.Latest.ID) {
		row.SummaryFirstLine = receiptSummaryLine(home, ev.Latest, ev.Card.Kind)
	}
	if ev.ReviewPhase == "skipped" {
		required := false
		row.ReviewRequired = &required
		row.ReviewPhase = "skipped"
	}
	return row
}

func evidenceAttemptState(attempt model.Attempt) string {
	if !cardSafeID(attempt.ID) {
		return "absent"
	}
	if attempt.EndedAt.IsZero() || attempt.Outcome == "" {
		return "unsettled"
	}
	return "settled"
}

// A clean snapshot is the only path that may report verified. A live WAL,
// sidecar, or concurrent change is reread as an ordinary snapshot and then
// stripped of that result.
func degradeUnconfirmed(ev RecordedEvidence) RecordedEvidence {
	if !slices.Contains(ev.Attention, attentionSnapshotUnavailable) {
		ev.Attention = append(ev.Attention, attentionSnapshotUnavailable)
	}
	if ev.Verify.Result == "verified" {
		ev.Verify.Result = "incomplete"
		ev.Verify.Reason = "newest attempt evidence could not be confirmed"
	}
	if ev.AcceptanceState == acceptancePassed {
		ev.AcceptanceState = acceptanceUnknown
	}
	return ev
}

func snapshotUnconfirmed(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, part := range []string{
		"while database WAL exists",
		"while database shared-memory sidecar exists",
		"while database rollback journal exists",
		"database changed during inspection",
		"cannot inspect the WAL",
	} {
		if strings.Contains(msg, part) {
			return true
		}
	}
	return false
}

func receiptSummaryLine(home string, a model.Attempt, kind model.CardKind) string {
	return clipBriefText(harvest.ResultSummaryLine(home, a, kind))
}
