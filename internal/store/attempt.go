package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func prepareAttempt(a *model.Attempt) error {
	if a == nil {
		return fmt.Errorf("nil attempt")
	}
	id, err := ensureID(a.ID, "a")
	if err != nil {
		return err
	}
	a.ID = id
	if !a.Outcome.Valid() {
		return invalid("outcome", a.Outcome)
	}
	if !a.ErrorClass.Valid() {
		return invalid("error_class", a.ErrorClass)
	}
	if a.RouteReason.Candidates == nil {
		a.RouteReason.Candidates = []model.RouteCandidate{}
	}
	if a.RouteReason.Filtered == nil {
		a.RouteReason.Filtered = []model.FilteredCandidate{}
	}
	if a.RouteReason.Scores == nil {
		a.RouteReason.Scores = []model.RouteScore{}
	}
	if a.Route.Speed != "" {
		if a.RouteReason.Dispatch == nil {
			a.RouteReason.Dispatch = &model.RouteDispatch{}
		}
		if a.RouteReason.Dispatch.Speed == "" {
			a.RouteReason.Dispatch.Speed = a.Route.Speed
		}
	}
	return nil
}

func (s *Store) CreateAttempt(ctx context.Context, a *model.Attempt) error {
	if err := prepareAttempt(a); err != nil {
		return err
	}
	return s.insertAttempt(ctx, a)
}

// RecordAttemptPreparation pins the owning card's current revision to the
// scheduler's pre-executor timestamp. The caller writes it inside the same
// transaction as the attempt and the Running transition.
func (s *Store) RecordAttemptPreparation(ctx context.Context, a model.Attempt) error {
	return s.RecordAttemptPreparationWithCheckout(ctx, a, nil)
}

// RecordAttemptPreparationWithCheckout optionally binds a verified ordinary
// checkout to the same preparation and card revision; no schema is changed.
func (s *Store) RecordAttemptPreparationWithCheckout(ctx context.Context, a model.Attempt, receipt *model.RetainedCheckoutReceipt) error {
	var revision string
	if err := s.q(ctx).QueryRowContext(ctx, `SELECT changed_at FROM cards WHERE id=?`, a.Card).Scan(&revision); err != nil {
		return err
	}
	if revision == "" || a.StartedAt.IsZero() {
		return fmt.Errorf("attempt preparation requires card revision and timestamp")
	}
	var payload any = revision
	if receipt != nil {
		payload = model.AttemptPreparationReceipt{Revision: revision, Checkout: receipt}
	}
	raw, err := mustJSON(payload)
	if err != nil {
		return err
	}
	return s.AppendEvent(ctx, &model.Event{Entity: "attempt:" + a.ID, Type: model.EventAttemptPrepared, TS: a.StartedAt, Data: json.RawMessage(raw)})
}

const attemptWriteColumns = `card_id, attempt_index, channel, model, route_reason, worktree, branch, base_commit, head_commit, pid, started_at, ended_at, exit_code, exited, usage, outcome, error_class, error_excerpt, prompt_path`

func (s *Store) insertAttempt(ctx context.Context, a *model.Attempt) error {
	reason, err := marshalRouteReason(a.RouteReason)
	if err != nil {
		return err
	}
	usage, err := mustJSON(a.Usage)
	if err != nil {
		return err
	}
	exitCode, exited := 0, 0
	if a.Exit != nil {
		exitCode = *a.Exit
		exited = 1
	}
	_, err = s.q(ctx).ExecContext(ctx, `INSERT INTO attempts(id, `+attemptWriteColumns+`, changed_at, strict_runtime_rev) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?, (SELECT EXISTS(SELECT 1 FROM cards WHERE id=? AND strict_deps=1)))`,
		a.ID, a.Card, a.Index, a.Route.Channel, a.Route.Model, reason, a.Worktree, a.Branch, a.BaseCommit, a.HeadCommit, a.PID, formatTime(a.StartedAt), formatTime(a.EndedAt), exitCode, exited, usage, string(a.Outcome), string(a.ErrorClass), a.ErrorExcerpt, a.PromptPath, formatTime(time.Now()), a.Card)
	return err
}

func (s *Store) GetAttempt(ctx context.Context, id string) (model.Attempt, error) {
	row := s.q(ctx).QueryRowContext(ctx, attemptSelect+` WHERE id=?`, id)
	return scanAttempt(row)
}

