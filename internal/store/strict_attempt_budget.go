package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

var ErrStrictBudgetBlocked = errors.New("strict attempt budget blocked")
var ErrStrictBudgetReserved = errors.New("objective balance is reserved by another attempt")

func budgetBlock(reason string) error { return fmt.Errorf("%w: %s", ErrStrictBudgetBlocked, reason) }

const BudgetUnsupportedRoute = "route does not support a verified hard non-cache token limit; no model request was sent"

// StrictAttemptPolicy returns nil for legacy objectives.
func (s *Store) StrictAttemptPolicy(ctx context.Context, objectiveID string) (*model.StrictAttemptBudget, error) {
	var b model.StrictAttemptBudget
	err := s.q(ctx).QueryRowContext(ctx, `SELECT attempt_tokens,objective_tokens FROM strict_attempt_policies WHERE objective_id=?`, objectiveID).Scan(&b.AttemptTokens, &b.ObjectiveTokens)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &b, err
}

// ConfigureStrictAttemptBudget starts a new accounting ledger. Historical
// usage cannot be treated as zero or converted to this policy retroactively.
// The policy is immutable so a prepared or restarted run cannot inherit a
// weakened budget. A different limit requires a new objective.
func (s *Store) ConfigureStrictAttemptBudget(ctx context.Context, objectiveID string, b model.StrictAttemptBudget) error {
	if b.AttemptTokens <= 0 || b.ObjectiveTokens <= 0 {
		return errors.New("both strict non-cache token limits must be positive")
	}
	return s.WithWriteTx(ctx, func(tx context.Context) error {
		if _, err := s.GetObjective(tx, objectiveID); err != nil {
			return err
		}
		prior, err := s.StrictAttemptPolicy(tx, objectiveID)
		if err != nil {
			return err
		}
		if prior != nil {
			if *prior == b {
				return nil
			}
			return errors.New("strict budget is immutable; create a new objective to use different limits")
		}
		var hasAttempts bool
		if err := s.q(tx).QueryRowContext(tx, `SELECT EXISTS(SELECT 1 FROM attempts a JOIN cards c ON c.id=a.card_id WHERE c.objective_id=?)`, objectiveID).Scan(&hasAttempts); err != nil {
			return err
		}
		if hasAttempts {
			return errors.New("strict budget requires an objective with no attempts; historical usage cannot be converted")
		}
		_, err = s.q(tx).ExecContext(tx, `INSERT INTO strict_attempt_policies(objective_id,attempt_tokens,objective_tokens) VALUES(?,?,?)`, objectiveID, b.AttemptTokens, b.ObjectiveTokens)
		return err
	})
}

// StrictBudgetReport keeps legacy accounting separate and distinguishes
// factual settled spend, in-flight pledges and unsettled consumption.
type StrictBudgetReport struct {
	Policy            *model.StrictAttemptBudget `json:"policy"`
	AccountingVersion int                        `json:"accounting_version"`
	Spent             int64                      `json:"known_spent"`
	InFlight          int64                      `json:"in_flight_reserved"`
	Unknown           int64                      `json:"unknown_reserved"`
	UnknownAttempts   int                        `json:"unknown_attempts"`
	Remaining         int64                      `json:"remaining"`
	BlockReason       string                     `json:"block_reason,omitempty"`
}

// MarshalJSON does not report zero strict spend for an objective that has
// never opted in. The original token total is available through card usage.
func (r StrictBudgetReport) MarshalJSON() ([]byte, error) {
	if r.Policy == nil {
		return []byte(`{"policy":null,"status":"disabled"}`), nil
	}
	type report StrictBudgetReport
	return json.Marshal(report(r))
}

