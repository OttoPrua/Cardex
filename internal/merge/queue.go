package merge

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/textclip"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

// Service runs one objective's merge queue. New binds it to an open store.
type Service struct {
	DB                          *store.Store
	locks                       sync.Map // repo + "\x00" + branch → *sync.Mutex
	activeCards                 sync.Map // lockKey → activeMergeCard (pre-commit merge work)
	afterReviewCheck            func(cardID, targetSHA string)
	afterMergeChecks            func(cardID string)
	beforeUpdateRef             func(cardID, opID string) error
	afterUpdateRef              func(cardID, opID string) error
	beforeClosePredecessor      func(parentID string)
	beforeHoldInvalidAcceptance func(cardID string)
}

type activeMergeCard struct {
	objID  string
	cardID string
}

const (
	eventMergeIntent     = "merge_intent"
	eventMergeSuccess    = "merge_success"
	eventMergeReconciled = "merge_reconciled"
	eventMergeIsolate    = "merge_isolate"

	// persistentMergeFailureLimit is identical non-conflict failures before
	// the card leaves the queue for one operator question.
	persistentMergeFailureLimit = 3
	persistentMergeWaitReason   = store.PersistentMergeWaitReason
	// isolateBackoffCapShift bounds the wait at 4x the configured base.
	isolateBackoffCapShift = 2
)

type mergeIntentPayload struct {
	OperationID    string `json:"operation_id"`
	CardID         string `json:"card_id"`
	ObjectiveID    string `json:"objective_id"`
	Repo           string `json:"repo"`
	Branch         string `json:"branch"`
	Ref            string `json:"ref"`
	ExpectedOldSHA string `json:"expected_old_sha"`
	CandidateSHA   string `json:"candidate_sha"`
	ProposedSHA    string `json:"proposed_sha"`
}

type mergeSuccessPayload struct {
	OperationID    string `json:"operation_id,omitempty"`
	ExpectedOldSHA string `json:"expected_old_sha,omitempty"`
	CandidateSHA   string `json:"candidate_sha,omitempty"`
	ProposedSHA    string `json:"proposed_sha,omitempty"`
	Ref            string `json:"ref,omitempty"`
}

type mergeReconciledPayload struct {
	OperationID    string `json:"operation_id"`
	Status         string `json:"status"` // aborted | reconciliation_required | cleanup_pending | cleanup_completed
	Reason         string `json:"reason,omitempty"`
	ExpectedOldSHA string `json:"expected_old_sha,omitempty"`
	ProposedSHA    string `json:"proposed_sha,omitempty"`
	ObservedSHA    string `json:"observed_sha,omitempty"`
	CardStatus     string `json:"card_status,omitempty"`
	Ref            string `json:"ref,omitempty"`
	Branch         string `json:"branch,omitempty"`
}

type mergeIsolatePayload struct {
	Fingerprint string `json:"fingerprint"`
	Detail      string `json:"detail"`
	Count       int    `json:"count"`
	Until       string `json:"until"`
	QuestionID  string `json:"question_id,omitempty"`
}

// isolatedMergeError is a repeated non-conflict merge failure. Step records
// it and may merge a later card that does not depend on this one.
type isolatedMergeError struct {
	err error
}

func (e *isolatedMergeError) Error() string {
	if e == nil || e.err == nil {
		return "merge isolated"
	}
	return e.err.Error()
}

func (e *isolatedMergeError) Unwrap() error { return e.err }

func newMergeOperationID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("mop-%d", time.Now().UTC().UnixNano())
	}
	return "mop-" + hex.EncodeToString(b[:])
}

var _ Queue = (*Service)(nil)

// New returns a queue that reads cards and projects from db.
func New(db *store.Store) *Service {
	return &Service{DB: db}
}

// MergeLockKey returns the canonical serialization key for a (repo, branch) pair.
func MergeLockKey(repo, branch string) string {
	repo = strings.TrimSpace(repo)
	if repo != "" {
		repo = filepath.Clean(repo)
	}
	return repo + "\x00" + branch
}

