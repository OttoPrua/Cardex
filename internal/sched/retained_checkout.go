package sched

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

const retainedCheckoutWaitPrefix = "retry paused: verify the original branch tip and manually release its retained worktree checkout"

type retainedCheckoutRetry struct {
	branch        string
	attempt       model.Attempt
	event         string
	repo          string
	base          string
	matchesTarget bool
	legacyCold    bool // Old pre-row failure; only creation of a new ref is allowed.
}

func (retry retainedCheckoutRetry) waitReason(project model.Project) string {
	// Keep the original receipt binding, even if configuration is pointed at
	// another clone and later restored. Do not expose local paths in prose.
	key := fmt.Sprintf("%q %q %q %q %q %q %q", project.ID, retry.branch, retry.attempt.ID,
		retry.attempt.Worktree, retry.event, retry.repo, retry.base)
	return fmt.Sprintf("%s [%x]", retainedCheckoutWaitPrefix, sha256.Sum256([]byte(key)))
}

func (retry retainedCheckoutRetry) check(ctx context.Context, project model.Project) error {
	if !retry.matchesTarget {
		return workspace.ErrRetainedCheckoutBlocked
	}
	return (workspace.Git{}).CheckBoundRetainedRetry(ctx, project.RepoPath, retry.branch, retry.base, retry.repo)
}

// Select the latest recorded launch before inspecting the mutable workspace
// target. A changed review subject cannot erase a retained branch binding.
func latestFailedRetainedAttempt(attempts []model.Attempt) retainedCheckoutRetry {
	var retry retainedCheckoutRetry
	index, count := -1, 0
	for _, attempt := range attempts {
		if attempt.Index < index {
			continue
		}
		if attempt.Index > index {
			index, count, retry = attempt.Index, 0, retainedCheckoutRetry{}
		}
		count++
		if retry.branch == "" && attempt.Outcome == model.OutcomeLaunchFailed && attempt.Branch != "" {
			retry = retainedCheckoutRetry{branch: attempt.Branch, attempt: attempt}
		}
	}
	if count != 1 {
		retry.attempt = model.Attempt{}
	}
	return retry
}

func (r *Runner) retainedRetryTarget(ctx context.Context, db *store.Store, card model.Card, project model.Project, attempts []model.Attempt) (retainedCheckoutRetry, error) {
	if card.StrictDeps {
		return retainedCheckoutRetry{}, nil
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return retainedCheckoutRetry{}, err
	}
	var newestStart, newestEnd time.Time
	for _, a := range attempts {
		if a.StartedAt.After(newestStart) {
			newestStart = a.StartedAt
		}
		if a.EndedAt.After(newestEnd) {
			newestEnd = a.EndedAt
		}
	}
	var preRow, boundEvent model.Event
	var bound *model.RetainedCheckoutReceipt
	ambiguous := false
	for _, ev := range events {
		if ev.Type != model.EventLaunchFailed || !ev.TS.After(newestStart) || ev.TS.Before(newestEnd) {
			continue
		}
		var data struct {
			Card, Attempt, Step string
			Checkout            *model.RetainedCheckoutReceipt `json:"retained_checkout"`
		}
		if json.Unmarshal(ev.Data, &data) != nil || data.Card != card.ID || data.Attempt != "" ||
			(data.Step != launchStepWorktree && data.Step != launchStepPrompt) {
			continue
		}
		preRow = ev
		if data.Checkout != nil && data.Checkout.Repository != "" && data.Checkout.Branch != "" && data.Checkout.Tip != "" {
			if bound == nil {
				boundEvent, bound = ev, data.Checkout
			} else if bound.Repository != data.Checkout.Repository || bound.Branch != data.Checkout.Branch ||
				bound.Tip != data.Checkout.Tip {
				ambiguous = true
			}
		}
	}
	retry := latestFailedRetainedAttempt(attempts)
	if preRow.ID == "" && retry.branch == "" {
		return retry, nil
	}
	wsCard, wsObj, _, _, _, err := r.workspaceTarget(ctx, db, card, card.Objective)
	if err != nil {
		return retainedCheckoutRetry{}, err
	}
	target := cardBranchName(wsObj, wsCard)
	if retry.branch != "" {
		retry.matchesTarget = retry.branch == target
		if retry.attempt.ID == "" {
			return retry, nil // Ambiguous latest rows never authorize release.
		}
		checkout, _, err := db.AttemptCheckoutReceipt(ctx, retry.attempt)
		if err != nil {
			return retainedCheckoutRetry{}, err
		}
		if checkout != nil && checkout.Branch == retry.branch && checkout.Tip == retry.attempt.BaseCommit {
			retry.repo, retry.base = checkout.Repository, checkout.Tip
		}
		return retry, nil // Later pre-row diagnostics do not replace row custody.
	}
	if bound != nil {
		retry = retainedCheckoutRetry{branch: bound.Branch, event: boundEvent.ID, matchesTarget: target == bound.Branch}
		if !ambiguous {
			retry.repo, retry.base = bound.Repository, bound.Tip
		}
		return retry, nil
	}
	// No exact binding has ever been available in this preparation sequence.
	// Never derive one from the currently configured repo. Only a first-ever
	// unbound failure with no target ref may attempt creation of a new ref.
	if len(attempts) != 0 || gitRefExists(ctx, project.RepoPath, "refs/heads/"+target) ||
		strings.HasPrefix(card.WaitReason, retainedCheckoutWaitPrefix+" [") {
		return retainedCheckoutRetry{branch: target, event: preRow.ID}, nil
	}
	return retainedCheckoutRetry{event: preRow.ID, legacyCold: true}, nil
}