func (s *Store) UpdateAttempt(ctx context.Context, a *model.Attempt) error {
	if a == nil || a.ID == "" {
		return fmt.Errorf("attempt id required")
	}
	if !a.Outcome.Valid() || !a.ErrorClass.Valid() {
		return fmt.Errorf("invalid attempt enum")
	}
	if err := prepareAttempt(a); err != nil {
		return err
	}
	reason, err := marshalRouteReason(a.RouteReason)
	if err != nil {
		return err
	}
	usage, err := mustJSON(a.Usage)
	if err != nil {
		return err
	}
	exitCode, exited := 0, 0
	if a.Exit != nil {
		exitCode = *a.Exit
		exited = 1
	}
	res, err := s.q(ctx).ExecContext(ctx, `WITH incoming(`+attemptWriteColumns+`) AS (VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?))
		UPDATE attempts SET (`+attemptWriteColumns+`)=(SELECT * FROM incoming),
			strict_runtime_rev=strict_runtime_rev+
				(SELECT EXISTS(SELECT 1 FROM cards WHERE id IN (attempts.card_id,(SELECT card_id FROM incoming)) AND strict_deps=1)),
			changed_at=CASE WHEN EXISTS (SELECT `+attemptWriteColumns+` EXCEPT SELECT * FROM incoming) THEN ? ELSE changed_at END WHERE id=?`,
		a.Card, a.Index, a.Route.Channel, a.Route.Model, reason, a.Worktree, a.Branch, a.BaseCommit, a.HeadCommit, a.PID, formatTime(a.StartedAt), formatTime(a.EndedAt), exitCode, exited, usage, string(a.Outcome), string(a.ErrorClass), a.ErrorExcerpt, a.PromptPath, formatTime(time.Now()), a.ID)
	return rowsAffected(res, err)
}

func (s *Store) DeleteAttempt(ctx context.Context, id string) error {
	return s.WithTx(ctx, func(ctx context.Context) error {
		var cardID string
		err := s.q(ctx).QueryRowContext(ctx, `DELETE FROM attempts WHERE id=? RETURNING card_id`, id).Scan(&cardID)
		if err != nil {
			return err
		}
		_, err = s.q(ctx).ExecContext(ctx, `UPDATE cards SET changed_at=? WHERE id=?`, formatTime(time.Now()), cardID)
		return err
	})
}

const attemptSelect = `SELECT id, card_id, attempt_index, channel, model, route_reason, worktree, branch, base_commit, head_commit, pid, started_at, ended_at, exit_code, exited, usage, outcome, error_class, error_excerpt, prompt_path FROM attempts`