func (q *Service) mutex(repo, branch string) *sync.Mutex {
	key := MergeLockKey(repo, branch)
	v, _ := q.locks.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// ReconcilePending inspects unclosed merge_intent events in causal append order
// and reconciles each against the actual Git ref and current card status.
// It auto-completes CardMerged + merge_success ONLY when ref == proposedSHA
// and card.Status == CardMergeQueued; otherwise it records merge_reconciled
// with status "aborted" (when ref == expected_old_sha) or
// "reconciliation_required" (third-party branch advance or canceled card),
// except that a canceled card whose landing cannot yet be verified against Git
// keeps its merge_intent open for retry.
func (q *Service) ReconcilePending(ctx context.Context) error {
	return q.ReconcilePendingSkipping(ctx, nil)
}

// ReconcilePendingSkipping is like ReconcilePending, except any open intent
// whose canonical MergeLockKey satisfies skip(lockKey) is skipped without
// acquiring that branch mutex so an in-flight async merge does not block
// the caller.
func (q *Service) ReconcilePendingSkipping(ctx context.Context, skip func(lockKey string) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	events, err := q.DB.ListOpenMergeIntents(ctx, "")
	if err != nil {
		return err
	}
	var first error
	for i := 0; i < len(events); {
		entity := events[i].Entity
		j := i + 1
		for j < len(events) && events[j].Entity == entity {
			j++
		}
		cardID := strings.TrimPrefix(entity, "card:")
		for _, intent := range openMergeIntentsFromEvents(events[i:j]) {
			if skip != nil && skip(MergeLockKey(intent.Repo, intent.Branch)) {
				continue
			}
			if err := q.reconcileOne(ctx, cardID, intent); err != nil && first == nil {
				first = err
			}
		}
		i = j
	}
	return first
}

func (q *Service) openMergeIntents(ctx context.Context, cardID string) ([]mergeIntentPayload, error) {
	events, err := q.DB.ListOpenMergeIntents(ctx, cardID)
	if err != nil {
		return nil, err
	}
	return openMergeIntentsFromEvents(events), nil
}

func openMergeIntentsFromEvents(events []model.Event) []mergeIntentPayload {
	open := map[string]mergeIntentPayload{}
	var order []string
	for _, ev := range events {
		var p mergeIntentPayload
		if json.Unmarshal(ev.Data, &p) != nil || strings.TrimSpace(p.OperationID) == "" {
			continue
		}
		if _, exists := open[p.OperationID]; !exists {
			order = append(order, p.OperationID)
		}
		open[p.OperationID] = p
	}
	out := make([]mergeIntentPayload, 0, len(open))
	for _, id := range order {
		if p, ok := open[id]; ok {
			out = append(out, p)
		}
	}
	return out
}

// verifyProposedOnRef reports whether proposedSHA is confirmed present on the
// observed ref (true, nil), confirmed absent (false, nil), or currently
// unverifiable due to a Git read or ancestor-check error (false, err).
func verifyProposedOnRef(ctx context.Context, repo, ref, expectedOldSHA, proposedSHA, observedSHA string, refErr error) (bool, error) {
	if proposedSHA == "" || proposedSHA == expectedOldSHA {
		return false, nil
	}
	if refErr != nil {
		if gitRefMissing(ctx, repo, ref) {
			return false, nil
		}
		return false, refErr
	}
	if observedSHA == expectedOldSHA {
		return false, nil
	}
	if observedSHA == proposedSHA {
		return true, nil
	}
	return gitIsAncestor(ctx, repo, proposedSHA, observedSHA)
}

// gitRefMissing reports whether ref is confirmed absent in a readable Git
// repository. When Git cannot verify absence (unreadable repo, corrupt ref,
// bad/missing target object for an existing ref, or context cancellation),
// it returns false so callers keep retrying instead of closing the intent.
func gitRefMissing(ctx context.Context, repo, ref string) bool {
	if ctx.Err() != nil {
		return false
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false
	}
	out, err := gitCombined(ctx, repo, "show-ref", "--exists", "--", ref)
	if ctx.Err() != nil || err == nil {
		return false
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	switch exitErr.ExitCode() {
	case 2:
		return true
	case 129:
		if !strings.Contains(string(out), "exists") {
			return false
		}
		out, err = gitCombined(ctx, repo, "show-ref", "--verify", "--quiet", "--", ref)
		if ctx.Err() != nil || err == nil {
			return false
		}
		var verifyExit *exec.ExitError
		return errors.As(err, &verifyExit) && verifyExit.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0
	default:
		return false
	}
}

// gitIsAncestor distinguishes a confirmed non-ancestor (git exit code 1 ->
// false, nil) from an inability to verify (other exit codes, exec/IO errors,
// or context cancellation -> false, err).
func gitIsAncestor(ctx context.Context, repo, old, next string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !harvest.IsCommitID(old) || !harvest.IsCommitID(next) {
		return false, fmt.Errorf("git merge-base --is-ancestor: invalid commit id %q -> %q", old, next)
	}
	_, err := gitOut(ctx, repo, "merge-base", "--is-ancestor", old, next)
	if err == nil {
		if cerr := ctx.Err(); cerr != nil {
			return false, cerr
		}
		return true, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return false, cerr
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func (q *Service) reconcileOne(ctx context.Context, cardID string, intent mergeIntentPayload) error {
	mu := q.mutex(intent.Repo, intent.Branch)
	mu.Lock()
	defer mu.Unlock()

	refSHA, refErr := gitOut(ctx, intent.Repo, "rev-parse", "--verify", "--quiet", intent.Ref+"^{commit}")
	proposedOnRef, verifyErr := verifyProposedOnRef(ctx, intent.Repo, intent.Ref, intent.ExpectedOldSHA, intent.ProposedSHA, refSHA, refErr)

	var finalized *model.Card
	var autoCompleted bool
	err := q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		stillOpen, err := q.openMergeIntents(ctx, cardID)
		if err != nil {
			return err
		}
		found := false
		for _, p := range stillOpen {
			if p.OperationID == intent.OperationID {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
		fresh, err := q.DB.GetCard(ctx, cardID)
		if err != nil {
			return err
		}
		if refErr == nil && refSHA == intent.ProposedSHA && fresh.Status == model.CardMergeQueued {
			if err := q.markMergedTx(ctx, &fresh, mergeSuccessPayload{
				OperationID:    intent.OperationID,
				ExpectedOldSHA: intent.ExpectedOldSHA,
				CandidateSHA:   intent.CandidateSHA,
				ProposedSHA:    intent.ProposedSHA,
				Ref:            intent.Ref,
			}); err != nil {
				return err
			}
			cp := fresh
			finalized = &cp
			autoCompleted = true
			return nil
		}
		// Keep a canceled card's merge_intent open when Git cannot currently
		// confirm whether the proposed commit landed, so a later recovery can
		// still raise the canceled-but-merged alert once Git is readable.
		if fresh.Status == model.CardCanceled && verifyErr != nil {
			return fmt.Errorf("reconcile %s (%s): verify canceled merge on %s: %w", fresh.ID, intent.OperationID, intent.Ref, verifyErr)
		}
		status := "reconciliation_required"
		reason := "ref_mismatch_or_card_changed"
		if refErr != nil {
			reason = refErr.Error()
		} else if refSHA == intent.ExpectedOldSHA {
			status = "aborted"
			reason = "ref_unchanged_before_crash"
		} else if refSHA == intent.ProposedSHA && fresh.Status != model.CardMergeQueued {
			reason = "card_status_changed_after_ref_update"
		} else if refSHA != intent.ProposedSHA {
			reason = "branch_advanced_externally"
		}
		if err := q.appendMergeReconciled(ctx, fresh.ID, mergeReconciledPayload{
			OperationID:    intent.OperationID,
			Status:         status,
			Reason:         reason,
			ExpectedOldSHA: intent.ExpectedOldSHA,
			ProposedSHA:    intent.ProposedSHA,
			ObservedSHA:    refSHA,
			CardStatus:     string(fresh.Status),
			Ref:            intent.Ref,
			Branch:         intent.Branch,
		}); err != nil {
			return err
		}
		if status == "reconciliation_required" && fresh.Status == model.CardMergeQueued {
			fresh.Status = model.CardNeedsInput
			fresh.WaitReason = "merge_reconciliation_required: " + reason
			return q.DB.UpdateCard(ctx, &fresh)
		}
		// The ref already contains the card commit (either directly or as an
		// ancestor after later advances). Ask once; do not revert it.
		if fresh.Status == model.CardCanceled && proposedOnRef {
			return q.noteCanceledOnIntegration(ctx, fresh, intent.Branch, intent.ProposedSHA)
		}
		return nil
	})
	if err != nil || !autoCompleted || finalized == nil {
		return err
	}
	if err := q.cleanupAfterMerge(ctx, finalized, intent.OperationID); err != nil {
		return err
	}
	return q.closePredecessors(ctx, finalized)
}

func (q *Service) appendMergeReconciled(ctx context.Context, cardID string, p mergeReconciledPayload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return q.DB.AppendEvent(ctx, &model.Event{
		Entity: "card:" + cardID,
		Type:   eventMergeReconciled,
		TS:     time.Now().UTC(),
		Data:   data,
	})
}

func (q *Service) cleanupAfterMerge(ctx context.Context, card *model.Card, opID string) error {
	if err := q.removeWorktrees(ctx, card); err != nil {
		_ = q.appendMergeReconciled(ctx, card.ID, mergeReconciledPayload{
			OperationID: opID,
			Status:      "cleanup_pending",
			Reason:      err.Error(),
		})
		return err
	}
	if opID != "" {
		_ = q.appendMergeReconciled(ctx, card.ID, mergeReconciledPayload{
			OperationID: opID,
			Status:      "cleanup_completed",
		})
	}
	return nil
}

// Enqueue marks the card merge_queued. A card already queued or merged stays put.
func (q *Service) Enqueue(ctx context.Context, cardID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	card, err := q.DB.GetCard(ctx, cardID)
	if err != nil {
		return err
	}
	if card.Status == model.CardMergeQueued || card.Status == model.CardMerged {
		return nil
	}
	card.Status = model.CardMergeQueued
	card.WaitReason = ""
	return q.DB.UpdateCard(ctx, &card)
}

// ActiveCard returns the card ID currently running pre-commit merge work for
// (lockKey, objectiveID), or "" when none is active.
func (q *Service) ActiveCard(lockKey, objectiveID string) string {
	v, ok := q.activeCards.Load(lockKey)
	if !ok {
		return ""
	}
	active, ok := v.(activeMergeCard)
	if !ok || active.objID != objectiveID {
		return ""
	}
	return active.cardID
}

// HasPendingWork reports whether objectiveID currently has merge work that
// Step can advance (a runnable queued card that is not dependency-held or in
// merge backoff, an approved isolated card not blocked by pending card or
// budget questions, or an unclosed merged repair/rebase chain). It does not
// acquire the branch mutex or run external commands.
func (q *Service) HasPendingWork(ctx context.Context, objectiveID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cards, err := q.DB.ListStepCards(ctx, objectiveID)
	if err != nil {
		return false, err
	}
	var (
		hasQueued     bool
		budgetChecked bool
		budgetPending bool
	)
	for i := range cards {
		if cards[i].Status == model.CardMergeQueued {
			hasQueued = true
			continue
		}
		if cards[i].Status != model.CardNeedsInput || cards[i].WaitReason != persistentMergeWaitReason {
			continue
		}
		payload, ok, err := q.latestIsolatePayload(ctx, cards[i].ID)
		if err != nil {
			return false, err
		}
		if !ok || strings.TrimSpace(payload.QuestionID) == "" {
			continue
		}
		ans, answered, err := q.questionAnswered(ctx, payload.QuestionID)
		if err != nil {
			return false, err
		}
		if !answered || ans != "approve" {
			continue
		}
		if other, err := q.DB.FindPendingCardQuestion(ctx, cards[i].ID); err != nil {
			return false, err
		} else if other != nil {
			continue
		}
		if !budgetChecked {
			budgetPending, err = q.hasPendingBudgetQuestion(ctx, objectiveID)
			if err != nil {
				return false, err
			}
			budgetChecked = true
		}
		if !budgetPending {
			return true, nil
		}
	}
	if hasQueued {
		byID := make(map[string]model.Card, len(cards))
		for i := range cards {
			byID[cards[i].ID] = cards[i]
		}
		held := q.heldMergeSet(ctx, cards, byID)
		for i := range cards {
			if cards[i].Status != model.CardMergeQueued {
				continue
			}
			if cardDependsOnHeld(ctx, q.DB, cards[i], byID, held) {
				continue
			}
			active, err := q.mergeBackoffActive(ctx, cards[i].ID)
			if err != nil {
				return false, err
			}
			if active {
				continue
			}
			return true, nil
		}
	}
	return q.interruptedTail(ctx, cards) != nil, nil
}

// Step merges the oldest queued card of one objective.
// Calls targeting the same repo and integration branch serialize; calls on
// different repo/branch pairs run independently.
func (q *Service) Step(ctx context.Context, objectiveID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lockRepo := "obj:" + objectiveID
	lockBranch := ""
	if obj, err := q.DB.GetObjective(ctx, objectiveID); err == nil {
		lockBranch = obj.IntegrationBranch
		if proj, perr := q.DB.GetProject(ctx, obj.Project); perr == nil && strings.TrimSpace(proj.RepoPath) != "" {
			lockRepo = proj.RepoPath
		}
	}
	mu := q.mutex(lockRepo, lockBranch)
	mu.Lock()
	defer mu.Unlock()
	cards, err := q.DB.ListStepCards(ctx, objectiveID)
	if err != nil {
		return err
	}
	if err := q.resumeApprovedIsolatedCards(ctx, cards); err != nil {
		return err
	}
	// A tail needs only IDs, kinds, statuses and dependencies. Load whole
	// cards only when there is work to merge, including a fresh approval.
	if !slices.ContainsFunc(cards, func(c model.Card) bool { return c.Status == model.CardMergeQueued }) {
		if tail := q.interruptedTail(ctx, cards); tail != nil {
			return q.closePredecessors(ctx, tail)
		}
		return nil
	}
	cards, err = q.DB.ListCards(ctx, objectiveID)
	if err != nil {
		return err
	}
	byID := make(map[string]model.Card, len(cards))
	for i := range cards {
		byID[cards[i].ID] = cards[i]
	}
	// Check execution dependencies and outstanding repair/rebase chains
	// before merging any queued card, regardless of its position in the queue.
	held := q.heldMergeSet(ctx, cards, byID)
	var blocked error
	for i := range cards {
		if cards[i].Status != model.CardMergeQueued {
			continue
		}
		if cardDependsOnHeld(ctx, q.DB, cards[i], byID, held) {
			continue
		}
		active, err := q.mergeBackoffActive(ctx, cards[i].ID)
		if err != nil {
			return err
		}
		if active {
			continue
		}
		err = q.mergeOne(ctx, &cards[i])
		var isolated *isolatedMergeError
		if errors.As(err, &isolated) {
			if blocked == nil {
				blocked = err
			}
			continue
		}
		if err != nil {
			return err
		}
		return nil
	}
	// A closeout that stopped after the tail was marked merged may still have
	// queued dependents waiting on its unclosed predecessor. When no queued
	// card could advance, finish closing the merged repair/rebase chain so
	// dependents can proceed next.
	if tail := q.interruptedTail(ctx, cards); tail != nil {
		return q.closePredecessors(ctx, tail)
	}
	return blocked
}

func (q *Service) mergeOne(ctx context.Context, card *model.Card) error {
	obj, err := q.DB.GetObjective(ctx, card.Objective)
	if err != nil {
		return err
	}
	project, err := q.DB.GetProject(ctx, obj.Project)
	if err != nil {
		return err
	}
	repo := project.RepoPath
	branch := obj.IntegrationBranch
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(branch) == "" {
		return fmt.Errorf("merge: objective %s has no repo or integration branch", obj.ID)
	}
	cfg := loop.LoadConfig(q.DB.Home())
	if cfg.BlockedReviewRecovery {
		held, err := q.holdBlockedReview(ctx, card)
		if err != nil {
			return err
		}
		if held {
			return nil
		}
	}
	root, err := q.rootID(ctx, card)
	if err != nil {
		return err
	}
	cardBranch := CardBranch(obj.ID, root)
	boundPass, hasBoundPass, err := q.boundPassForMerge(ctx, repo, card)
	if err != nil {
		return err
	}
	candidateSHA, shaErr := gitOut(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+cardBranch+"^{commit}")
	if hasBoundPass {
		if shaErr != nil || candidateSHA != boundPass.ReviewedHead {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return q.rejectStaleMerge(ctx, card, boundPass, candidateSHA)
		}
		if q.afterReviewCheck != nil {
			q.afterReviewCheck(card.ID, candidateSHA)
		}
	} else if shaErr != nil || candidateSHA == "" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return q.notePersistentMergeError(ctx, card, fmt.Errorf("merge %s: resolve card branch %s: %w", card.ID, cardBranch, shaErr), "", "")
	}
	mergeTarget := candidateSHA
	oldHead, err := gitOut(ctx, repo, "rev-parse", branch)
	if err != nil {
		return err
	}
	scratchRoot := roots.Load(q.DB.Home()).EffectiveScratch(project.ScratchDir)
	tmp, cleanup, err := roots.PrepareAttemptScratch(scratchRoot, "merge")
	if err != nil {
		return err
	}
	defer cleanup()
	scratch := tmp
	if tmp == "" {
		tmp, err = os.MkdirTemp("", "cardex-merge-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
	}
	lockKey := MergeLockKey(repo, branch)
	active := activeMergeCard{objID: obj.ID, cardID: card.ID}
	q.activeCards.Store(lockKey, active)
	defer q.activeCards.CompareAndDelete(lockKey, active)

	wt := filepath.Join(tmp, "wt")
	if _, err := gitOut(ctx, repo, "worktree", "add", "--detach", wt, oldHead); err != nil {
		return err
	}
	defer func() {
		_, _ = gitOut(context.WithoutCancel(ctx), repo, "worktree", "remove", "--force", wt)
	}()

	mergeOut, mergeErr := gitCombined(ctx, wt, mergeArgs(mergeTarget)...)
	if mergeErr != nil {
		q.activeCards.CompareAndDelete(lockKey, active)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		report, uerr := conflictReport(ctx, wt)
		if uerr == nil && report != "" {
			_, _ = gitOut(ctx, wt, "merge", "--abort")
			return q.failCard(ctx, card, model.KindRebase, "rb-", report)
		}
		return q.notePersistentMergeError(ctx, card, fmt.Errorf("merge %s: %w: %s", card.ID, mergeErr, strings.TrimSpace(string(mergeOut))), wt, tmp)
	}
	preparedSHA, err := gitOut(ctx, wt, "rev-parse", "HEAD")
	if err != nil {
		q.activeCards.CompareAndDelete(lockKey, active)
		if ctx.Err() != nil {
			return err
		}
		cause := fmt.Errorf("merge %s: resolve HEAD after merge: %w", card.ID, err)
		return q.notePersistentMergeError(ctx, card, cause, wt, tmp)
	}
	// deduplicate_appended_test is off unless config.json sets it. An old or
	// empty config keeps the appended project test.
	dedup := cfg.DeduplicateAppendedTest
	out, failed := runMergeChecks(ctx, wt, card.Acceptance, project.TestCmd, scratch, dedup)
	q.activeCards.CompareAndDelete(lockKey, active)
	if failed {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if model.IsInvalidAcceptanceExcerpt(out) {
			return q.holdInvalidAcceptance(ctx, card, out)
		}
		return q.failCard(ctx, card, model.KindRepair, "rp-", out)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if q.afterMergeChecks != nil {
		q.afterMergeChecks(card.ID)
	}
	newHead, err := gitOut(ctx, wt, "rev-parse", "HEAD")
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		cause := fmt.Errorf("merge %s: resolve HEAD after merge checks: %w", card.ID, err)
		return q.notePersistentMergeError(ctx, card, cause, wt, tmp)
	}
	if newHead != preparedSHA {
		cause := fmt.Errorf("merge %s: HEAD changed during merge checks (%s -> %s)", card.ID, preparedSHA, newHead)
		fingerprint := fmt.Sprintf("merge %s: HEAD changed during merge checks", card.ID)
		return q.notePersistentMergeErrorWithFingerprint(ctx, card, cause, fingerprint)
	}
	opID := newMergeOperationID()
	ref := "refs/heads/" + branch
	if newHead != oldHead {
		// Step 1: commit merge_intent independently before touching Git refs.
		intent := mergeIntentPayload{
			OperationID:    opID,
			CardID:         card.ID,
			ObjectiveID:    obj.ID,
			Repo:           repo,
			Branch:         branch,
			Ref:            ref,
			ExpectedOldSHA: oldHead,
			CandidateSHA:   candidateSHA,
			ProposedSHA:    newHead,
		}
		aborted := false
		if err := q.DB.WithTopLevelWriteTx(ctx, func(ctx context.Context) error {
			fresh, err := q.DB.GetCard(ctx, card.ID)
			if err != nil {
				return err
			}
			if fresh.Status != model.CardMergeQueued {
				aborted = true
				return nil
			}
			data, err := json.Marshal(intent)
			if err != nil {
				return err
			}
			return q.DB.AppendEvent(ctx, &model.Event{
				Entity: "card:" + fresh.ID,
				Type:   eventMergeIntent,
				TS:     time.Now().UTC(),
				Data:   data,
			})
		}); err != nil {
			return err
		}
		if aborted {
			return nil
		}
		if q.beforeUpdateRef != nil {
			if err := q.beforeUpdateRef(card.ID, opID); err != nil {
				return err
			}
		}
		// Step 2: run single CAS update-ref outside any SQLite transaction.
		if _, err := gitOut(ctx, repo, "update-ref", ref, newHead, oldHead); err != nil {
			observed, revErr := gitOut(ctx, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
			proposedOnRef, verifyErr := verifyProposedOnRef(ctx, repo, ref, oldHead, newHead, observed, revErr)
			status := "reconciliation_required"
			if revErr == nil && observed == oldHead {
				status = "aborted"
			}
			_ = q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
				fresh, ferr := q.DB.GetCard(ctx, card.ID)
				if ferr != nil {
					return ferr
				}
				if fresh.Status == model.CardCanceled && verifyErr != nil {
					return nil
				}
				if aerr := q.appendMergeReconciled(ctx, fresh.ID, mergeReconciledPayload{
					OperationID:    opID,
					Status:         status,
					Reason:         err.Error(),
					ExpectedOldSHA: oldHead,
					ProposedSHA:    newHead,
					ObservedSHA:    observed,
					CardStatus:     string(fresh.Status),
					Ref:            ref,
					Branch:         branch,
				}); aerr != nil {
					return aerr
				}
				if status == "reconciliation_required" && fresh.Status == model.CardMergeQueued {
					fresh.Status = model.CardNeedsInput
					fresh.WaitReason = "merge_reconciliation_required: " + err.Error()
					return q.DB.UpdateCard(ctx, &fresh)
				}
				if fresh.Status == model.CardCanceled && proposedOnRef {
					return q.noteCanceledOnIntegration(ctx, fresh, branch, newHead)
				}
				return nil
			})
			return err
		}
		if q.afterUpdateRef != nil {
			if err := q.afterUpdateRef(card.ID, opID); err != nil {
				return err
			}
		}
	}
	// Step 3: short write tx finalizes CardMerged + merge_success ONLY when
	// card.Status is still CardMergeQueued. Never resurrect a canceled card.
	var fresh model.Card
	var merged bool
	if err := q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		var err error
		fresh, err = q.DB.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		if fresh.Status == model.CardMergeQueued {
			if err := q.markMergedTx(ctx, &fresh, mergeSuccessPayload{
				OperationID:    opID,
				ExpectedOldSHA: oldHead,
				CandidateSHA:   candidateSHA,
				ProposedSHA:    newHead,
				Ref:            ref,
			}); err != nil {
				return err
			}
			merged = true
			return nil
		}
		if fresh.Status == model.CardMerged {
			return nil
		}
		// When newHead == oldHead, no commit was added and update-ref never ran.
		// Leave a canceled/changed card alone without raising a false alert.
		if newHead == oldHead {
			return nil
		}
		observedSHA := newHead
		if fresh.Status == model.CardCanceled {
			// The ref may have moved externally since update-ref succeeded.
			var refErr error
			observedSHA, refErr = gitOut(ctx, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
			proposedOnRef, verifyErr := verifyProposedOnRef(ctx, repo, ref, oldHead, newHead, observedSHA, refErr)
			if verifyErr != nil {
				return fmt.Errorf("finalize %s (%s): verify canceled merge on %s: %w", fresh.ID, opID, ref, verifyErr)
			}
			if proposedOnRef {
				if err := q.noteCanceledOnIntegration(ctx, fresh, branch, newHead); err != nil {
					return err
				}
			}
		}
		return q.appendMergeReconciled(ctx, fresh.ID, mergeReconciledPayload{
			OperationID:    opID,
			Status:         "reconciliation_required",
			Reason:         "card_status_changed_during_merge",
			ExpectedOldSHA: oldHead,
			ProposedSHA:    newHead,
			ObservedSHA:    observedSHA,
			CardStatus:     string(fresh.Status),
			Ref:            ref,
			Branch:         branch,
		})
	}); err != nil {
		return err
	}
	if !merged {
		return nil
	}
	// Step 4: clean up worktrees AFTER DB commit.
	if err := q.cleanupAfterMerge(ctx, &fresh, opID); err != nil {
		return err
	}
	return q.closePredecessors(ctx, &fresh)
}

type boundReviewPass struct {
	ReviewCardID    string
	ReviewAttemptID string
	ReviewedHead    string
}

type mergeVerdictReceipt struct {
	ReviewCardID      string `json:"review_card_id"`
	ReviewAttemptID   string `json:"review_attempt_id"`
	Verdict           string `json:"verdict"`
	ReviewedHead      string `json:"reviewed_head"`
	VerdictCoordinate *struct {
		Status string `json:"status"`
		Base   string `json:"base"`
		Head   string `json:"head"`
	} `json:"verdict_coordinate"`
}

// boundPassForMerge returns the bound reviewed head when card entered the
// merge queue via a bound pass verdict. It prefers the reviewer attempt's
// recorded checkout commit over author evidence coordinates so re-reviews
// without fresh evidence stay pinned and stale evidence cannot trap a valid
// pass. Explicit skip-review cards, repair/rebase chains, and legacy unbound
// passes keep their existing path.
func (q *Service) boundPassForMerge(ctx context.Context, repo string, card *model.Card) (boundReviewPass, bool, error) {
	if card.Kind == model.KindRepair || card.Kind == model.KindRebase {
		return boundReviewPass{}, false, nil
	}
	if strings.EqualFold(strings.TrimSpace(card.Review), string(model.ReviewOff)) {
		return boundReviewPass{}, false, nil
	}
	events, err := q.DB.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return boundReviewPass{}, false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Type == "review_skipped" || e.Type == model.EventBatchReviewDeferred {
			return boundReviewPass{}, false, nil
		}
		if e.Type != "review_verdict" {
			continue
		}
		var r mergeVerdictReceipt
		if json.Unmarshal(e.Data, &r) != nil || strings.TrimSpace(r.Verdict) != "pass" {
			return boundReviewPass{}, false, nil
		}
		if r.VerdictCoordinate == nil && strings.TrimSpace(r.ReviewedHead) == "" {
			return boundReviewPass{}, false, nil
		}
		reviewAttemptID := strings.TrimSpace(r.ReviewAttemptID)
		head := ""
		if reviewAttemptID != "" {
			if att, aerr := q.DB.GetAttempt(ctx, reviewAttemptID); aerr == nil {
				head = strings.TrimSpace(att.BaseCommit)
			}
		}
		if head == "" {
			if r.VerdictCoordinate != nil {
				if r.VerdictCoordinate.Status == "bound" {
					head = strings.TrimSpace(r.VerdictCoordinate.Head)
				}
			} else {
				head = strings.TrimSpace(r.ReviewedHead)
			}
		}
		if head == "" {
			return boundReviewPass{}, false, nil
		}
		if resolved, rerr := gitOut(ctx, repo, "rev-parse", "--verify", "--quiet", head+"^{commit}"); rerr == nil && resolved != "" {
			head = resolved
		}
		return boundReviewPass{
			ReviewCardID:    strings.TrimSpace(r.ReviewCardID),
			ReviewAttemptID: reviewAttemptID,
			ReviewedHead:    head,
		}, true, nil
	}
	return boundReviewPass{}, false, nil
}

func (q *Service) rejectStaleMerge(ctx context.Context, card *model.Card, pass boundReviewPass, candidateSHA string) error {
	return q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, err := q.DB.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		if fresh.Status != model.CardMergeQueued {
			return nil
		}
		requeued := false
		reviewActive := false
		if pass.ReviewCardID != "" {
			if rev, rerr := q.DB.GetCard(ctx, pass.ReviewCardID); rerr == nil && rev.Kind == model.KindReview {
				switch rev.Status {
				case model.CardDone, model.CardPaused:
					rev.Status = model.CardReady
					rev.WaitReason = ""
					if err := q.DB.UpdateCard(ctx, &rev); err != nil {
						return err
					}
					requeued = true
					reviewActive = true
				case model.CardReady, model.CardRunning:
					reviewActive = true
				}
			}
		}
		if reviewActive {
			fresh.Status = model.CardReviewing
			fresh.WaitReason = ""
		} else {
			fresh.Status = model.CardNeedsInput
			fresh.WaitReason = "review_stale_at_merge"
		}
		if err := q.DB.UpdateCard(ctx, &fresh); err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{
			"card":              fresh.ID,
			"review_card_id":    pass.ReviewCardID,
			"review_attempt_id": pass.ReviewAttemptID,
			"reviewed_head":     pass.ReviewedHead,
			"candidate":         candidateSHA,
			"requeued":          requeued,
		})
		if err != nil {
			return err
		}
		return q.DB.AppendEvent(ctx, &model.Event{
			Entity: "card:" + fresh.ID,
			Type:   "review_stale_at_merge",
			TS:     time.Now().UTC(),
			Data:   payload,
		})
	})
}