func (s *Store) StrictBudgetStatus(ctx context.Context, objective string) (StrictBudgetReport, error) {
	var report StrictBudgetReport
	err := s.WithTx(ctx, func(tx context.Context) error {
		b, err := s.StrictAttemptPolicy(tx, objective)
		if err != nil || b == nil {
			return err
		}
		report = StrictBudgetReport{Policy: b, AccountingVersion: model.BudgetUsageVersion, Remaining: b.ObjectiveTokens}
		var missing int
		if err := s.q(tx).QueryRowContext(tx, `SELECT COUNT(*) FROM attempts a JOIN cards c ON c.id=a.card_id
			LEFT JOIN strict_attempt_reservations r ON r.attempt_id=a.id AND r.card_id=c.id
			AND r.objective_id=c.objective_id AND r.channel=a.channel AND r.model=a.model
			WHERE c.objective_id=? AND r.attempt_id IS NULL`, objective).Scan(&missing); err != nil {
			return err
		}
		if missing != 0 {
			report.UnknownAttempts = missing
			report.BlockReason = "an attempt is missing a matching reservation; remaining budget is unavailable"
		}
		rows, err := s.q(tx).QueryContext(tx, `SELECT r.state,r.ceiling,r.used,a.id,a.ended_at,a.outcome,a.exited
			FROM strict_attempt_reservations r LEFT JOIN attempts a ON a.id=r.attempt_id WHERE r.objective_id=?`, objective)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var state string
			var cap int64
			var used, exited sql.NullInt64
			var id, ended, outcome sql.NullString
			if err := rows.Scan(&state, &cap, &used, &id, &ended, &outcome, &exited); err != nil {
				return err
			}
			if (state == "reserved" || state == "claimed") &&
				(!id.Valid || ended.String != "" || outcome.String != "" || exited.Int64 != 0) {
				if id.Valid && state == "reserved" {
					// No host ever claimed this ended attempt.
					state, used = "settled", sql.NullInt64{Int64: 0, Valid: true}
				} else {
					state = "unknown"
				}
			}
			n := cap
			var dst *int64
			switch state {
			case "settled":
				n, dst = used.Int64, &report.Spent
			case "reserved", "claimed":
				dst = &report.InFlight
			case "unknown", "invalid":
				report.UnknownAttempts++
				dst = &report.Unknown
				if state == "invalid" && report.BlockReason == "" {
					report.BlockReason = "a receipt exceeded its reserved maximum or was invalid"
				}
			default:
				return budgetBlock("unknown reservation state")
			}
			if n < 0 || n > report.Remaining {
				return budgetBlock("reservation ledger exceeds objective cap")
			}
			*dst += n
			report.Remaining -= n
		}
		if report.BlockReason != "" {
			report.Remaining = 0
		}
		return rows.Err()
	})
	return report, err
}

// StrictBudgetAdmission checks the exact eligible route and non-cache
// remainder. A caller committing a launch must check again under its writer.
func (s *Store) StrictBudgetAdmission(ctx context.Context, c model.Card, rt model.Route) (int64, error) {
	b, err := s.StrictAttemptPolicy(ctx, c.Objective)
	if err != nil || b == nil {
		return 0, err
	}
	ch, err := s.GetChannel(ctx, rt.Channel)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, budgetBlock(BudgetUnsupportedRoute)
	}
	if err != nil {
		return 0, err
	}
	if !model.StrictBudgetSyntheticRoute(c, ch) {
		return 0, budgetBlock(BudgetUnsupportedRoute)
	}
	obj, err := s.GetObjective(ctx, c.Objective)
	if err != nil {
		return 0, err
	}
	if obj.Status != model.ObjectiveActive {
		return 0, budgetBlock("objective is not active")
	}
	report, err := s.StrictBudgetStatus(ctx, c.Objective)
	if err != nil {
		return 0, err
	}
	if report.BlockReason != "" {
		return 0, budgetBlock(report.BlockReason)
	}
	if report.Remaining <= 0 {
		if report.InFlight > 0 {
			return 0, fmt.Errorf("%w: %w", ErrStrictBudgetBlocked, ErrStrictBudgetReserved)
		}
		return 0, budgetBlock("objective non-cache token budget has no available balance")
	}
	return min(b.AttemptTokens, report.Remaining), nil
}

