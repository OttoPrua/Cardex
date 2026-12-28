package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

type verifyView struct {
	Card              string           `json:"card"`
	Status            model.CardStatus `json:"status"`
	Attempt           string           `json:"attempt,omitempty"`
	Outcome           model.Outcome    `json:"outcome,omitempty"`
	Head              string           `json:"head,omitempty"`
	Result            string           `json:"result"`
	Reason            string           `json:"reason"`
	ReviewState       string           `json:"review_state,omitempty"`
	AcceptanceCount   int              `json:"acceptance_count"`
	AcceptanceMissing int              `json:"acceptance_missing"`
	AcceptanceFailed  int              `json:"acceptance_failed"`
	acceptancePassed  int
	// Recorded review fields stay off the verify JSON. The projection publishes
	// them only while the candidate still matches.
	recordedReviewVerdict string
	recordedReviewHead    string
}

func cmdVerify(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("verify", "check recorded evidence for the newest card attempt; do not rerun tests or start workers", "<card-id> --json", stdout, stderr)
	if code, ok := parseSet(fs, hoistFlags(fs, args)); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "verify <card-id>")
		return 2
	}
	dir, err := homePath(home)
	if err == nil {
		err = homeguard.Check(dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx := context.Background()
	var row verifyView
	var readErr error
	err = store.InspectClean(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
		var evidence RecordedEvidence
		readErr = db.WithTx(ctx, func(readCtx context.Context) error {
			var err error
			evidence, err = inspectRecordedEvidence(readCtx, db, dir, fs.Arg(0))
			return err
		})
		if readErr == nil {
			row = evidence.Verify
		}
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if readErr != nil {
		fmt.Fprintln(stderr, readErr)
		return 1
	}
	if asJSON {
		if code := writeJSON(stdout, row); code != 0 {
			return code
		}
	} else {
		fmt.Fprintf(stdout, "%s\t%s (card: %s)\t%s\n", clipBriefText(row.Card), row.Result, row.Status, row.Reason)
		if row.Attempt != "" {
			fmt.Fprintf(stdout, "attempt\t%s\t%s\n", clipBriefText(row.Attempt), row.Outcome)
		}
		if row.Head != "" {
			fmt.Fprintf(stdout, "head\t%s\n", clipBriefText(row.Head))
		}
		if row.ReviewState != "" {
			fmt.Fprintf(stdout, "review_state\t%s\n", row.ReviewState)
		}
		fmt.Fprintf(stdout, "recorded acceptance\t%d passed / %d total\n", row.acceptancePassed, row.AcceptanceCount)
	}
	if row.Result != "verified" {
		return 1
	}
	return 0
}

func verifyAttempt(home string, card model.Card, a model.Attempt) verifyView {
	v := verifyView{Card: card.ID, Status: card.Status, Attempt: a.ID, Head: a.HeadCommit, Outcome: a.Outcome, Result: "incomplete"}
	fail := func(result, reason string) verifyView { v.Result, v.Reason = result, reason; return v }
	if !cardSafeID(a.ID) {
		return fail("incomplete", "no recorded attempt")
	}
	if a.EndedAt.IsZero() || a.Outcome == "" {
		return fail("incomplete", "newest attempt is not settled")
	}
	if a.Outcome != model.OutcomePassed {
		return fail("failed", "newest attempt did not pass")
	}
	sum, ok, err := latestSummary(home, []model.Attempt{a})
	if err != nil || !ok {
		return fail("incomplete", "newest attempt has no readable summary")
	}
	headMatches := sum.HeadCommit == a.HeadCommit
	if card.Kind == model.KindReview && a.HeadCommit == "" {
		headMatches = cleanReviewHead(home, card, a, sum)
	}
	if sum.AttemptID != a.ID || sum.BaseCommit != a.BaseCommit || !headMatches ||
		sum.Channel != a.Route.Channel || sum.Model != a.Route.Model || sum.Speed != a.Route.Speed {
		return fail("failed", "summary does not match the newest attempt")
	}
	if !sum.Match {
		return fail("failed", "recorded routing did not match attempt expectations")
	}
	// Match the currently declared contract, not merely any command in a
	// summary whose provenance fields happen to match. Changes to the card
	// after an attempt conservatively require fresh evidence.
	var declared []string
	for _, command := range card.Acceptance {
		if command = strings.TrimSpace(command); command != "" {
			declared = append(declared, command)
		}
	}
	v.AcceptanceCount = len(declared)
	if len(sum.Acceptance) > len(declared) {
		return fail("failed", "recorded acceptance does not match the card")
	}
	v.AcceptanceMissing = len(declared) - len(sum.Acceptance)
	for i, check := range sum.Acceptance {
		got := strings.TrimSpace(check.Command)
		if got != "" && got != declared[i] {
			return fail("failed", "recorded acceptance does not match the card")
		}
		if got == "" || !check.HasExitCode() {
			v.AcceptanceMissing++
			continue
		}
		if check.Exit != 0 || check.AllSkipped() || (check.Baseline != nil && len(check.Baseline.New) > 0) {
			v.AcceptanceFailed++
		} else {
			v.acceptancePassed++
		}
	}
	if v.AcceptanceFailed > 0 {
		return fail("failed", "recorded acceptance checks did not all pass")
	}
	if v.AcceptanceMissing > 0 {
		return fail("incomplete", "recorded acceptance is missing a declared command or exit code")
	}
	if card.Kind == model.KindReview {
		if sum.Review == nil || sum.Review.Verdict == "" || sum.Review.P0 == nil || sum.Review.P1 == nil {
			return fail("incomplete", "no complete structured review verdict")
		}
		v.recordedReviewVerdict = sum.Review.Verdict
		v.recordedReviewHead = sum.HeadCommit
		if sum.Review.Verdict != "pass" || len(sum.Review.P0) > 0 || len(sum.Review.P1) > 0 {
			return fail("failed", "recorded review did not pass without P0/P1 findings")
		}
	} else if v.AcceptanceCount == 0 {
		return fail("incomplete", "no recorded acceptance command")
	}
	v.Head = sum.HeadCommit
	return fail("verified", "recorded evidence passed; nothing was rerun")
}

// A successful, unchanged review has no commit to write to the attempt
// row. Harvest still records its checkout HEAD. Use that recorded HEAD
// only when it is the same full Git object ID as the attempt's pinned base.
func cleanReviewHead(home string, card model.Card, attempt model.Attempt, summary harvest.Summary) bool {
	if card.Kind != model.KindReview || attempt.HeadCommit != "" || summary.HeadCommit != attempt.BaseCommit ||
		attempt.Exit == nil || *attempt.Exit != 0 || summary.CleanReviewCheckout == nil || !*summary.CleanReviewCheckout ||
		summary.Files == nil || len(summary.Files) != 0 || summary.Review == nil {
		return false
	}
	id := attempt.BaseCommit
	if (len(id) != 40 && len(id) != 64) || strings.Trim(id, "0") == "" || strings.ToLower(id) != id {
		return false
	}
	if _, err := hex.DecodeString(id); err != nil {
		return false
	}
	if summary.Review.Source != roots.EvidenceRef(home, attempt.ID, attempt.PromptPath, "result.md") {
		return false
	}
	resultPath := filepath.Join(filepath.Dir(harvest.SummaryPath(home, attempt)), "result.md")
	fi, err := os.Lstat(resultPath)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

const (
	acceptanceNotDeclared = "not_declared"
	acceptancePending     = "pending"
	acceptancePassed      = "passed"
	acceptanceFailed      = "failed"
	acceptanceTimeout     = "timeout"
	acceptanceIncomplete  = "incomplete"
	acceptanceUnknown     = "unknown"

	attentionLatestUnsettled     = "latest_attempt_unsettled"
	attentionMissingSummary      = "missing_summary"
	attentionSummaryMismatch     = "summary_binding_mismatch"
	attentionAcceptanceChanged   = "acceptance_changed"
	attentionAcceptanceFailed    = "acceptance_failed"
	attentionMissingExit         = "missing_exit_code"
	attentionCandidateChanged    = "candidate_changed"
	attentionCandidateUnresolved = "candidate_unresolved"
	attentionReviewStale         = "review_stale"
	attentionReviewUnknown       = "review_unknown"
	attentionPendingQuestion     = "pending_question"
	attentionSnapshotUnavailable = "snapshot_unavailable"
)

// RecordedEvidence is the read-only judgment of the newest stored attempt.
// Verify keeps the same result and exit code. AttemptHead is that attempt's
// recorded head; CandidateHead is the current branch tip and is never copied
// from an older success.
type RecordedEvidence struct {
	Card              model.Card
	Latest            model.Attempt
	AttemptHead       string
	CandidateHead     string
	AcceptanceState   string
	Verify            verifyView
	ReviewState       string
	ReviewVerdict     string
	ReviewHead        string
	ReviewPhase       string
	PendingQuestionID string
	Attention         []string
}

// inspectRecordedEvidence reads the newest attempt and classifies evidence
// already on disk. It does not run acceptance commands, start an executor,
// or write the database. A verified result requires a clean snapshot; a live
// WAL, journal, or sidecar leaves the result unconfirmed.
func inspectRecordedEvidence(ctx context.Context, db *store.Store, home, cardID string) (RecordedEvidence, error) {
	card, err := db.GetCard(ctx, cardID)
	if err != nil {
		return RecordedEvidence{}, err
	}
	attempt, err := latestStoredAttempt(ctx, db, card.ID)
	if err != nil {
		return RecordedEvidence{}, err
	}
	view := verifyAttempt(home, card, attempt)

	var reviewState, reviewVerdict, reviewHead, reviewPhase string
	if card.Kind == model.KindReview {
		reviewState = db.ReviewCardFreshness(ctx, card, attempt)
		reviewHead = view.recordedReviewHead
		if reviewState == store.VerdictStateCurrent && view.recordedReviewVerdict != "" &&
			(view.recordedReviewVerdict != "pass" || view.Result == "verified") {
			reviewVerdict = view.recordedReviewVerdict
		}
	} else if progress, perr := db.ReviewProgress(ctx, card.ID); perr == nil {
		reviewState = progress.VerdictState
		reviewHead = progress.ReviewedHead
		if reviewState == store.VerdictStateCurrent {
			reviewVerdict = progress.Verdict
		}
		// An explicit skip is a policy, not an unknown verdict and not a pass.
		if progress.Phase == "skipped" {
			reviewPhase = progress.Phase
			reviewVerdict = ""
		}
	}
	view.ReviewState = reviewState

	pending, err := pendingQuestionID(ctx, db, card.ID)
	if err != nil {
		return RecordedEvidence{}, err
	}
	attemptHead := view.Head
	candidateHead := recordedCandidateHead(ctx, db, card, attempt)
	evidence := RecordedEvidence{
		Card:              card,
		Latest:            attempt,
		AttemptHead:       attemptHead,
		CandidateHead:     candidateHead,
		AcceptanceState:   recordedAcceptanceState(card, attempt, view),
		Verify:            view,
		ReviewState:       reviewState,
		ReviewVerdict:     reviewVerdict,
		ReviewHead:        reviewHead,
		ReviewPhase:       reviewPhase,
		PendingQuestionID: pending,
		Attention:         recordedAttention(attempt, view, reviewState, attemptHead, candidateHead, pending),
	}
	if recordedSnapshotBlocked(home) {
		evidence.Attention = append(evidence.Attention, attentionSnapshotUnavailable)
		if evidence.Verify.Result == "verified" {
			evidence.Verify.Result = "incomplete"
			evidence.Verify.Reason = "newest attempt evidence could not be confirmed"
			if evidence.AcceptanceState == acceptancePassed {
				evidence.AcceptanceState = acceptanceUnknown
			}
		}
	}
	return evidence, nil
}

func pendingQuestionID(ctx context.Context, db *store.Store, cardID string) (string, error) {
	q, err := db.FindPendingCardQuestion(ctx, cardID)
	if err != nil || q == nil {
		return "", err
	}
	return q.ID, nil
}

func recordedAcceptanceState(card model.Card, attempt model.Attempt, view verifyView) string {
	declared := 0
	for _, command := range card.Acceptance {
		if strings.TrimSpace(command) != "" {
			declared++
		}
	}
	if !cardSafeID(attempt.ID) {
		if declared == 0 {
			return acceptanceNotDeclared
		}
		return acceptancePending
	}
	if attempt.EndedAt.IsZero() || attempt.Outcome == "" {
		if declared == 0 {
			return acceptanceNotDeclared
		}
		return acceptancePending
	}
	if attempt.Outcome == model.OutcomeTimeout {
		return acceptanceTimeout
	}
	switch view.Reason {
	case "newest attempt has no readable summary", "summary does not match the newest attempt", "recorded routing did not match attempt expectations":
		return acceptanceUnknown
	case "recorded acceptance does not match the card", "recorded acceptance checks did not all pass", "newest attempt did not pass":
		return acceptanceFailed
	case "recorded acceptance is missing a declared command or exit code":
		return acceptanceIncomplete
	case "no recorded acceptance command":
		return acceptanceNotDeclared
	}
	if view.AcceptanceCount > 0 && view.AcceptanceFailed == 0 && view.AcceptanceMissing == 0 && view.acceptancePassed == view.AcceptanceCount {
		return acceptancePassed
	}
	if view.AcceptanceFailed > 0 {
		return acceptanceFailed
	}
	if view.AcceptanceMissing > 0 {
		return acceptanceIncomplete
	}
	if declared == 0 {
		return acceptanceNotDeclared
	}
	return acceptanceUnknown
}

func recordedAttention(attempt model.Attempt, view verifyView, reviewState, attemptHead, candidateHead, pending string) []string {
	var out []string
	if cardSafeID(attempt.ID) && (attempt.EndedAt.IsZero() || attempt.Outcome == "") {
		out = append(out, attentionLatestUnsettled)
	}
	switch view.Reason {
	case "newest attempt has no readable summary":
		out = append(out, attentionMissingSummary)
	case "summary does not match the newest attempt":
		out = append(out, attentionSummaryMismatch)
	case "recorded acceptance does not match the card":
		out = append(out, attentionAcceptanceChanged)
	case "recorded acceptance checks did not all pass":
		out = append(out, attentionAcceptanceFailed)
	case "recorded acceptance is missing a declared command or exit code":
		out = append(out, attentionMissingExit)
	}
	if attemptHead != "" && candidateHead != "" && attemptHead != candidateHead {
		out = append(out, attentionCandidateChanged)
	} else if attemptHead != "" && candidateHead == "" {
		out = append(out, attentionCandidateUnresolved)
	}
	switch reviewState {
	case store.VerdictStateStale:
		out = append(out, attentionReviewStale)
	case store.VerdictStateUnknown:
		out = append(out, attentionReviewUnknown)
	}
	if pending != "" {
		out = append(out, attentionPendingQuestion)
	}
	return out
}

func recordedSnapshotBlocked(home string) bool {
	path := filepath.Join(home, "cardex.db")
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); err == nil || !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

func recordedCandidateHead(ctx context.Context, db *store.Store, card model.Card, attempt model.Attempt) string {
	subject := card
	if card.Kind == model.KindReview {
		id := recordedReviewSubject(ctx, db, card, attempt)
		if id == "" {
			return ""
		}
		loaded, err := db.GetCard(ctx, id)
		if err != nil {
			return ""
		}
		subject = loaded
	}
	branch := recordedBranchCard(ctx, db, subject)
	if branch.ID == "" || branch.Objective == "" {
		return ""
	}
	objective, err := db.GetObjective(ctx, branch.Objective)
	if err != nil || objective.Project == "" {
		return ""
	}
	project, err := db.GetProject(ctx, objective.Project)
	if err != nil || project.RepoPath == "" {
		return ""
	}
	return store.CandidateHead(ctx, project.RepoPath, branch.Objective, branch.ID)
}

func recordedBranchCard(ctx context.Context, db *store.Store, card model.Card) model.Card {
	cur := card
	seen := map[string]bool{}
	if cur.ID != "" {
		seen[cur.ID] = true
	}
	for (cur.Kind == model.KindRepair || cur.Kind == model.KindRebase) && len(cur.Deps) > 0 {
		nextID := strings.TrimSpace(cur.Deps[0])
		if nextID == "" || seen[nextID] {
			break
		}
		seen[nextID] = true
		parent, err := db.GetCard(ctx, nextID)
		if err != nil {
			break
		}
		cur = parent
	}
	return cur
}

func recordedReviewSubject(ctx context.Context, db *store.Store, card model.Card, attempt model.Attempt) string {
	if attempt.ID != "" {
		if events, err := db.ListEvents(ctx, "attempt:"+attempt.ID); err == nil {
			var pin *model.PinnedReviewSubject
			for _, event := range events {
				if event.Type != model.ReviewSubjectEvent {
					continue
				}
				var parsed model.PinnedReviewSubject
				if json.Unmarshal(event.Data, &parsed) != nil || parsed.Subject == "" || (pin != nil && parsed != *pin) {
					return ""
				}
				pin = &parsed
			}
			if pin != nil {
				if pin.Standalone {
					return ""
				}
				return pin.Subject
			}
		}
	}
	id, _ := model.ReviewSubject(card)
	if id == "" || id == card.ID {
		return ""
	}
	return id
}