func isMergeHeldCard(card model.Card) bool {
	switch card.Status {
	case model.CardReady, model.CardWaiting, model.CardRunning, model.CardHarvesting,
		model.CardMergeQueued, model.CardNeedsInput, model.CardReviewing, model.CardPaused, model.CardFailed:
		return true
	default:
		return false
	}
}

func lookupCard(ctx context.Context, db *store.Store, byID map[string]model.Card, id string) (model.Card, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.Card{}, false
	}
	if c, ok := byID[id]; ok {
		return c, true
	}
	c, err := db.GetCard(ctx, id)
	if err != nil {
		return model.Card{}, false
	}
	byID[id] = c
	return c, true
}

func ownRepairChain(ctx context.Context, db *store.Store, card model.Card, byID map[string]model.Card) map[string]bool {
	chain := map[string]bool{card.ID: true}
	cur := card
	for (cur.Kind == model.KindRepair || cur.Kind == model.KindRebase) && len(cur.Deps) > 0 {
		nextID := strings.TrimSpace(cur.Deps[0])
		if nextID == "" || chain[nextID] {
			break
		}
		chain[nextID] = true
		parent, ok := lookupCard(ctx, db, byID, nextID)
		if !ok || (parent.Kind != model.KindRepair && parent.Kind != model.KindRebase) {
			break
		}
		cur = parent
	}
	return chain
}