func (s *Store) ReserveStrictBudget(ctx context.Context, c model.Card, a model.Attempt) error {
	if _, ok := ctx.Value(txKey{}).(execer); !ok {
		return errors.New("strict budget reservation requires the scheduler's preparation transaction")
	}
	limit, err := s.StrictBudgetAdmission(ctx, c, a.Route)
	if err != nil || limit == 0 {
		return err
	}
	if a.Card != c.ID || a.ID == "" {
		return budgetBlock("reservation does not match the prepared card")
	}
	_, err = s.q(ctx).ExecContext(ctx, `INSERT INTO strict_attempt_reservations
		(attempt_id,card_id,objective_id,channel,model,ceiling,state) VALUES(?,?,?,?,?,?,'reserved')`,
		a.ID, c.ID, c.Objective, a.Route.Channel, a.Route.Model, limit)
	return err
}

type strictReservation struct {
	card, objective, channel, model, state string
	limit                                  int64
}

func (s *Store) budgetReservation(ctx context.Context, id string) (strictReservation, error) {
	var r strictReservation
	err := s.q(ctx).QueryRowContext(ctx, `SELECT card_id,objective_id,channel,model,state,ceiling FROM strict_attempt_reservations WHERE attempt_id=?`, id).Scan(&r.card, &r.objective, &r.channel, &r.model, &r.state, &r.limit)
	return r, err
}

func (s *Store) CheckStrictBudgetPreparation(ctx context.Context, a model.Attempt) (*model.StrictBudgetReservation, error) {
	var result *model.StrictBudgetReservation
	err := s.WithTx(ctx, func(tx context.Context) error {
		c, err := s.GetCard(tx, a.Card)
		if err != nil {
			return err
		}
		b, err := s.StrictAttemptPolicy(tx, c.Objective)
		if err != nil {
			return err
		}
		res, err := s.budgetReservation(tx, a.ID)
		if errors.Is(err, sql.ErrNoRows) {
			if b == nil {
				return nil
			}
			return budgetBlock("attempt has no persisted reservation")
		}
		if err != nil {
			return err
		}
		current, err := s.GetAttempt(tx, a.ID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, a) || !pristineLocalPreparation(current) {
			return budgetBlock("attempt is not an authoritative unclaimed preparation")
		}
		if b == nil || res.card != c.ID || res.objective != c.Objective || res.channel != a.Route.Channel ||
			res.model != a.Route.Model || res.limit <= 0 || res.limit > b.AttemptTokens || res.state != "reserved" {
			return budgetBlock("attempt reservation or its ownership is no longer current")
		}
		ch, err := s.GetChannel(tx, res.channel)
		if errors.Is(err, sql.ErrNoRows) {
			return budgetBlock(BudgetUnsupportedRoute)
		}
		if err != nil {
			return err
		}
		if !model.StrictBudgetSyntheticRoute(c, ch) {
			return budgetBlock(BudgetUnsupportedRoute)
		}
		obj, err := s.GetObjective(tx, c.Objective)
		if err != nil {
			return err
		}
		if obj.Status != model.ObjectiveActive || (c.Status != model.CardRunning && c.Status != model.CardReady) {
			return budgetBlock("objective or card is not dispatchable")
		}
		report, err := s.StrictBudgetStatus(tx, c.Objective)
		if err != nil {
			return err
		}
		if report.BlockReason != "" {
			return budgetBlock(report.BlockReason)
		}
		result = &model.StrictBudgetReservation{Limit: res.limit}
		return nil
	})
	return result, err
}

func (s *Store) ClaimStrictBudgetPreparation(ctx context.Context, a model.Attempt) error {
	if _, ok := ctx.Value(txKey{}).(execer); !ok {
		return errors.New("strict budget claim requires the host's PID transaction")
	}
	res, err := s.CheckStrictBudgetPreparation(ctx, a)
	if err != nil || res == nil {
		return err
	}
	n, err := s.q(ctx).ExecContext(ctx, `UPDATE strict_attempt_reservations SET state='claimed' WHERE attempt_id=? AND state='reserved'`, a.ID)
	return rowsAffected(n, err)
}

