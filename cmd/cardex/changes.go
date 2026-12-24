package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

type changesView struct {
	Cursor           string           `json:"cursor"`
	Since            string           `json:"since,omitempty"`
	Counts           changesCounts    `json:"counts"`
	StatusChanges    []changesStatus  `json:"status_changes"`
	Blockers         []blockerRow     `json:"blockers"`
	PendingDecisions []changesPending `json:"pending_decisions"`
}

type changesCounts struct {
	StatusChanges    int `json:"status_changes"`
	Blockers         int `json:"blockers"`
	PendingDecisions int `json:"pending_decisions"`
	Cards            int `json:"cards"`
	PendingTotal     int `json:"pending_total"`
	BlockersTotal    int `json:"blockers_total"`
	PausedObjectives int `json:"paused_objectives"`
	PausedCards      int `json:"paused_cards"`
}

type changesStatus struct {
	ID        string           `json:"id"`
	Objective string           `json:"objective"`
	Status    model.CardStatus `json:"status"`
	ChangedAt string           `json:"changed_at,omitempty"`
}

type changesPending struct {
	ID        string             `json:"id"`
	Objective string             `json:"objective"`
	Kind      model.QuestionKind `json:"kind"`
	Scope     string             `json:"scope,omitempty"`
	Text      string             `json:"text"`
}

// changesCursorOverlap shifts the returned cursor slightly earlier than the
// pre-read snapshot timestamp so a concurrent SQLite WAL writer that stamps a
// card or event shortly before a poll and commits after the reader's snapshot
// is still returned on the next poll. Because cursors overlap recent writes,
// callers should deduplicate identical records across polls (for status
// records, use id and changed_at rather than id alone). This bounded window
// covers typical WAL commit latency rather than arbitrary multi-minute paused
// transactions.
const changesCursorOverlap = 5 * time.Second

func cmdChanges(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet(
		"changes",
		"list compact status changes, new blockers, pending decisions, and counts (returned cursors overlap recent writes to avoid skipping late WAL commits; deduplicate identical records, using id + changed_at for status changes)",
		"[--objective <id>] [--since <RFC3339>] [--cursor <cursor>] [--include-paused] --json",
		stdout,
		stderr,
	)
	objective := fs.String("objective", "", "only report this objective")
	sinceRaw := fs.String("since", "", "RFC3339 time; list changes strictly after it")
	cursorRaw := fs.String("cursor", "", "cursor from a previous changes query (inclusive lower bound; overlaps recent writes; deduplicate identical records, using id + changed_at for status changes)")
	includePaused := fs.Bool("include-paused", false, "include paused objectives and paused cards")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "changes [--objective <id>] [--since <RFC3339>] [--cursor <cursor>] [--include-paused] [--json]")
		return 2
	}
	if flagSeen(fs, "since") && flagSeen(fs, "cursor") {
		fmt.Fprintln(stderr, "use --since or --cursor, not both")
		return 2
	}
	var cutoff *time.Time
	if flagSeen(fs, "since") {
		parsed, err := parseChangesSince(*sinceRaw, "--since")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		cutoff = &parsed
	}
	if flagSeen(fs, "cursor") {
		parsed, err := parseChangesSince(*cursorRaw, "--cursor")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		cutoff = &parsed
	}
	dir, err := homePath(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := homeguard.Check(dir); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	dbPath := filepath.Join(dir, "cardex.db")
	info, statErr := os.Stat(dbPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			fmt.Fprintln(stderr, "changes: database does not exist")
			return 1
		}
		fmt.Fprintln(stderr, statErr)
		return 1
	}
	if !info.Mode().IsRegular() {
		fmt.Fprintln(stderr, "changes: database does not exist")
		return 1
	}
	queryAt := time.Now().UTC()
	var view changesView
	var readErr error
	err = store.Inspect(dbPath, func(db *store.Store) {
		view, readErr = loadChanges(db, *objective, cutoff, flagSeen(fs, "cursor"), *includePaused, queryAt)
	})
	if err != nil {
		fmt.Fprintln(stderr, changesReadMessage(err))
		return 1
	}
	if readErr != nil {
		fmt.Fprintln(stderr, changesReadMessage(readErr))
		return 1
	}
	if asJSON {
		return writeJSON(stdout, view)
	}
	writeChanges(stdout, view)
	return 0
}

func parseChangesSince(raw, flag string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("%s requires an RFC3339 time", flag)
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf("%s must be RFC3339, got %q", flag, raw)
}