func (q *Service) heldMergeSet(ctx context.Context, cards []model.Card, byID map[string]model.Card) map[string]bool {
	held := map[string]bool{}
	for _, card := range cards {
		if (card.Kind != model.KindRepair && card.Kind != model.KindRebase) || !isMergeHeldCard(card) {
			continue
		}
		for id := range ownRepairChain(ctx, q.DB, card, byID) {
			held[id] = true
		}
	}
	return held
}

func cardDependsOnHeld(ctx context.Context, db *store.Store, card model.Card, byID map[string]model.Card, held map[string]bool) bool {
	own := ownRepairChain(ctx, db, card, byID)
	pending := make([]model.Card, 0, len(own))
	for id := range own {
		if member, ok := lookupCard(ctx, db, byID, id); ok {
			pending = append(pending, member)
		}
	}
	visited := map[string]bool{}
	for len(pending) > 0 {
		owner := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, id := range owner.ExecutionDependencyIDs() {
			if own[id] {
				continue
			}
			dep, _ := lookupCard(ctx, db, byID, id)
			// Check each edge: different owners can have different strictness.
			if owner.DependencyBlocker(id, dep) != "" {
				return true
			}
			// Legacy cancellation satisfies this path, including its upstream.
			if dep.Status == model.CardCanceled {
				continue
			}
			if held[id] {
				return true
			}
			if !visited[id] {
				visited[id] = true
				pending = append(pending, dep)
			}
		}
	}
	return false
}

