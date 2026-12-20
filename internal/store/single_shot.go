package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// CreateSingleShotCard authorizes a new standalone manual spike, never a
// retry of a historical card. Its route and independent acceptance are frozen.
func (s *Store) CreateSingleShotCard(ctx context.Context, c *model.Card, duration time.Duration) error {
	if err := prepareCard(c); err != nil {
		return err
	}
	if c.Kind != model.KindSpike || c.Status != model.CardReady || c.Node != "" ||
		c.StrictDeps || len(c.Deps) != 0 || len(c.Requires) != 0 || len(c.Acceptance) == 0 ||
		strings.TrimSpace(c.Channel) == "" || strings.TrimSpace(c.Model) == "" || duration <= 0 {
		return errors.New("single-shot execution requires a ready standalone manual spike, a positive duration, an exact Cursor channel/model, and independent acceptance")
	}
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		o, err := s.GetObjective(ctx, c.Objective)
		if err != nil {
			return err
		}
		if o.Mode != model.ModeManual || o.Status != model.ObjectiveActive {
			return errors.New("single-shot spike requires an active manual objective")
		}
		ch, err := s.GetChannel(ctx, c.Channel)
		if err != nil {
			return err
		}
		if ch.Runner != model.RunnerCursor || ch.EngineProfile != "" || !slices.Contains(ch.Models, c.Model) {
			return errors.New("single-shot spike requires a registered exact Cursor route")
		}
		acceptance, err := mustJSON(c.Acceptance)
		if err != nil {
			return err
		}
		legacy := *c
		legacy.Acceptance = nil
		if err := s.CreateCard(ctx, &legacy); err != nil {
			return err
		}
		_, err = s.q(ctx).ExecContext(ctx, `INSERT INTO single_shot_spikes(card_id,objective_id,channel,model,acceptance,duration_ns) VALUES (?,?,?,?,?,?)`,
			c.ID, c.Objective, c.Channel, c.Model, acceptance, int64(duration))
		return err
	})
}

func (s *Store) SingleShot(ctx context.Context, cardID string) (model.SingleShot, error) {
	ss, _, _, err := s.singleShot(ctx, cardID)
	return ss, err
}

func (s *Store) singleShot(ctx context.Context, cardID string) (ss model.SingleShot, objective, acceptance string, err error) {
	var reserved string
	err = s.q(ctx).QueryRowContext(ctx, `SELECT objective_id,channel,model,acceptance,duration_ns,
		COALESCE(attempt_id,''),reserved_at,launch_issued,host_claimed,stopped FROM single_shot_spikes WHERE card_id=?`, cardID).
		Scan(&objective, &ss.Route.Channel, &ss.Route.Model, &acceptance, &ss.Duration, &ss.AttemptID, &reserved, &ss.LaunchIssued, &ss.HostClaimed, &ss.Stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return ss, "", "", nil
	}
	if err == nil {
		ss.ReservedAt, err = parseTime(reserved)
	}
	return
}

func (s *Store) singleShotReady(ctx context.Context, c model.Card, ss model.SingleShot, objective, acceptance string, now time.Time) (bool, error) {
	if !ss.Enabled() || ss.Stopped || c.Kind != model.KindSpike || c.Objective != objective ||
		c.Channel != ss.Route.Channel || c.Model != ss.Route.Model || c.Node != "" || c.StrictDeps ||
		len(c.Requires) != 0 || len(c.Deps) != 0 || len(c.Acceptance) == 0 {
		return false, nil
	}
	actual, err := mustJSON(c.Acceptance)
	if err != nil || actual != acceptance {
		return false, err
	}
	o, err := s.GetObjective(ctx, objective)
	if err != nil {
		return false, err
	}
	if o.Mode != model.ModeManual || o.Status != model.ObjectiveActive {
		return false, nil
	}
	ch, err := s.GetChannel(ctx, ss.Route.Channel)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ch.Runner != model.RunnerCursor || ch.EngineProfile != "" || ch.Health != model.HealthOK || !slices.Contains(ch.Models, ss.Route.Model) {
		return false, nil
	}
	for _, w := range ch.QuotaWindows {
		if w.Confidence > 0 && !w.ResetAt.IsZero() && w.ResetAt.After(now) && w.Remaining <= 0 {
			return false, nil
		}
	}
	return true, nil
}