func changesReadMessage(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, sql.ErrNoRows) || os.IsNotExist(err) {
		if errors.Is(err, sql.ErrNoRows) {
			return "changes: objective not found"
		}
		return "changes: database does not exist"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") || strings.Contains(msg, "schema_migrations") || strings.Contains(msg, "not a database") {
		return "changes: database schema cannot be queried: " + err.Error()
	}
	return err.Error()
}

func loadChanges(db *store.Store, objective string, cutoff *time.Time, inclusiveCutoff, includePaused bool, queryAt time.Time) (changesView, error) {
	matchesCutoff := changedAfter
	if inclusiveCutoff {
		matchesCutoff = changedAtOrAfter
	}
	view := changesView{
		Cursor:           formatCLITime(changesCursor(queryAt, cutoff)),
		StatusChanges:    []changesStatus{},
		Blockers:         []blockerRow{},
		PendingDecisions: []changesPending{},
	}
	if cutoff != nil {
		view.Since = formatCLITime(*cutoff)
	}
	err := db.WithTx(context.Background(), func(ctx context.Context) error {
		if _, err := db.SchemaVersion(ctx); err != nil {
			return err
		}
		objectives, err := db.ListObjectives(ctx, "")
		if err != nil {
			return err
		}
		byID := make(map[string]model.Objective, len(objectives))
		for _, item := range objectives {
			byID[item.ID] = item
		}
		if objective != "" {
			if _, ok := byID[objective]; !ok {
				return fmt.Errorf("objective %q not found", objective)
			}
		}
		revisions, err := db.ListCardRevisions(ctx, objective)
		if err != nil {
			return err
		}
		cards := make(map[string]store.CardRevision, len(revisions))
		for _, card := range revisions {
			cards[card.ID] = card
		}
		questions, err := db.ListQuestions(ctx, objective)
		if err != nil {
			return err
		}
		changed, err := changesQuestionTimes(ctx, db, questions)
		if err != nil {
			return err
		}
		claimed, err := db.OptionalManualClaimIDs(ctx)
		if err != nil {
			return err
		}
		blockers, _, err := collectBlockersFiltered(ctx, db, objective, true)
		if err != nil {
			return err
		}

		pausedObjectives := map[string]bool{}
		pausedCards := map[string]bool{}
		for _, item := range objectives {
			if objective != "" && item.ID != objective {
				continue
			}
			if item.Status == model.ObjectivePaused {
				pausedObjectives[item.ID] = true
			}
		}
		for _, card := range revisions {
			obj, ok := byID[card.Objective]
			if !ok || !objectiveListed(obj, objective) {
				continue
			}
			if card.Status == model.CardPaused {
				pausedCards[card.ID] = true
			}
			if !cardInScope(card, obj, includePaused) {
				continue
			}
			view.Counts.Cards++
			if cutoff != nil && !matchesCutoff(card.ChangedAt, *cutoff) {
				continue
			}
			view.StatusChanges = append(view.StatusChanges, changesStatus{
				ID: clipBriefText(card.ID), Objective: clipBriefText(card.Objective), Status: card.Status, ChangedAt: formatCLITime(card.ChangedAt),
			})
		}
		if !includePaused {
			view.Counts.PausedObjectives = len(pausedObjectives)
			view.Counts.PausedCards = len(pausedCards)
		}

		for _, blocker := range blockers {
			obj, ok := byID[blocker.Objective]
			if !ok || !objectiveListed(obj, objective) {
				continue
			}
			card := cards[blocker.ID]
			if !includePaused && (obj.Status == model.ObjectivePaused || card.Status == model.CardPaused || blocker.Status == model.CardPaused) {
				continue
			}
			view.Counts.BlockersTotal++
			if cutoff != nil && !matchesCutoff(card.ChangedAt, *cutoff) {
				continue
			}
			view.Blockers = append(view.Blockers, blocker)
		}

		for _, item := range questions {
			projected := item
			if item.Kind == model.QuestionManualIntegration || claimed[item.ID] {
				projected = loop.PresentManualQuestion(ctx, db, item)
			}
			if projected.Kind == model.QuestionManualIntegration &&
				(projected.Answer == model.OptionalManualHeld || projected.Answer == model.OptionalManualRetired) {
				continue
			}
			if strings.TrimSpace(projected.Answer) != "" {
				continue
			}
			obj, ok := byID[projected.Objective]
			if !ok || !objectiveListed(obj, objective) {
				continue
			}
			if !includePaused && obj.Status == model.ObjectivePaused {
				continue
			}
			if projected.ScopeKind == "card" || projected.ScopeKind == "" {
				if card, ok := cards[projected.Scope]; ok && !includePaused && card.Status == model.CardPaused {
					continue
				}
			}
			view.Counts.PendingTotal++
			at := changed[projected.ID]
			if cutoff != nil && !matchesCutoff(at, *cutoff) {
				continue
			}
			view.PendingDecisions = append(view.PendingDecisions, changesPending{
				ID: clipBriefText(projected.ID), Objective: clipBriefText(projected.Objective), Kind: projected.Kind,
				Scope: clipBriefText(projected.Scope), Text: clipBriefText(projected.Text),
			})
		}
		view.Counts.StatusChanges = len(view.StatusChanges)
		view.Counts.Blockers = len(view.Blockers)
		view.Counts.PendingDecisions = len(view.PendingDecisions)
		return nil
	})
	return view, err
}