func (q *Service) isolateBackoff(streak int) time.Duration {
	base := loop.LoadConfig(q.DB.Home()).RetryBackoff
	if base <= 0 || streak <= 1 {
		return base
	}
	shift := streak - 1
	if shift > isolateBackoffCapShift {
		shift = isolateBackoffCapShift
	}
	return base << shift
}

func (q *Service) latestIsolatePayload(ctx context.Context, cardID string) (mergeIsolatePayload, bool, error) {
	events, err := q.DB.EntityEventSequence(ctx, "card:"+cardID)
	if err != nil {
		return mergeIsolatePayload{}, false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == eventMergeSuccess {
			return mergeIsolatePayload{}, false, nil
		}
		if events[i].Type != eventMergeIsolate {
			continue
		}
		var payload mergeIsolatePayload
		if json.Unmarshal(events[i].Data, &payload) != nil {
			return mergeIsolatePayload{}, false, nil
		}
		return payload, true, nil
	}
	return mergeIsolatePayload{}, false, nil
}

func (q *Service) questionAnswered(ctx context.Context, questionID string) (string, bool, error) {
	questionID = strings.TrimSpace(questionID)
	if questionID == "" {
		return "", false, nil
	}
	item, err := q.DB.GetQuestion(ctx, questionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	ans := strings.TrimSpace(item.Answer)
	return ans, ans != "", nil
}

func (q *Service) hasPendingBudgetQuestion(ctx context.Context, objectiveID string) (bool, error) {
	questions, err := q.DB.ListQuestions(ctx, objectiveID)
	if err != nil {
		return false, err
	}
	for _, other := range questions {
		if other.Kind == model.QuestionBudget && other.Scope == objectiveID && strings.TrimSpace(other.Answer) == "" {
			return true, nil
		}
	}
	return false, nil
}

func (q *Service) resumeApprovedIsolatedCards(ctx context.Context, cards []model.Card) error {
	for i := range cards {
		c := cards[i]
		if c.Status != model.CardNeedsInput || c.WaitReason != persistentMergeWaitReason {
			continue
		}
		payload, ok, err := q.latestIsolatePayload(ctx, c.ID)
		if err != nil {
			return err
		}
		if !ok || strings.TrimSpace(payload.QuestionID) == "" {
			continue
		}
		ans, answered, err := q.questionAnswered(ctx, payload.QuestionID)
		if err != nil {
			return err
		}
		if !answered || ans != "approve" {
			continue
		}
		if err := q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
			fresh, err := q.DB.GetCard(ctx, c.ID)
			if err != nil {
				return err
			}
			if fresh.Status != model.CardNeedsInput || fresh.WaitReason != persistentMergeWaitReason {
				return nil
			}
			ans, answered, err := q.questionAnswered(ctx, payload.QuestionID)
			if err != nil || !answered || ans != "approve" {
				return err
			}
			if other, err := q.DB.FindPendingCardQuestion(ctx, fresh.ID); err != nil {
				return err
			} else if other != nil {
				return nil
			}
			if budgetPending, err := q.hasPendingBudgetQuestion(ctx, fresh.Objective); err != nil {
				return err
			} else if budgetPending {
				return nil
			}
			fresh.Status = model.CardMergeQueued
			fresh.WaitReason = ""
			fresh.WaitQuestionID = ""
			if err := q.DB.UpdateCard(ctx, &fresh); err != nil {
				return err
			}
			cards[i] = fresh
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (q *Service) mergeBackoffActive(ctx context.Context, cardID string) (bool, error) {
	payload, ok, err := q.latestIsolatePayload(ctx, cardID)
	if err != nil || !ok || strings.TrimSpace(payload.Until) == "" {
		return false, err
	}
	if strings.TrimSpace(payload.QuestionID) != "" {
		_, answered, err := q.questionAnswered(ctx, payload.QuestionID)
		if err != nil {
			return false, err
		}
		if answered {
			return false, nil
		}
	}
	until, err := time.Parse(time.RFC3339Nano, payload.Until)
	if err != nil {
		return false, nil
	}
	return until.After(time.Now().UTC()), nil
}

type fingerprintReplacement struct {
	old  string
	repl string
}

func worktreeGitDir(wt string) string {
	if strings.TrimSpace(wt) == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	dir, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return ""
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(wt, dir)
	}
	return filepath.Clean(dir)
}

func mergeErrorFingerprint(raw, wt, tmp string) string {
	var reps []fingerprintReplacement
	seen := map[string]bool{}
	addPath := func(path, repl string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		candidates := []string{path, filepath.Clean(path)}
		if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != "" {
			candidates = append(candidates, resolved, filepath.Clean(resolved))
		}
		for _, c := range candidates {
			for _, variant := range []string{c, filepath.ToSlash(c)} {
				if variant == "" || seen[variant] {
					continue
				}
				seen[variant] = true
				reps = append(reps, fingerprintReplacement{old: variant, repl: repl})
			}
		}
	}
	addPath(wt, "<merge-worktree>")
	addPath(tmp, "<merge-tmp>")
	if gd := worktreeGitDir(wt); gd != "" {
		addPath(gd, "<merge-gitdir>")
	}
	if tmp != "" {
		if base := filepath.Base(filepath.Clean(tmp)); strings.HasPrefix(base, "cardex-merge-") && !seen[base] {
			seen[base] = true
			reps = append(reps, fingerprintReplacement{old: base, repl: "<merge-tmp>"})
		}
	}
	sort.SliceStable(reps, func(i, j int) bool {
		return len(reps[i].old) > len(reps[j].old)
	})
	normalized := raw
	for _, r := range reps {
		normalized = strings.ReplaceAll(normalized, r.old, r.repl)
	}
	return textclip.TruncateHead(normalized, 4000)
}

func (q *Service) isolateStreak(ctx context.Context, cardID, fingerprint string) (int, string, error) {
	payload, ok, err := q.latestIsolatePayload(ctx, cardID)
	if err != nil || !ok {
		return 0, "", err
	}
	if payload.Fingerprint != fingerprint || payload.Count < 0 {
		return 0, "", nil
	}
	existingQID := ""
	if qid := strings.TrimSpace(payload.QuestionID); qid != "" {
		item, err := q.DB.GetQuestion(ctx, qid)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return 0, "", err
			}
		} else {
			if strings.TrimSpace(item.Answer) != "" {
				return 0, "", nil
			}
			if item.ScopeKind == "card" && item.Scope == cardID {
				existingQID = item.ID
			}
		}
	}
	return payload.Count, existingQID, nil
}