// ReserveSingleShot allocates irreversible preparation custody before Git or
// any other side effects. An uncertain reservation never authorizes a new ID.
func (s *Store) ReserveSingleShot(ctx context.Context, expected model.Card, id string, now time.Time) (ok bool, err error) {
	err = s.WithTopLevelWriteTx(ctx, func(ctx context.Context) error {
		c, e := s.GetCard(ctx, expected.ID)
		if e != nil {
			return e
		}
		ss, obj, acc, e := s.singleShot(ctx, c.ID)
		if e != nil {
			return e
		}
		if ss.AttemptID != "" || !reflect.DeepEqual(c, expected) ||
			(c.Status != model.CardReady && !c.GeneratedFileClaimWait()) {
			return nil
		}
		valid, e := s.singleShotReady(ctx, c, ss, obj, acc, now)
		if e != nil || !valid {
			return e
		}
		res, e := s.q(ctx).ExecContext(ctx, `UPDATE single_shot_spikes SET attempt_id=?,reserved_at=? WHERE card_id=? AND attempt_id IS NULL AND stopped=0`, id, formatTime(now), c.ID)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		ok = n == 1
		return e
	})
	return
}

// IssueSingleShotLaunch is the commit barrier before spawning the host. It
// is never cleared, even if process creation cannot be confirmed.
func (s *Store) IssueSingleShotLaunch(ctx context.Context, expected model.Attempt, now time.Time) (ok bool, err error) {
	err = s.WithTopLevelWriteTx(ctx, func(ctx context.Context) error {
		a, e := s.GetAttempt(ctx, expected.ID)
		if e != nil {
			return e
		}
		if !reflect.DeepEqual(a, expected) || a.Index != 0 || a.PID != 0 || a.Exit != nil || !a.EndedAt.IsZero() || a.Outcome != "" {
			return nil
		}
		c, e := s.GetCard(ctx, a.Card)
		if e != nil {
			return e
		}
		ss, obj, acc, e := s.singleShot(ctx, c.ID)
		if e != nil {
			return e
		}
		if c.Status != model.CardRunning || ss.AttemptID != a.ID || ss.Route != a.Route || ss.LaunchIssued {
			return nil
		}
		valid, e := s.singleShotReady(ctx, c, ss, obj, acc, now)
		if e != nil || !valid {
			return e
		}
		res, e := s.q(ctx).ExecContext(ctx, `UPDATE single_shot_spikes SET launch_issued=1 WHERE card_id=? AND launch_issued=0 AND stopped=0`, c.ID)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		ok = n == 1
		return e
	})
	return
}

func (s *Store) ClaimSingleShotHost(ctx context.Context, a *model.Attempt, pid int, now time.Time) (ok bool, err error) {
	if a == nil || pid <= 1 {
		return false, nil
	}
	var out model.Attempt
	err = s.WithTopLevelWriteTx(ctx, func(ctx context.Context) error {
		fresh, e := s.GetAttempt(ctx, a.ID)
		if e != nil {
			return e
		}
		if !reflect.DeepEqual(fresh, *a) || fresh.PID != 0 || fresh.Index != 0 || fresh.Exit != nil || !fresh.EndedAt.IsZero() || fresh.Outcome != "" {
			return nil
		}
		c, e := s.GetCard(ctx, fresh.Card)
		if e != nil {
			return e
		}
		ss, obj, acc, e := s.singleShot(ctx, c.ID)
		if e != nil {
			return e
		}
		if c.Status != model.CardRunning || ss.AttemptID != fresh.ID || ss.Route != fresh.Route || !ss.LaunchIssued || ss.HostClaimed {
			return nil
		}
		valid, e := s.singleShotReady(ctx, c, ss, obj, acc, now)
		if e != nil || !valid {
			return e
		}
		res, e := s.q(ctx).ExecContext(ctx, `UPDATE single_shot_spikes SET host_claimed=1 WHERE card_id=? AND host_claimed=0 AND stopped=0`, c.ID)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil || n != 1 {
			return e
		}
		fresh.PID = pid
		fresh.StartedAt = now.UTC()
		if e := s.UpdateAttempt(ctx, &fresh); e != nil {
			return e
		}
		out, ok = fresh, true
		return nil
	})
	if err == nil && ok {
		*a = out
	}
	return ok, err
}