// SettleStrictBudget must be atomic with the final attempt/card and receipt.
// A missing receipt preserves the entire bound rather than crediting zero.
func (s *Store) SettleStrictBudget(ctx context.Context, a model.Attempt, known *int64) error {
	if _, ok := ctx.Value(txKey{}).(execer); !ok {
		return errors.New("strict budget settlement requires the host's finish transaction")
	}
	r, err := s.budgetReservation(ctx, a.ID)
	if err != nil {
		return err
	}
	if r.card != a.Card || r.channel != a.Route.Channel || r.model != a.Route.Model || r.state != "claimed" {
		return budgetBlock("settlement does not match a claimed reservation")
	}
	state := "unknown"
	var used any
	if known != nil {
		if *known < 0 || *known > r.limit {
			state = "invalid"
		} else {
			state, used = "settled", *known
		}
	}
	res, err := s.q(ctx).ExecContext(ctx, `UPDATE strict_attempt_reservations SET state=?,used=? WHERE attempt_id=? AND state='claimed'`, state, used, a.ID)
	return rowsAffected(res, err)
}

// HoldStrictBudgetPreparation cannot rewrite a running or superseded attempt.
// No runtime checkout is deleted. A still-unclaimed reservation releases zero.
func (s *Store) HoldStrictBudgetPreparation(ctx context.Context, a model.Attempt, reason string) error {
	return s.WithWriteTx(ctx, func(tx context.Context) error {
		f, err := s.GetAttempt(tx, a.ID)
		if err != nil || !reflect.DeepEqual(f, a) || !pristineLocalPreparation(f) {
			return err
		}
		c, err := s.GetCard(tx, f.Card)
		if err != nil {
			return err
		}
		if c.Status != model.CardRunning && c.Status != model.CardReady {
			return nil
		}
		all, err := s.ListAttempts(tx, c.ID)
		if err != nil {
			return err
		}
		for _, other := range all {
			if other.ID != a.ID && (other.Index >= a.Index || other.EndedAt.IsZero()) {
				return nil
			}
		}
		b, err := s.StrictAttemptPolicy(tx, c.Objective)
		if err != nil {
			return err
		}
		r, err := s.budgetReservation(tx, a.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if b == nil && errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		noSendProven := err == nil
		if noSendProven {
			if r.card != c.ID || r.state != "reserved" {
				return nil
			}
			res, err := s.q(tx).ExecContext(tx, `UPDATE strict_attempt_reservations SET state='settled',used=0 WHERE attempt_id=? AND state='reserved'`, a.ID)
			if err := rowsAffected(res, err); err != nil {
				return err
			}
		}
		f.EndedAt = time.Now().UTC()
		f.Outcome, f.ErrorClass, f.ErrorExcerpt = model.OutcomeBudgetLimited, model.ErrorBudgetLimited, reason
		if noSendProven {
			zero := int64(0)
			f.Usage.BudgetUsage = &model.BudgetUsage{Version: model.BudgetUsageVersion, Source: "strict_budget_no_send",
				Status: model.BudgetUsageKnown, Terminal: true, NonCache: &zero}
		}
		c.Status, c.WaitReason = model.CardNeedsInput, reason
		if err := s.UpdateAttempt(tx, &f); err != nil {
			return err
		}
		if err := s.UpdateCard(tx, &c); err != nil {
			return err
		}
		raw, err := json.Marshal(map[string]any{"reason": reason, "wire_started": false})
		if err != nil {
			return err
		}
		return s.AppendEvent(tx, &model.Event{Entity: "attempt:" + a.ID, Type: model.EventStrictBudgetStopped, Data: raw})
	})
}

func (s *Store) StrictBudgetAttemptClaimed(ctx context.Context, a model.Attempt) (bool, error) {
	r, err := s.budgetReservation(ctx, a.ID)
	if errors.Is(err, sql.ErrNoRows) {
		c, err := s.GetCard(ctx, a.Card)
		// Legacy recovery supports orphan attempts, e.g. reaping a
		// browser group after its card was removed.
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		policy, err := s.StrictAttemptPolicy(ctx, c.Objective)
		if err != nil {
			return false, err
		}
		if policy != nil {
			return false, budgetBlock("strict attempt is missing its reservation")
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if r.card != a.Card || r.channel != a.Route.Channel || r.model != a.Route.Model {
		return false, budgetBlock("attempt no longer matches its reservation")
	}
	if r.state != "claimed" {
		return false, budgetBlock("stale strict reservation reached host recovery")
	}
	return true, nil
}