// notePersistentMergeError counts one identical non-conflict failure.
// Repeated hits wait out a bounded backoff. The third moves the card to
// needs_input and opens one question. The caller still receives
// isolatedMergeError so Step can merge an independent later card.
func (q *Service) notePersistentMergeError(ctx context.Context, card *model.Card, cause error, wt, tmp string) error {
	raw := strings.TrimSpace(cause.Error())
	return q.notePersistentMergeErrorWithFingerprint(ctx, card, cause, mergeErrorFingerprint(raw, wt, tmp))
}

func (q *Service) notePersistentMergeErrorWithFingerprint(ctx context.Context, card *model.Card, cause error, fingerprint string) error {
	raw := strings.TrimSpace(cause.Error())
	detail := textclip.TruncateHead(raw, 4000)
	fingerprint = textclip.TruncateHead(strings.TrimSpace(fingerprint), 4000)
	if fingerprint == "" {
		fingerprint = detail
	}
	recorded := false
	err := q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, err := q.DB.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		if fresh.Status != model.CardMergeQueued {
			return nil
		}
		streak, existingQID, err := q.isolateStreak(ctx, fresh.ID, fingerprint)
		if err != nil {
			return err
		}
		streak++
		var questionID string
		if streak >= persistentMergeFailureLimit {
			if existingQID != "" {
				questionID = existingQID
			} else {
				text := fmt.Sprintf("persistent merge error on card %s: %s", fresh.ID, detail)
				questionID, err = q.ensureCardQuestion(ctx, fresh, text, true)
				if err != nil {
					return err
				}
			}
		}
		until := time.Now().UTC().Add(q.isolateBackoff(streak))
		body, err := json.Marshal(mergeIsolatePayload{
			Fingerprint: fingerprint,
			Detail:      detail,
			Count:       streak,
			Until:       until.Format(time.RFC3339Nano),
			QuestionID:  questionID,
		})
		if err != nil {
			return err
		}
		if err := q.DB.AppendEvent(ctx, &model.Event{
			Entity: "card:" + fresh.ID,
			Type:   eventMergeIsolate,
			TS:     time.Now().UTC(),
			Data:   body,
		}); err != nil {
			return err
		}
		recorded = true
		if streak < persistentMergeFailureLimit {
			return nil
		}
		// Leave WaitQuestionID empty so question answer <id> approve does not
		// send an already-reviewed merge_queued card back to ready via
		// resumeApprovedCardQuestion; Step resumes approved cards to merge_queued.
		fresh.Status = model.CardNeedsInput
		fresh.WaitReason = persistentMergeWaitReason
		fresh.WaitQuestionID = ""
		return q.DB.UpdateCard(ctx, &fresh)
	})
	if err != nil {
		return err
	}
	if !recorded {
		return nil
	}
	return &isolatedMergeError{err: cause}
}

// noteCanceledOnIntegration asks once when a canceled card's commit is already
// on the integration branch. It uses objective scope so scheduler delivery does
// not suppress the alert as a finished/canceled card question, and never moves
// the ref.
func (q *Service) noteCanceledOnIntegration(ctx context.Context, card model.Card, branch, sha string) error {
	if card.Status != model.CardCanceled {
		return nil
	}
	sha = strings.TrimSpace(sha)
	branch = strings.TrimSpace(branch)
	if sha == "" {
		return nil
	}
	text := fmt.Sprintf("canceled card %s is on integration branch %s at %s; canceled work was not reverted", card.ID, branch, sha)
	_, err := q.ensureQuestion(ctx, card.Objective, card.Objective, "objective", text, nil, false)
	return err
}

// ensureCardQuestion returns an existing card question with the same text.
// unansweredOnly ignores an answered question so a later failure can ask again.
func (q *Service) ensureCardQuestion(ctx context.Context, card model.Card, text string, unansweredOnly bool) (string, error) {
	return q.ensureQuestion(ctx, card.Objective, card.ID, "card", text, []string{"approve", "reject"}, unansweredOnly)
}

func (q *Service) ensureQuestion(ctx context.Context, objective, scope, scopeKind, text string, options []string, unansweredOnly bool) (string, error) {
	questions, err := q.DB.ListQuestions(ctx, objective)
	if err != nil {
		return "", err
	}
	for _, item := range questions {
		if item.Scope != scope || item.ScopeKind != scopeKind || item.Text != text {
			continue
		}
		if unansweredOnly && strings.TrimSpace(item.Answer) != "" {
			continue
		}
		return item.ID, nil
	}
	question := model.Question{
		Objective: objective,
		Scope:     scope,
		ScopeKind: scopeKind,
		Kind:      model.QuestionCustom,
		Text:      text,
		Options:   options,
	}
	if err := q.DB.CreateQuestion(ctx, &question); err != nil {
		return "", err
	}
	return question.ID, nil
}

// markMerged records one new transition to merged. An already merged card is unchanged.
func (q *Service) markMerged(ctx context.Context, card *model.Card) error {
	return q.markMergedTx(ctx, card, mergeSuccessPayload{})
}

func (q *Service) markMergedTx(ctx context.Context, card *model.Card, p mergeSuccessPayload) error {
	if card.Status == model.CardMerged {
		return nil
	}
	card.Status = model.CardMerged
	card.WaitReason = ""
	if err := q.DB.UpdateCard(ctx, card); err != nil {
		return err
	}
	data := []byte(`{}`)
	if p.OperationID != "" || p.CandidateSHA != "" || p.ProposedSHA != "" {
		var err error
		data, err = json.Marshal(p)
		if err != nil {
			return err
		}
	}
	return q.DB.AppendEvent(ctx, &model.Event{
		Entity: "card:" + card.ID,
		Type:   eventMergeSuccess,
		TS:     time.Now().UTC(),
		Data:   data,
	})
}

// rootID is the card whose branch the repair chain continues. Deps point at
// the immediate predecessor, so a repair of a repair walks back to the original.
func (q *Service) rootID(ctx context.Context, card *model.Card) (string, error) {
	cur := *card
	seen := map[string]bool{}
	for (cur.Kind == model.KindRepair || cur.Kind == model.KindRebase) && len(cur.Deps) > 0 {
		next := strings.TrimSpace(cur.Deps[0])
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		parent, err := q.DB.GetCard(ctx, next)
		if err != nil {
			return "", err
		}
		if parent.Kind != model.KindRepair && parent.Kind != model.KindRebase {
			return parent.ID, nil
		}
		cur = parent
	}
	return cur.ID, nil
}

// closePredecessors marks every completed repair/rebase predecessor, and the
// original card, merged, and removes their worktrees. An already merged card
// still has its leftover worktree removed. An ordinary unfinished dependency
// is left alone. A second call changes nothing.
func (q *Service) closePredecessors(ctx context.Context, card *model.Card) error {
	if card.Kind != model.KindRepair && card.Kind != model.KindRebase {
		return nil
	}
	if err := q.removeWorktrees(ctx, card); err != nil {
		return err
	}
	cur := *card
	seen := map[string]bool{card.ID: true}
	for len(cur.Deps) > 0 {
		id := strings.TrimSpace(cur.Deps[0])
		if id == "" || seen[id] {
			return nil
		}
		seen[id] = true
		if q.beforeClosePredecessor != nil {
			q.beforeClosePredecessor(id)
		}
		var parent model.Card
		var shouldContinue bool
		err := q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
			fresh, err := q.DB.GetCard(ctx, id)
			if err != nil {
				return err
			}
			if !chainCompletedForChild(fresh, cur) {
				return nil
			}
			if fresh.Status != model.CardMerged {
				if err := q.markMergedTx(ctx, &fresh, mergeSuccessPayload{}); err != nil {
					return err
				}
			}
			parent = fresh
			shouldContinue = true
			return nil
		})
		if err != nil {
			return err
		}
		if !shouldContinue {
			return nil
		}
		if err := q.removeWorktrees(ctx, &parent); err != nil {
			return err
		}
		if parent.Kind != model.KindRepair && parent.Kind != model.KindRebase {
			return nil
		}
		cur = parent
	}
	return nil
}