func (s *Store) ListAttempts(ctx context.Context, cardID string) ([]model.Attempt, error) {
	q := attemptSelect
	var args []any
	if cardID != "" {
		q += ` WHERE card_id=?`
		args = append(args, cardID)
	}
	q += ` ORDER BY id`
	rows, err := s.q(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Attempt{}
	for rows.Next() {
		item, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func scanAttempt(sc scanner) (model.Attempt, error) {
	var a model.Attempt
	var reason, started, ended, usage, outcome, class string
	var exitCode, exited int
	if err := sc.Scan(&a.ID, &a.Card, &a.Index, &a.Route.Channel, &a.Route.Model, &reason, &a.Worktree, &a.Branch, &a.BaseCommit, &a.HeadCommit, &a.PID, &started, &ended, &exitCode, &exited, &usage, &outcome, &class, &a.ErrorExcerpt, &a.PromptPath); err != nil {
		return a, err
	}
	if err := parseJSON(reason, &a.RouteReason); err != nil {
		return a, err
	}
	var err error
	if a.RouteReason, err = translateRouteTiers(a.RouteReason); err != nil {
		return a, err
	}
	if a.RouteReason.Candidates == nil {
		a.RouteReason.Candidates = []model.RouteCandidate{}
	}
	if a.RouteReason.Filtered == nil {
		a.RouteReason.Filtered = []model.FilteredCandidate{}
	}
	if a.RouteReason.Scores == nil {
		a.RouteReason.Scores = []model.RouteScore{}
	}
	if a.Route.Speed == "" && a.RouteReason.Dispatch != nil && a.RouteReason.Dispatch.Speed != "" {
		a.Route.Speed = a.RouteReason.Dispatch.Speed
	}
	if err := parseJSON(usage, &a.Usage); err != nil {
		return a, err
	}
	if a.StartedAt, err = parseTime(started); err != nil {
		return a, err
	}
	if a.EndedAt, err = parseTime(ended); err != nil {
		return a, err
	}
	if exited != 0 {
		v := exitCode
		a.Exit = &v
	}
	a.Outcome = model.Outcome(outcome)
	a.ErrorClass = model.ErrorClass(class)
	return a, nil
}

// ObjectiveOpenAttemptCard detects a reserved or live attempt even if an
// operator had already paused its card while the host was still active.
func (s *Store) ObjectiveOpenAttemptCard(ctx context.Context, objectiveID string) (string, error) {
	var id string
	err := s.q(ctx).QueryRowContext(ctx, `SELECT a.card_id FROM attempts a JOIN cards c ON c.id=a.card_id
		WHERE c.objective_id=? AND a.ended_at='' AND (a.pid>0 OR (a.outcome='' AND a.exited=0))
		ORDER BY a.card_id LIMIT 1`, objectiveID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *Store) listAttemptsQuery(ctx context.Context, query string, args ...any) ([]model.Attempt, error) {
	rows, err := s.q(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Attempt{}
	for rows.Next() {
		item, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListLiveHostAttempts returns attempts that still have a live host PID and
// have neither exited nor ended. Hits attempts_live_host_v20.
func (s *Store) ListLiveHostAttempts(ctx context.Context) ([]model.Attempt, error) {
	return s.listAttemptsQuery(ctx, attemptSelect+` WHERE pid > 0 AND exited = 0 AND ended_at = '' ORDER BY pid, id`)
}

// ListHarvestableAttempts returns un-harvested attempts that have ended or
// exited. Ordered by ended_at then id. Hits attempts_harvest_v20.
func (s *Store) ListHarvestableAttempts(ctx context.Context) ([]model.Attempt, error) {
	return s.listAttemptsQuery(ctx, attemptSelect+` WHERE outcome = '' AND (ended_at <> '' OR exited <> 0) ORDER BY ended_at, id`)
}

// ListOpenAttempts returns attempts with no outcome, not exited, and no
// ended_at. Hits attempts_open_v20.
func (s *Store) ListOpenAttempts(ctx context.Context) ([]model.Attempt, error) {
	return s.listAttemptsQuery(ctx, attemptSelect+` WHERE outcome = '' AND exited = 0 AND ended_at = '' ORDER BY id`)
}

const attemptSelectAliased = `SELECT a.id, a.card_id, a.attempt_index, a.channel, a.model, a.route_reason, a.worktree, a.branch, a.base_commit, a.head_commit, a.pid, a.started_at, a.ended_at, a.exit_code, a.exited, a.usage, a.outcome, a.error_class, a.error_excerpt, a.prompt_path FROM attempts AS a`

// ListAttemptsForObjective returns all attempts belonging to cards of the
// given objective, ordered by card_id then attempt id. Hits
// cards_objective_status_v20.
func (s *Store) ListAttemptsForObjective(ctx context.Context, objectiveID string) ([]model.Attempt, error) {
	if objectiveID == "" {
		return []model.Attempt{}, nil
	}
	return s.listAttemptsQuery(ctx, attemptSelectAliased+` JOIN cards AS c ON c.id = a.card_id WHERE c.objective_id = ? ORDER BY a.card_id, a.id`, objectiveID)
}

// ListAttemptsForBranch returns all attempts (open and historical) targeting
// either the short branch name or refs/heads/<branch>. Hits attempts_branch_v20.
func (s *Store) ListAttemptsForBranch(ctx context.Context, branch string) ([]model.Attempt, error) {
	short := strings.TrimPrefix(branch, "refs/heads/")
	if short == "" {
		return []model.Attempt{}, nil
	}
	return s.listAttemptsQuery(ctx, attemptSelect+` WHERE branch = ? OR branch = ? ORDER BY id`, short, "refs/heads/"+short)
}

// RoutingUsageRow is the narrow projection of ended attempts needed for
// quota window replay and reset inspection without scanning full route_reason.
type RoutingUsageRow struct {
	ID           string
	Card         string
	Channel      string
	Model        string
	StartedAt    time.Time
	EndedAt      time.Time
	Exited       bool
	Outcome      model.Outcome
	ErrorClass   model.ErrorClass
	ErrorExcerpt string
	PromptPath   string
	Usage        model.Usage
}

// ListRoutingUsage returns ended attempts with ended_at >= since, ordered by
// ended_at then id. Hits attempts_ended_v20.
func (s *Store) ListRoutingUsage(ctx context.Context, since time.Time) ([]RoutingUsageRow, error) {
	sinceKey := strings.TrimSuffix(formatTime(since), "Z")
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT id, card_id, channel, model, started_at, ended_at, exited, outcome, error_class, error_excerpt, prompt_path, usage
		FROM attempts
		WHERE ended_at <> '' AND rtrim(ended_at, 'Z') >= ?
		ORDER BY rtrim(ended_at, 'Z'), id`, sinceKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RoutingUsageRow{}
	for rows.Next() {
		var r RoutingUsageRow
		var started, ended, outcome, class, usage string
		var exited int
		if err := rows.Scan(&r.ID, &r.Card, &r.Channel, &r.Model, &started, &ended, &exited, &outcome, &class, &r.ErrorExcerpt, &r.PromptPath, &usage); err != nil {
			return nil, err
		}
		if r.StartedAt, err = parseTime(started); err != nil {
			return nil, err
		}
		if r.EndedAt, err = parseTime(ended); err != nil {
			return nil, err
		}
		if err := parseJSON(usage, &r.Usage); err != nil {
			return nil, err
		}
		r.Exited = exited != 0
		r.Outcome = model.Outcome(outcome)
		r.ErrorClass = model.ErrorClass(class)
		out = append(out, r)
	}
	return out, rows.Err()
}
