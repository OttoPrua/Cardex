package loop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

const (
	comparisonGitEntryEvent       = model.EventOptionalGitEntry
	comparisonGitEntryClosedEvent = model.EventOptionalGitEntryClosed
)

var errPendingComparisonGitEntry = errors.New("optional completion has an unresolved Git entry; reconcile the local refs before reuse")

type comparisonGitEntry struct {
	Token      string                  `json:"entry_id"`
	Question   string                  `json:"question_id"`
	Acceptance comparisonAcceptancePin `json:"acceptance"`
	Primary    string                  `json:"primary_ref"`
	Before     string                  `json:"primary_before"`
}

func (e comparisonGitEntry) valid() bool {
	return len(e.Token) == 64 && exactComparisonOID(e.Token) && e.Question != "" && e.Acceptance.Valid() &&
		(e.Primary == "refs/heads/main" || e.Primary == "refs/heads/master") && exactComparisonOID(e.Before)
}

// openComparisonEntry recognizes a persisted mutation boundary. A restarted
// worker can read this historical fence but cannot prove if a Git write ran.
// New manual-only builds never retry or close an unresolved entry.
func (s *snap) openComparisonEntry(ctx context.Context, db *store.Store) (comparisonGitEntry, bool) {
	entity := "objective:" + s.obj.ID
	if !s.hasEvent(entity, comparisonGitEntryEvent) && !s.hasEvent(entity, comparisonGitEntryClosedEvent) {
		return comparisonGitEntry{}, false
	}
	events, err := db.OptionalCompletionEventSequence(ctx, s.obj.ID)
	if err != nil {
		return comparisonGitEntry{}, true
	}
	entries := map[string]comparisonGitEntry{}
	seen := map[string]bool{}
	found := false
	for _, ev := range events {
		switch ev.Type {
		case comparisonGitEntryEvent:
			found = true
			var e comparisonGitEntry
			if !model.UniqueHistoricalJSON(ev.Data) || json.Unmarshal(ev.Data, &e) != nil || !e.valid() || seen[e.Token] {
				return comparisonGitEntry{}, true
			}
			seen[e.Token] = true
			entries[e.Token] = e
		case comparisonGitEntryClosedEvent:
			found = true
			var c struct {
				Token string `json:"entry_id"`
			}
			if !model.UniqueHistoricalJSON(ev.Data) || json.Unmarshal(ev.Data, &c) != nil ||
				len(c.Token) != 64 || !exactComparisonOID(c.Token) || entries[c.Token].Token == "" {
				return comparisonGitEntry{}, true
			}
			delete(entries, c.Token)
		}
	}
	if !found || len(entries) > 1 {
		return comparisonGitEntry{}, true
	}
	for _, e := range entries {
		return e, true
	}
	return comparisonGitEntry{}, false
}

func (s *snap) comparisonNeedsReconciliation(ctx context.Context, db *store.Store) bool {
	_, open := s.openComparisonEntry(ctx, db)
	return open || s.comparisonMergeUnknown()
}