// interruptedTail is a merged repair or rebase whose chain is not closed and
// which no later repair still points at. Step uses it when no queued card can
// advance.
func (q *Service) interruptedTail(ctx context.Context, cards []model.Card) *model.Card {
	referenced := map[string]bool{}
	for _, c := range cards {
		if c.Kind != model.KindRepair && c.Kind != model.KindRebase {
			continue
		}
		if len(c.Deps) == 0 {
			continue
		}
		referenced[strings.TrimSpace(c.Deps[0])] = true
	}
	for i := range cards {
		c := cards[i]
		if c.Status != model.CardMerged || (c.Kind != model.KindRepair && c.Kind != model.KindRebase) {
			continue
		}
		if referenced[c.ID] {
			continue
		}
		if q.chainNeedsClose(ctx, &c) {
			return &cards[i]
		}
	}
	return nil
}

func (q *Service) chainNeedsClose(ctx context.Context, card *model.Card) bool {
	if q.worktreeLeft(ctx, card.ID) {
		return true
	}
	cur := *card
	seen := map[string]bool{card.ID: true}
	for len(cur.Deps) > 0 {
		id := strings.TrimSpace(cur.Deps[0])
		if id == "" || seen[id] {
			return false
		}
		seen[id] = true
		parent, err := q.DB.GetCard(ctx, id)
		if err != nil {
			return true
		}
		if !chainCompletedForChild(parent, cur) {
			return false
		}
		if parent.Status != model.CardMerged || q.worktreeLeft(ctx, parent.ID) {
			return true
		}
		if parent.Kind != model.KindRepair && parent.Kind != model.KindRebase {
			return false
		}
		cur = parent
	}
	return false
}

func (q *Service) worktreeLeft(ctx context.Context, cardID string) bool {
	attempts, err := q.DB.ListAttempts(ctx, cardID)
	if err != nil {
		return true
	}
	for _, attempt := range attempts {
		path := strings.TrimSpace(attempt.Worktree)
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func chainCompletedForChild(parent, child model.Card) bool {
	switch parent.Status {
	case model.CardMerged:
		return true
	case model.CardWaiting:
		return strings.TrimSpace(parent.WaitReason) == string(child.Kind)+" "+child.ID
	default:
		return false
	}
}

// CardBranch is the branch a card's attempts commit to.
func CardBranch(objectiveID, cardID string) string {
	return "cardex/" + objectiveID + "/c/" + cardID
}

func mergeArgs(branch string) []string {
	return []string{
		"-c", "user.name=cardex",
		"-c", "user.email=cardex@cardex.invalid",
		"-c", "commit.gpgsign=false",
		"merge", "--no-edit", branch,
	}
}

func (q *Service) holdInvalidAcceptance(ctx context.Context, card *model.Card, detail string) error {
	detail = strings.TrimSpace(detail)
	if q.beforeHoldInvalidAcceptance != nil {
		q.beforeHoldInvalidAcceptance(card.ID)
	}
	return q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, err := q.DB.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		if fresh.Status != model.CardMergeQueued {
			return nil
		}
		fresh.Status = model.CardNeedsInput
		fresh.WaitReason = detail
		if err := q.DB.UpdateCard(ctx, &fresh); err != nil {
			return err
		}
		*card = fresh
		return nil
	})
}

func (q *Service) failCard(ctx context.Context, card *model.Card, kind model.CardKind, prefix, detail string) error {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		detail = string(kind) + " failed"
	}
	return q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		follow, err := q.mergeFollow(ctx, *card, kind, prefix, detail)
		if err != nil {
			return err
		}
		if kind == model.KindRepair || kind == model.KindRebase {
			streak, err := q.unchangedRepairStreak(ctx, *card)
			if err != nil {
				return err
			}
			limit := mergeReworkLimit(q.DB.Home())
			if streak >= limit {
				return q.DB.StopUnchangedMergeRepair(ctx, follow, limit)
			}
		}
		return q.DB.EnsureMergeRepairFollow(ctx, follow)
	})
}

func (q *Service) mergeFollow(ctx context.Context, card model.Card, kind model.CardKind, prefix, detail string) (model.Card, error) {
	root, err := q.rootID(ctx, &card)
	if err != nil {
		return model.Card{}, err
	}
	events, err := q.DB.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return model.Card{}, err
	}
	return model.Card{
		ID:         prefix + card.ID,
		Objective:  card.Objective,
		Node:       card.Node,
		Kind:       kind,
		Title:      string(kind) + " " + card.Title,
		Body:       detail,
		Tier:       model.TierT2,
		Status:     model.CardReady,
		Deps:       []string{card.ID},
		Base:       CardBranch(card.Objective, root),
		Acceptance: append([]string(nil), card.Acceptance...),
		ReworkNote: detail,
		Channel:    route.CardUserChannel(card, events),
	}, nil
}

func mergeReworkLimit(home string) int {
	limit := loop.LoadConfig(home).ReworkLimit
	if limit <= 0 {
		return 2
	}
	return limit
}

// unchangedRepairStreak counts only executed repair or rebase cards whose
// latest ended attempt has two equal, non-empty commits. Test names and
// card-local rework counts are deliberately irrelevant. An approved stop is
// the new watermark. The walk stays inside one follow kind so a repair streak
// does not absorb a rebase, and a rebase streak does not absorb a repair.
func (q *Service) unchangedRepairStreak(ctx context.Context, card model.Card) (int, error) {
	if card.Kind != model.KindRepair && card.Kind != model.KindRebase {
		return 0, nil
	}
	questions, err := q.DB.ListQuestions(ctx, card.Objective)
	if err != nil {
		return 0, err
	}
	approved := map[string]bool{}
	for _, item := range questions {
		if item.Objective == card.Objective && item.Answer == "approve" && store.IsUnchangedMergeRepairQuestion(item) {
			approved[item.Scope] = true
		}
	}
	streak := 0
	seen := map[string]bool{}
	cur := card
	for cur.Kind == card.Kind && !seen[cur.ID] {
		seen[cur.ID] = true
		if approved[cur.ID] {
			break
		}
		attempts, err := q.DB.ListAttempts(ctx, cur.ID)
		if err != nil {
			return 0, err
		}
		if latest, ok := latestEndedAttempt(attempts); ok {
			if repairMadeProgress(latest) {
				break
			}
			streak++
		}
		if len(cur.Deps) == 0 || strings.TrimSpace(cur.Deps[0]) == "" {
			break
		}
		parent, err := q.DB.GetCard(ctx, strings.TrimSpace(cur.Deps[0]))
		if err != nil {
			return 0, err
		}
		if parent.Kind != card.Kind {
			break
		}
		cur = parent
	}
	return streak, nil
}

func latestEndedAttempt(attempts []model.Attempt) (model.Attempt, bool) {
	var latest model.Attempt
	found := false
	for _, attempt := range attempts {
		if attempt.EndedAt.IsZero() && attempt.Exit == nil && attempt.Outcome == "" {
			continue
		}
		if !found || attempt.Index > latest.Index ||
			(attempt.Index == latest.Index && attempt.EndedAt.After(latest.EndedAt)) ||
			(attempt.Index == latest.Index && attempt.EndedAt.Equal(latest.EndedAt) && attempt.ID > latest.ID) {
			latest = attempt
			found = true
		}
	}
	return latest, found
}

func repairMadeProgress(attempt model.Attempt) bool {
	base := strings.TrimSpace(attempt.BaseCommit)
	head := strings.TrimSpace(attempt.HeadCommit)
	return base != "" && head != "" && base != head
}

func unstartedMergeRepair(attempts []model.Attempt) bool {
	for _, attempt := range attempts {
		if strings.TrimSpace(attempt.HeadCommit) != "" {
			return false
		}
		if _, ok := latestEndedAttempt([]model.Attempt{attempt}); ok {
			return false
		}
	}
	return true
}

func mergeFollowPrefix(kind model.CardKind) string {
	if kind == model.KindRebase {
		return "rb-"
	}
	return "rp-"
}

// HoldLegacyReadyTail applies the same budget before launching an old ready
// descendant. Existing cards and attempts stay in place; only the tail is held.
func HoldLegacyReadyTail(ctx context.Context, db *store.Store, card *model.Card) (bool, error) {
	if card == nil || (card.Kind != model.KindRepair && card.Kind != model.KindRebase) || card.Status != model.CardReady {
		return false, nil
	}
	q := New(db)
	held := false
	err := db.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, err := db.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		if (fresh.Kind != model.KindRepair && fresh.Kind != model.KindRebase) || fresh.Status != model.CardReady {
			return nil
		}
		attempts, err := db.ListAttempts(ctx, fresh.ID)
		if err != nil {
			return err
		}
		if !unstartedMergeRepair(attempts) {
			return nil
		}
		streak, err := q.unchangedRepairStreak(ctx, fresh)
		if err != nil {
			return err
		}
		limit := mergeReworkLimit(db.Home())
		if streak < limit {
			return nil
		}
		detail := strings.TrimSpace(fresh.ReworkNote)
		if detail == "" {
			detail = strings.TrimSpace(fresh.Body)
		}
		if detail == "" {
			detail = store.UnchangedMergeRepairReason(limit)
		}
		follow, err := q.mergeFollow(ctx, fresh, fresh.Kind, mergeFollowPrefix(fresh.Kind), detail)
		if err != nil {
			return err
		}
		if err := db.StopUnchangedMergeRepair(ctx, follow, limit); err != nil {
			return err
		}
		held = true
		*card, err = db.GetCard(ctx, fresh.ID)
		return err
	})
	return held, err
}