func (s *Store) StopSingleShot(ctx context.Context, cardID, attemptID, reason string, now time.Time) error {
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		ss, e := s.SingleShot(ctx, cardID)
		if e != nil || !ss.Enabled() || ss.Stopped || ss.HostClaimed || ss.AttemptID != attemptID {
			return e
		}
		c, e := s.GetCard(ctx, cardID)
		if e != nil {
			return e
		}
		if _, e = s.q(ctx).ExecContext(ctx, `UPDATE single_shot_spikes SET stopped=1 WHERE card_id=?`, cardID); e != nil {
			return e
		}
		if attemptID != "" {
			a, e := s.GetAttempt(ctx, attemptID)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if e == nil && a.EndedAt.IsZero() && a.Outcome == "" {
				a.EndedAt = now.UTC()
				a.ErrorExcerpt = reason
				if e := s.UpdateAttempt(ctx, &a); e != nil {
					return e
				}
			}
		}
		if c.Status != model.CardCanceled && c.Status != model.CardPaused && c.Status != model.CardDone {
			c.Status, c.WaitReason = model.CardNeedsInput, reason
			if e := s.UpdateCard(ctx, &c); e != nil {
				return e
			}
		}
		raw, e := json.Marshal(map[string]any{"attempt_id": attemptID, "reason": reason, "started": false})
		if e != nil {
			return e
		}
		return s.AppendEvent(ctx, &model.Event{Entity: "card:" + cardID, Type: "single_shot_stopped", TS: now.UTC(), Data: raw})
	})
}

// FinishSingleShotHost records measured process facts atomically with the
// terminal attempt. Candidate files alone never substitute for this receipt.
func (s *Store) FinishSingleShotHost(ctx context.Context, a *model.Attempt, receipt model.SingleShotExit) error {
	if a == nil || a.EndedAt.IsZero() || (!receipt.Started && receipt.Stop == "") {
		return errors.New("single-shot host finish requires a terminal witness")
	}
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, e := s.GetAttempt(ctx, a.ID)
		if e != nil {
			return e
		}
		if fresh.Card != a.Card || fresh.PID <= 1 || fresh.PID != a.PID || !fresh.StartedAt.Equal(a.StartedAt) ||
			!fresh.EndedAt.IsZero() || fresh.Exit != nil || fresh.Outcome != "" {
			return errors.New("single-shot host no longer owns an open attempt")
		}
		a.Exit = receipt.Exit
		raw, e := json.Marshal(receipt)
		if e != nil {
			return e
		}
		res, e := s.q(ctx).ExecContext(ctx, `UPDATE single_shot_spikes SET exit_receipt=? WHERE card_id=? AND attempt_id=? AND host_claimed=1 AND stopped=0 AND exit_receipt='' AND (?=0 OR supervisor_claimed=1)`, string(raw), a.Card, a.ID, receipt.Started)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			return errors.New("single-shot host lacks an authorized terminal record")
		}
		if e = s.UpdateAttempt(ctx, a); e != nil {
			return e
		}
		var started any = receipt.Started
		if receipt.StartUnknown {
			started = nil
		}
		event := map[string]any{"started": started, "group_gone": receipt.GroupGone, "exit": receipt.Exit, "stop": receipt.Stop, "elapsed_ns": receipt.Elapsed, "error_class": a.ErrorClass, "tokens": a.Usage.Tokens, "source": a.Usage.Source, "usage_receipt": receipt.UsageReceipt}
		data, e := json.Marshal(event)
		if e != nil {
			return e
		}
		return s.AppendEvent(ctx, &model.Event{Entity: "attempt:" + a.ID, Type: "host_finish", TS: a.EndedAt, Data: data})
	})
}

func (s *Store) SingleShotExit(ctx context.Context, attemptID string) (receipt model.SingleShotExit, err error) {
	var raw string
	err = s.q(ctx).QueryRowContext(ctx, `SELECT exit_receipt FROM single_shot_spikes WHERE attempt_id=? AND host_claimed=1`, attemptID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return receipt, nil
	}
	if err != nil || raw == "" {
		return receipt, err
	}
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return receipt, fmt.Errorf("invalid single-shot host receipt: %w", err)
	}
	return receipt, nil
}