func changesQuestionTimes(ctx context.Context, db *store.Store, items []model.Question) (map[string]time.Time, error) {
	out := make(map[string]time.Time, len(items))
	for _, item := range items {
		for _, delivery := range item.Deliveries {
			if delivery.At.After(out[item.ID]) {
				out[item.ID] = delivery.At
			}
		}
	}
	events, err := db.LatestQuestionEventTimes(ctx)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if at := events[item.ID]; at.After(out[item.ID]) {
			out[item.ID] = at
		}
	}
	return out, nil
}

func objectiveListed(obj model.Objective, filter string) bool {
	if filter != "" {
		return obj.ID == filter
	}
	return obj.Status != model.ObjectiveDone && obj.Status != model.ObjectiveCanceled
}

func cardInScope(card store.CardRevision, obj model.Objective, includePaused bool) bool {
	if !includePaused && (obj.Status == model.ObjectivePaused || card.Status == model.CardPaused) {
		return false
	}
	return true
}

func changesCursor(queryAt time.Time, cutoff *time.Time) time.Time {
	if queryAt.IsZero() {
		if cutoff != nil {
			return cutoff.UTC()
		}
		return time.Time{}
	}
	cursor := queryAt.UTC().Add(-changesCursorOverlap)
	// Clamp to cutoff so an explicit --since/--cursor (including a future
	// cutoff or rapid back-to-back polls) never causes the cursor to regress.
	if cutoff != nil && cursor.Before(*cutoff) {
		return cutoff.UTC()
	}
	return cursor
}

func changedAfter(at, cutoff time.Time) bool {
	return at.IsZero() || at.After(cutoff)
}

func changedAtOrAfter(at, cutoff time.Time) bool {
	// The inclusive >= boundary pairs with the cursor overlap window so writes
	// stamped at the exact cursor instant are not skipped. Explicit --since
	// queries use changedAfter to preserve their strict lower bound.
	return at.IsZero() || !at.Before(cutoff)
}

func writeChanges(stdout io.Writer, view changesView) {
	fmt.Fprintf(stdout, "cursor\t%s\n", view.Cursor)
	fmt.Fprintf(stdout, "counts\tstatus_changes=%d\tblockers=%d\tpending_decisions=%d\tcards=%d\tpending_total=%d\tblockers_total=%d\n",
		view.Counts.StatusChanges, view.Counts.Blockers, view.Counts.PendingDecisions, view.Counts.Cards, view.Counts.PendingTotal, view.Counts.BlockersTotal)
	if view.Counts.StatusChanges == 0 && view.Counts.Blockers == 0 && view.Counts.PendingDecisions == 0 {
		fmt.Fprintln(stdout, "no changes")
	}
	for _, row := range view.StatusChanges {
		fmt.Fprintf(stdout, "status\t%s\t%s\t%s\t%s\n", row.Objective, row.ID, row.Status, row.ChangedAt)
	}
	for _, row := range view.Blockers {
		reason := row.Reason
		if row.QuestionID != "" {
			reason = fmt.Sprintf("%s (question %s)", reason, clipBriefText(row.QuestionID))
		}
		fmt.Fprintf(stdout, "blocker\t%s\t%s\t%s\t%s\n", clipBriefText(row.Objective), clipBriefText(row.ID), row.Status, reason)
	}
	for _, row := range view.PendingDecisions {
		fmt.Fprintf(stdout, "pending\t%s\t%s\t%s\t%s\t%s\n", row.Objective, row.ID, row.Kind, row.Scope, row.Text)
	}
	if view.Counts.PausedObjectives+view.Counts.PausedCards > 0 {
		fmt.Fprintf(stdout, "excluded %d paused (%d objectives, %d cards)\n",
			view.Counts.PausedObjectives+view.Counts.PausedCards, view.Counts.PausedObjectives, view.Counts.PausedCards)
	}
}