func (q *Service) removeWorktrees(ctx context.Context, card *model.Card) error {
	attempts, err := q.DB.ListAttempts(ctx, card.ID)
	if err != nil {
		return err
	}
	var git workspace.Git
	for _, attempt := range attempts {
		path := strings.TrimSpace(attempt.Worktree)
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if err := git.Remove(ctx, path); err != nil {
			var stale *workspace.StaleWorktreeError
			if !errors.As(err, &stale) {
				return err
			}
			// The merge already landed. An orphan left by an earlier failed
			// removal must not block the card forever; record it once per
			// card and leave the directory for a person.
			q.noteOrphan(ctx, card, stale)
		}
	}
	return nil
}

func (q *Service) noteOrphan(ctx context.Context, card *model.Card, stale *workspace.StaleWorktreeError) {
	data, _ := json.Marshal(map[string]string{"worktree": stale.Path, "gitdir": stale.Gitdir})
	_ = q.DB.AppendEvent(ctx, &model.Event{
		Entity: "card:" + card.ID,
		Type:   "worktree_orphaned",
		TS:     time.Now().UTC(),
		Data:   data,
	})
}

const (
	conflictFilesHeader     = "conflict_files:"
	maxConflictFiles        = 64
	maxConflictPathBytes    = 512
	maxConflictHunkBytes    = 8 << 10
	conflictHunksTruncated  = "(conflict hunks truncated)\n"
	conflictFilesOmittedFmt = "(+%d more conflict files omitted)\n"
)

func boundConflictFiles(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] || len(name) > maxConflictPathBytes {
			continue
		}
		if strings.ContainsAny(name, "\x00\n\r") {
			continue
		}
		seen[name] = true
		out = append(out, name)
		if len(out) == maxConflictFiles {
			break
		}
	}
	return out
}

func formatConflictFiles(names []string, omitted int) string {
	var b strings.Builder
	b.WriteString(conflictFilesHeader)
	b.WriteByte('\n')
	for _, name := range names {
		fmt.Fprintf(&b, "- %s\n", name)
	}
	if omitted > 0 {
		fmt.Fprintf(&b, conflictFilesOmittedFmt, omitted)
	}
	return b.String()
}

func conflictReport(ctx context.Context, dir string) (string, error) {
	raw, err := gitOut(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return "", err
	}
	all := splitLines(raw)
	names := boundConflictFiles(all)
	if len(names) == 0 {
		return "", nil
	}
	omitted := 0
	if len(all) > len(names) {
		omitted = len(all) - len(names)
	}
	var b strings.Builder
	b.WriteString(formatConflictFiles(names, omitted))
	hunkBudget := maxConflictHunkBytes
	truncated := false
	for _, name := range names {
		fmt.Fprintf(&b, "file: %s\n", name)
		body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			fmt.Fprintf(&b, "unreadable: %s\n", err)
			continue
		}
		hunks := conflictHunks(string(body))
		if hunks == "" {
			b.WriteString("(no conflict markers)\n")
			continue
		}
		if truncated || hunkBudget <= 0 {
			truncated = true
			continue
		}
		if len(hunks) > hunkBudget {
			hunks = textclip.TruncateHead(hunks, hunkBudget)
			if !strings.HasSuffix(hunks, "\n") {
				hunks += "\n"
			}
			truncated = true
		}
		b.WriteString(hunks)
		if !strings.HasSuffix(hunks, "\n") {
			b.WriteByte('\n')
		}
		hunkBudget -= len(hunks)
	}
	if truncated {
		b.WriteString(conflictHunksTruncated)
	}
	return b.String(), nil
}

func conflictHunks(body string) string {
	var b strings.Builder
	lines := strings.Split(body, "\n")
	on := false
	for _, line := range lines {
		if strings.HasPrefix(line, "<<<<<<<") {
			on = true
		}
		if on {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if strings.HasPrefix(line, ">>>>>>>") {
			on = false
		}
	}
	return b.String()
}

// defaultMergeCheckTimeout matches harvest's acceptance budget. The scheduler
// tick context has no deadline, so merge checks carry their own.
const defaultMergeCheckTimeout = 10 * time.Minute

type mergeCheckBudgetKey struct{}

// withMergeCheckBudget overrides the merge-check budget for this context.
// A missing or non-positive value keeps the ten-minute default. A parent
// deadline still wins when it is sooner. Production ticks do not set it.
func withMergeCheckBudget(ctx context.Context, d time.Duration) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, mergeCheckBudgetKey{}, d)
}

func mergeCheckBudget(ctx context.Context) time.Duration {
	if ctx != nil {
		if d, ok := ctx.Value(mergeCheckBudgetKey{}).(time.Duration); ok && d > 0 {
			return d
		}
	}
	return defaultMergeCheckTimeout
}

func mergeCheckContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := mergeCheckBudget(ctx)
	if dl, ok := ctx.Deadline(); ok {
		if remain := time.Until(dl); remain < timeout {
			timeout = remain
		}
	}
	if timeout < 0 {
		timeout = 0
	}
	return context.WithTimeout(ctx, timeout)
}

func mergeCheckStopLine(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "merge check timed out"
	}
	return "merge check canceled"
}

func runChecks(ctx context.Context, dir string, acceptance []string, testCmd, scratch string) (string, bool) {
	return runMergeChecks(ctx, dir, acceptance, testCmd, scratch, false)
}

func runMergeChecks(ctx context.Context, dir string, acceptance []string, testCmd, scratch string, dedup bool) (string, bool) {
	if err := model.ValidateAcceptance(acceptance); err != nil {
		return err.Error(), true
	}
	actx, cancel := mergeCheckContext(ctx)
	defer cancel()
	var buf bytes.Buffer
	for _, command := range effectiveMergeChecks(acceptance, testCmd, dedup) {
		out, err := runMergeCheckCommand(actx, dir, command, scratch)
		fmt.Fprintf(&buf, "$ %s\n%s", command, out)
		// A command that exits, including one that prints its own timeout, is
		// not a host deadline. Only the check context being done is. Deadline
		// and cancellation are both failures: neither may merge the card.
		if actx.Err() != nil {
			if err != nil {
				fmt.Fprintf(&buf, "exit: %v\n", err)
			}
			fmt.Fprintf(&buf, "%s\n", mergeCheckStopLine(actx.Err()))
			return buf.String(), true
		}
		if err != nil {
			fmt.Fprintf(&buf, "exit: %v\n", err)
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && model.IsMissingFirstCommand127(command, dir, exitErr.ExitCode(), out) {
				first := model.FirstAcceptanceToken(command)
				return fmt.Sprintf("%s %q: command %q not found (exit 127)\n%s",
					model.InvalidAcceptanceMarker, command, first, buf.String()), true
			}
			return buf.String(), true
		}
	}
	if actx.Err() != nil {
		fmt.Fprintf(&buf, "%s\n", mergeCheckStopLine(actx.Err()))
		return buf.String(), true
	}
	return buf.String(), false
}

func runMergeCheckCommand(ctx context.Context, dir, command, scratch string) ([]byte, error) {
	cmd := proc.Shell(ctx, command)
	cmd.Dir = dir
	cmd.Env = append(proc.AcceptanceEnv(proc.CompatibleChildEnv(ctx, os.Environ())), "GIT_TERMINAL_PROMPT=0")
	if scratch != "" {
		cmd.Env = roots.ApplyTempEnv(cmd.Env, scratch)
	}
	proc.NewGroup(cmd)
	cmd.WaitDelay = time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return host.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
	}
	var out bytes.Buffer
	err := host.RunAcceptanceCommand(cmd, &out)
	return out.Bytes(), err
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitCombined(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func gitCombined(ctx context.Context, dir string, args ...string) ([]byte, error) {
	env := append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=cardex",
		"GIT_AUTHOR_EMAIL=cardex@cardex.invalid",
		"GIT_COMMITTER_NAME=cardex",
		"GIT_COMMITTER_EMAIL=cardex@cardex.invalid",
	)
	cmd := proc.Git(ctx, env, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return out, nil
}

func splitLines(raw string) []string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}