func (s *Store) CheckSingleShotHost(ctx context.Context, expected model.Attempt, now time.Time) (ok bool, err error) {
	err = s.WithTx(ctx, func(ctx context.Context) error {
		a, e := s.GetAttempt(ctx, expected.ID)
		if e != nil {
			return e
		}
		if !reflect.DeepEqual(a, expected) || a.PID <= 1 || !a.EndedAt.IsZero() || a.Exit != nil || a.Outcome != "" {
			return nil
		}
		c, e := s.GetCard(ctx, a.Card)
		if e != nil {
			return e
		}
		ss, obj, acc, e := s.singleShot(ctx, c.ID)
		if e != nil {
			return e
		}
		if c.Status != model.CardRunning || ss.AttemptID != a.ID || ss.Route != a.Route || !ss.LaunchIssued || !ss.HostClaimed {
			return nil
		}
		ok, e = s.singleShotReady(ctx, c, ss, obj, acc, now)
		return e
	})
	return
}

// AdmitSingleShotSupervisor durably names the exact child before the host
// sends any executor command over its private pipe. Another worker cannot
// obtain authority from an old pipe payload or a generic host claim.
func (s *Store) AdmitSingleShotSupervisor(ctx context.Context, expected model.Attempt, workerPID int, now time.Time) (ok bool, err error) {
	if workerPID <= 1 || expected.PID <= 1 || workerPID == expected.PID {
		return false, nil
	}
	err = s.WithTopLevelWriteTx(ctx, func(ctx context.Context) error {
		a, e := s.GetAttempt(ctx, expected.ID)
		if e != nil {
			return e
		}
		if !reflect.DeepEqual(a, expected) || !a.EndedAt.IsZero() || a.Exit != nil || a.Outcome != "" {
			return nil
		}
		c, e := s.GetCard(ctx, a.Card)
		if e != nil {
			return e
		}
		ss, obj, acc, e := s.singleShot(ctx, c.ID)
		if e != nil {
			return e
		}
		if c.Status != model.CardRunning || ss.AttemptID != a.ID || ss.Route != a.Route || !ss.LaunchIssued || !ss.HostClaimed {
			return nil
		}
		valid, e := s.singleShotReady(ctx, c, ss, obj, acc, now)
		if e != nil || !valid {
			return e
		}
		res, e := s.q(ctx).ExecContext(ctx, `UPDATE single_shot_spikes SET supervisor_pid=? WHERE card_id=? AND supervisor_pid=0 AND stopped=0`, workerPID, c.ID)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil || n != 1 {
			return e
		}
		raw, e := json.Marshal(map[string]any{"started": false, "channel": a.Route.Channel, "model": a.Route.Model, "supervisor_pid": workerPID})
		if e != nil {
			return e
		}
		if e = s.AppendEvent(ctx, &model.Event{Entity: "attempt:" + a.ID, Type: "single_shot_supervisor_admitted", TS: now.UTC(), Data: raw}); e != nil {
			return e
		}
		ok = true
		return nil
	})
	return
}

// ClaimSingleShotSupervisor is called by the child with its real PID and
// parent PID. It commits before Start and cannot be replayed by another child.
func (s *Store) ClaimSingleShotSupervisor(ctx context.Context, attemptID string, hostPID, workerPID int, duration time.Duration, now time.Time) (ok bool, err error) {
	if attemptID == "" || hostPID <= 1 || workerPID <= 1 || hostPID == workerPID || duration <= 0 {
		return false, nil
	}
	err = s.WithTopLevelWriteTx(ctx, func(ctx context.Context) error {
		a, e := s.GetAttempt(ctx, attemptID)
		if e != nil {
			return e
		}
		if a.PID != hostPID || !a.EndedAt.IsZero() || a.Exit != nil || a.Outcome != "" {
			return nil
		}
		c, e := s.GetCard(ctx, a.Card)
		if e != nil {
			return e
		}
		ss, obj, acc, e := s.singleShot(ctx, c.ID)
		if e != nil {
			return e
		}
		if c.Status != model.CardRunning || ss.AttemptID != a.ID || ss.Route != a.Route || ss.Duration != duration || !ss.LaunchIssued || !ss.HostClaimed {
			return nil
		}
		valid, e := s.singleShotReady(ctx, c, ss, obj, acc, now)
		if e != nil || !valid {
			return e
		}
		res, e := s.q(ctx).ExecContext(ctx, `UPDATE single_shot_spikes SET supervisor_claimed=1 WHERE card_id=? AND supervisor_pid=? AND supervisor_claimed=0 AND stopped=0`, c.ID, workerPID)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		ok = n == 1
		return e
	})
	return
}