func runOptionalComparisonCandidate(ctx context.Context, db *store.Store, obj model.Objective, automatic bool) error {
	events, err := db.OptionalCompletionEventSequence(ctx, obj.ID)
	if err != nil {
		return err
	}
	hint := snap{obj: obj, receipts: events}
	exemption, marked := hint.comparisonCompletionReceipt()
	if !marked {
		return nil
	}
	if exemption.Question == "" {
		if !model.OptionalReceiptRosterRegressed(obj.ID, events) {
			return nil
		}
		// A structurally attributable but shrinking history cannot grant
		// authority. Retire only its known old instructions under the
		// authoritative writer; unknown or repaired state cannot trigger it.
		return db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
			fresh, err := loadSnap(tx, db, obj.ID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if fresh.obj.Status != model.ObjectiveDoneCandidate || (automatic && fresh.obj.Mode != model.ModeAuto) ||
				!model.OptionalReceiptRosterRegressed(obj.ID, fresh.receipts) {
				return nil
			}
			_, err = db.RetireComparisonInstructions(tx, obj.ID, "")
			return err
		})
	}
	var st *step
	var pending *pendingComparisonRequalification
	var seqBefore []model.Event
	var scopeBefore string
	var snapBefore *snap
	home := db.Home()
	cfg := LoadConfig(home)
	projCfg := cfg.ObjectiveCompletionFor(obj.Project)
	err = db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		fresh, err := loadSnap(tx, db, obj.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		current, stillMarked := fresh.comparisonCompletionReceipt()
		if (automatic && fresh.obj.Mode != model.ModeAuto) || fresh.obj.Status != model.ObjectiveDoneCandidate ||
			!stillMarked || current.Question != exemption.Question {
			return nil
		}
		owned, err := db.OptionalParentOwnedBy(tx, current.Question, fresh.obj.ID)
		if err != nil || !owned {
			return err
		}
		st = &step{ctx: tx, db: db, home: home, cfg: cfg, snap: fresh, now: clockFrom(ctx), completionReserved: true, pendingComparisonTest: &pending}
		q, _, accepted := fresh.doneApproval()
		if q.ID != current.Question {
			// A previously pinned parent disappeared or lost its exact
			// native binding in this committed view, not merely a read
			// failure or an initial pending answer. Never reuse that ID.
			return st.invalidateComparisonApproval(current.Question, "exact_parent_missing_or_unbound")
		}
		if !accepted {
			advanced, err := db.PriorOptionalManualApproval(tx, fresh.obj.ID, current, fresh.receipts)
			if err != nil {
				return err
			}
			if advanced {
				return st.invalidateComparisonApproval(current.Question, "exact_parent_no_longer_affirmative")
			}
		}
		if fresh.comparisonMergeUnknown() {
			return nil
		}
		if _, open := fresh.openComparisonEntry(tx, db); open {
			if automatic {
				return errPendingComparisonGitEntry
			}
			return nil
		}
		if !accepted {
			return nil
		}
		if err := st.complete(); err != nil {
			return err
		}
		if pending != nil {
			seqBefore, err = db.OptionalCompletionEventSequence(tx, fresh.obj.ID)
			if err != nil {
				return err
			}
			snapBefore = fresh
			scopeBefore = completionScopeDigest(fresh, pending.pin.Ref, st.acceptanceScratch(), fresh.activeCompletionDispositions(), projCfg)
		}
		return nil
	})
	if err != nil || st == nil {
		return err
	}
	if pending != nil {
		// Execute isolated comparison checkout & acceptance commands OUTSIDE any SQLite write tx.
		accCtx, cancel := context.WithTimeout(ctx, projCfg.AcceptanceTimeout)
		runnerStep := &step{ctx: accCtx, db: db, home: home, cfg: cfg, snap: snapBefore, now: clockFrom(ctx)}
		outcome, runErr := runnerStep.testComparisonAcceptance(pending.pin)
		cancel()
		if runErr != nil {
			return runErr
		}
		// New short TopLevelWriteTx: re-verify sequence, graph, cards, deps, scope, and ref.
		var diag error
		err = db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
			fresh, err := loadSnap(tx, db, obj.ID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			current, stillMarked := fresh.comparisonCompletionReceipt()
			if (automatic && fresh.obj.Mode != model.ModeAuto) || fresh.obj.Status != model.ObjectiveDoneCandidate ||
				!stillMarked || current.Question != pending.approvalID {
				return nil
			}
			seqAfter, err := db.OptionalCompletionEventSequence(tx, fresh.obj.ID)
			if err != nil {
				return err
			}
			if !comparisonEventSequencesEqual(seqBefore, seqAfter) {
				return nil
			}
			owned, err := db.OptionalParentOwnedBy(tx, current.Question, fresh.obj.ID)
			if err != nil || !owned {
				return err
			}
			fst := &step{ctx: tx, db: db, home: home, cfg: cfg, snap: fresh, now: clockFrom(ctx), completionReserved: true}
			ready, excluded, err := fst.comparisonGraphReady(pending.custody)
			if err != nil || !ready {
				return err
			}
			fScopeDigest := completionScopeDigest(fresh, pending.pin.Ref, fst.acceptanceScratch(), fresh.activeCompletionDispositions(), projCfg)
			if fScopeDigest != scopeBefore {
				// Concurrent edit (e.g. deps change) invalidated this acceptance run.
				return nil
			}
			fScope, err := fst.storedComparisonScope()
			if err != nil {
				return err
			}
			fPin, fState := fst.currentComparisonAcceptance(fScope)
			if fState != comparisonRefExact || fPin != pending.pin {
				return nil
			}
			entity := "question:" + pending.approvalID
			switch outcome {
			case comparisonQualificationUnverified:
				err = fst.noteComparisonGitHeld(pending.approvalID, "acceptance_checkout_unverified", workspace.ErrOptionalRefProofAmbiguous)
			case comparisonQualificationRejected:
				err = fst.event(entity, comparisonAcceptanceRejected, pending.pin)
			case comparisonQualificationPassed:
				err = fst.openComparisonCandidate(pending.pin, excluded, pending.custody)
			}
			diag = fst.comparisonDiagnostic
			return err
		})
		if err != nil {
			return err
		}
		if automatic {
			return diag
		}
		return nil
	}
	if automatic {
		return st.comparisonDiagnostic // only after the journal write commits
	}
	return nil
}