// writeRetainedCheckoutWait must not park or release a superseded card, route,
// project, or attempt. It never writes an attempt, failure, or usage record.
func writeRetainedCheckoutWait(ctx context.Context, db *store.Store, before model.Card, obj model.Objective, project model.Project, attempts []model.Attempt, reason string) (model.Card, bool, error) {
	after := before
	after.Status, after.WaitReason = model.CardReady, ""
	if reason != "" {
		after.Status, after.WaitReason = model.CardWaiting, reason
	}
	if reflect.DeepEqual(before, after) {
		return before, false, nil
	}
	var changed bool
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		current, err := db.GetCard(tx, before.ID)
		if err != nil || !reflect.DeepEqual(current, before) {
			return err
		}
		currentObj, err := db.GetObjective(tx, before.Objective)
		if err != nil || !reflect.DeepEqual(currentObj, obj) {
			return err
		}
		currentProject, err := db.GetProject(tx, obj.Project)
		if err != nil || !reflect.DeepEqual(currentProject, project) {
			return err
		}
		currentAttempts, err := db.ListAttempts(tx, before.ID)
		if err != nil || !reflect.DeepEqual(currentAttempts, attempts) {
			return err
		}
		for _, attempt := range currentAttempts {
			if attemptOpen(attempt) {
				return nil
			}
		}
		if err := db.UpdateCard(tx, &after); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return after, changed && err == nil, err
}

func (r *Runner) parkRetainedCheckout(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, project model.Project, attempts []model.Attempt, retry retainedCheckoutRetry) error {
	_, changed, err := writeRetainedCheckoutWait(ctx, db, card, obj, project, attempts, retry.waitReason(project))
	if changed {
		reportServeEvent(ctx, "transition state=retained_checkout_wait")
	}
	return err
}

// Retained waits are not launch candidates. A read-only proof can make them
// ready again, including backlog cards which still have to pass fill routing.
func (r *Runner) releaseRetainedCheckoutWaits(ctx context.Context, db *store.Store, cards []model.Card, objs map[string]model.Objective) error {
	for i, card := range cards {
		if card.Status != model.CardWaiting || !strings.HasPrefix(card.WaitReason, retainedCheckoutWaitPrefix+" [") {
			continue
		}
		obj, ok := objs[card.Objective]
		if !ok || (obj.Status != model.ObjectiveActive && obj.Status != model.ObjectiveDoneCandidate) {
			continue
		}
		project, err := db.GetProject(ctx, obj.Project)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		attempts, err := db.ListAttempts(ctx, card.ID)
		if err != nil {
			return err
		}
		retry, err := r.retainedRetryTarget(ctx, db, card, project, attempts)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			var missing missingReviewSubjectError
			if errors.As(err, &missing) {
				continue
			}
			return err
		}
		if retry.branch == "" || card.WaitReason != retry.waitReason(project) {
			continue // the original retry target is no longer verifiable
		}
		if err := retry.check(ctx, project); err != nil {
			if errors.Is(err, workspace.ErrRetainedCheckoutBlocked) {
				continue
			}
			return err
		}
		after, changed, err := writeRetainedCheckoutWait(ctx, db, card, obj, project, attempts, "")
		if err != nil {
			return err
		}
		if changed {
			cards[i] = after
			reportServeEvent(ctx, "transition state=retained_checkout_released")
		}
	}
	return nil
}

// Prepared retry waits keep their original open attempt and may resume only
// via a fresh read-only proof followed by ordinary dispatch.
func releasePreparedRetainedWaits(ctx context.Context, db *store.Store, cards []model.Card, attempts []model.Attempt) error {
	open := make(map[string]model.Attempt)
	for _, a := range attempts {
		if a.PID == 0 && attemptOpen(a) {
			open[a.Card] = a
		}
	}
	for i, c := range cards {
		if c.Status != model.CardWaiting || c.WaitReason != model.PreparedRetainedCheckoutWait {
			continue
		}
		a, ok := open[c.ID]
		if !ok {
			continue
		}
		released, err := db.GuardPreparedRetainedRetry(ctx, a, true)
		if err != nil {
			return err
		}
		if released {
			cards[i].Status, cards[i].WaitReason = model.CardReady, ""
			reportServeEvent(ctx, "transition state=retained_checkout_prepared_released")
		}
	}
	return nil
}

// generatedRetainedClaimWait recognizes the conflict record emitted by the
// ordinary claims check, not arbitrary waiting text used by other workflows.
func generatedRetainedClaimWait(c model.Card) bool {
	if c.Status != model.CardWaiting || c.WaitQuestionID != "" {
		return false
	}
	rest, ok := strings.CutPrefix(c.WaitReason, "被卡 ")
	owner, path, split := strings.Cut(rest, " 占用 ")
	return ok && split && strings.TrimSpace(owner) != "" && strings.TrimSpace(path) != ""
}
