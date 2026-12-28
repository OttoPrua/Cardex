package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

const lifecycleDigestSetting = "lifecycle_digest"

func (s *Store) SetLifecycleDigest(ctx context.Context, objective, mode string) error {
	if mode != "30m" && mode != "off" {
		return fmt.Errorf("lifecycle-digest must be 30m or off")
	}
	data, err := json.Marshal(mode)
	if err != nil {
		return err
	}
	return s.AppendEvent(ctx, &model.Event{Entity: "objective:" + objective, Type: lifecycleDigestSetting, Data: data})
}

const lifecycleDigestMode = `(SELECT data FROM events WHERE entity='objective:'||o.id
	AND event_type='lifecycle_digest' ORDER BY rowid DESC LIMIT 1)`

type LifecycleDigestEvent struct {
	At            time.Time `json:"at"`
	Group         string    `json:"group"`
	Episode       string    `json:"episode,omitempty"`
	Channel       string    `json:"channel,omitempty"`
	Cause         string    `json:"cause,omitempty"`
	AttemptIndex  int       `json:"attempt_index,omitempty"`
	PriorQuestion string    `json:"prior_question,omitempty"`
}

func (s *Store) lifecycleDigestEvent(ctx context.Context, note cardNote, pulse Pulse, attempt model.Attempt) (*LifecycleDigestEvent, error) {
	switch note.kind {
	case string(model.CardMerged), string(model.CardFailed), eventChannelDegraded:
	default:
		return nil, nil
	}
	// Bound decisions use the existing immediate question/lifecycle paths.
	if pulse.QuestionID != "" && pulse.QuestionID == note.card.WaitQuestionID {
		return nil, nil
	}
	var enabled bool
	if err := s.q(ctx).QueryRowContext(ctx, `SELECT COALESCE(`+lifecycleDigestMode+`='"30m"',0)
		FROM objectives o WHERE o.id=?`, note.card.Objective).Scan(&enabled); err != nil || !enabled {
		return nil, err
	}
	event := &LifecycleDigestEvent{At: lifecycleNow().UTC(), Group: "merged", AttemptIndex: attempt.Index}
	if note.kind == string(model.CardMerged) {
		return event, nil
	}
	if attempt.ErrorClass == model.ErrorViolation || attempt.Outcome == model.OutcomeViolation {
		return nil, nil
	}
	event.PriorQuestion = note.card.WaitQuestionID
	class := string(attempt.ErrorClass)
	if !attempt.ErrorClass.Valid() || attempt.ErrorClass == model.ErrorPassed {
		class = ""
	}
	if class == "" && attempt.Outcome.Valid() && attempt.Outcome != model.OutcomePassed {
		class = string(attempt.Outcome)
	}
	// WaitReason is state, not the clipped pulse or the executor log. A
	// missing reason, or a degradation backed only by log text, is not
	// enough evidence to merge two failures.
	reason := strings.Join(strings.Fields(note.card.WaitReason), " ")
	if note.kind == eventChannelDegraded {
		event.Channel = attempt.Route.Channel
		event.Cause = lifecycleCause(note.reason)
		reason = ""
	}
	key := []string{note.kind, class, event.Channel}
	_, timestamp := time.Parse(time.RFC3339Nano, reason)
	if attempt.ID == "" || class == "" || reason == "" || len(reason) >= 512 || timestamp == nil ||
		strings.ContainsAny(reason, "…/\\") {
		key = append(key, note.card.ID, attempt.ID)
	} else {
		key = append(key, reason)
	}
	raw, err := json.Marshal(key)
	if err != nil {
		return nil, err
	}
	event.Group = string(raw)
	active, err := s.LifecycleDigestSources(ctx, note.card.Objective)
	if err != nil {
		return nil, err
	}
	for _, source := range active {
		if source.Payload.Digest.Group != event.Group {
			continue
		}
		resolved, delegated, err := s.LifecycleDigestResolution(ctx, source)
		if err != nil {
			return nil, err
		}
		if !resolved && !delegated {
			event.Episode = source.Payload.Digest.Episode
			return event, nil
		}
	}
	event.Episode, err = ensureID("", "episode")
	return event, err
}

func lifecycleCause(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(strings.Fields(value), " "))))
}

type LifecycleDigestSource struct {
	ID         int64
	Objective  string
	Origin     string
	Mode       bool
	Enabled    bool
	Suppressed bool
	Payload    LifecyclePayload
}

// Under blockers, a queued failure needs one claim even when a question
// owns the wake. Leave off sources and filtered noise out of the worker.
const digestWork = `o.origin<>'' AND CASE ` + effectiveEvents + `
    WHEN 'on' THEN 1 WHEN 'blockers' THEN json_extract(l.payload,'$.status')='failed' ELSE 0 END`
const digestDecision = `CASE WHEN ` + digestWork + ` THEN ` + lifecycleCanDeliver + ` END`

func (s *Store) LifecycleDigestSources(ctx context.Context, objective string) ([]LifecycleDigestSource, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT l.id,l.objective_id,o.origin,l.payload,
		COALESCE(`+lifecycleDigestMode+`='"30m"',0) AND `+effectiveEvents+`='on', `+digestDecision+`
		FROM lifecycle_outbox l JOIN objectives o ON o.id=l.objective_id LEFT JOIN projects p ON p.id=o.project_id
		WHERE l.done=0 AND json_extract(l.payload,'$.lifecycle_digest_event') IS NOT NULL
		  AND (?='' OR l.objective_id=?) ORDER BY l.id`, objective, objective)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []LifecycleDigestSource
	for rows.Next() {
		var source LifecycleDigestSource
		var raw string
		var decision sql.NullBool
		if err := rows.Scan(&source.ID, &source.Objective, &source.Origin, &raw, &source.Mode, &decision); err != nil {
			return nil, err
		}
		source.Enabled = decision.Bool
		source.Suppressed = decision.Valid && !decision.Bool
		if err := json.Unmarshal([]byte(raw), &source.Payload); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, rows.Err()
}

const pendingLifecycleDigestSQL = `SELECT EXISTS(SELECT 1 FROM lifecycle_outbox l
        JOIN objectives o ON o.id=l.objective_id LEFT JOIN projects p ON p.id=o.project_id
        WHERE l.done=0 AND json_extract(l.payload,'$.lifecycle_digest_event') IS NOT NULL
        AND (?='' OR l.objective_id=?) AND ` + digestWork + `)`

func (s *Store) HasPendingLifecycleDigest(ctx context.Context, objective string) (bool, error) {
	var pending bool
	err := s.q(ctx).QueryRowContext(ctx, pendingLifecycleDigestSQL, objective, objective).Scan(&pending)
	return pending, err
}

func (s *Store) LifecycleDigestObjective(ctx context.Context, id int64) (string, string, error) {
	var objective, status string
	err := s.q(ctx).QueryRowContext(ctx, `SELECT objective_id,json_extract(payload,'$.status')
		FROM lifecycle_outbox WHERE id=? AND json_extract(payload,'$.lifecycle_digest_event') IS NOT NULL`, id).Scan(&objective, &status)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return objective, status, err
}

func (s *Store) LifecycleDigestResolution(ctx context.Context, source LifecycleDigestSource) (resolved, delegated bool, err error) {
	obj, err := s.GetObjective(ctx, source.Objective)
	if err != nil {
		return false, false, err
	}
	if obj.Status == model.ObjectiveDone || obj.Status == model.ObjectiveCanceled {
		return true, false, nil
	}
	p, d := source.Payload, source.Payload.Digest
	if p.Status == eventChannelDegraded {
		if d.Channel == "" {
			return false, false, nil
		}
		channel, err := s.GetChannel(ctx, d.Channel)
		if errors.Is(err, sql.ErrNoRows) {
			return false, false, nil
		}
		if err != nil || channel.Health != model.HealthDegraded || lifecycleCause(channel.LastError) != d.Cause {
			return err == nil, false, err
		}
		var replaced bool
		err = s.q(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM lifecycle_outbox WHERE objective_id=? AND id>?
			AND json_extract(payload,'$.status')='channel_degraded'
			AND json_extract(payload,'$.lifecycle_digest_event.channel')=?)`, source.Objective, source.ID, d.Channel).Scan(&replaced)
		return replaced, false, err
	}
	card, err := s.CardWaitState(ctx, p.CardID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	switch card.Status {
	case model.CardReady, model.CardRunning, model.CardHarvesting, model.CardReviewing,
		model.CardMergeQueued, model.CardDone, model.CardMerged, model.CardCanceled:
		return true, false, nil
	case model.CardWaiting:
		if card.WaitReason == "" || strings.HasPrefix(card.WaitReason, "backoff:") {
			return true, false, nil
		}
	}
	latest, err := scanAttempt(s.q(ctx).QueryRowContext(ctx, attemptSelect+
		` WHERE card_id=? ORDER BY attempt_index DESC, ended_at DESC, id DESC LIMIT 1`, p.CardID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, false, err
	}
	if err == nil && (latest.Index > d.AttemptIndex || latest.ID == p.AttemptID && latest.Outcome == model.OutcomePassed) {
		return true, false, nil
	}
	if err == nil && latest.ID == p.AttemptID && card.WaitQuestionID != "" && card.WaitQuestionID != d.PriorQuestion {
		q, err := s.GetQuestion(ctx, card.WaitQuestionID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, false, err
		}
		if err == nil && q.Scope == card.ID && q.Objective == card.Objective && (q.ScopeKind == "" || q.ScopeKind == "card") {
			return q.Answer != "", q.Answer == "", nil
		}
	}
	return false, false, nil
}

type LifecycleDigestBatch struct {
	ID        int64
	Objective string
	Group     string
	Pin       string
	Members   []int64
	Done      int
	At        time.Time
	Attempts  int
}

func (s *Store) LifecycleDigestBatches(ctx context.Context, objective string, since time.Time) ([]LifecycleDigestBatch, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT b.id,b.objective_id,b.payload,b.done,b.available_at,b.attempts
		FROM lifecycle_outbox b WHERE (?='' OR b.objective_id=?)
		AND json_extract(b.payload,'$.lifecycle_digest_batch') IS NOT NULL AND
		(b.done=0 OR (b.done=1 AND (b.available_at>=? OR EXISTS
			(SELECT 1 FROM lifecycle_outbox e WHERE e.done=0 AND e.objective_id=b.objective_id
			AND json_extract(e.payload,'$.lifecycle_digest_event.episode')=json_extract(b.payload,'$.lifecycle_digest_batch'))
			OR EXISTS (SELECT 1 FROM json_each(b.payload,'$.members') m JOIN lifecycle_outbox e ON e.id=m.value WHERE e.done=0))))
		ORDER BY b.id`, objective, objective, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batches []LifecycleDigestBatch
	for rows.Next() {
		var batch LifecycleDigestBatch
		var raw string
		var at int64
		if err := rows.Scan(&batch.ID, &batch.Objective, &raw, &batch.Done, &at, &batch.Attempts); err != nil {
			return nil, err
		}
		var payload digestBatchPayload
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			return nil, err
		}
		batch.Group, batch.Pin, batch.Members, batch.At = payload.Group, payload.Pin, payload.Members, time.UnixMilli(at)
		batches = append(batches, batch)
	}
	return batches, rows.Err()
}

type digestBatchPayload struct {
	Group   string  `json:"lifecycle_digest_batch"`
	Pin     string  `json:"pin"`
	Members []int64 `json:"members"`
}

func (s *Store) ClaimLifecycleDigestBatch(ctx context.Context, batch *LifecycleDigestBatch, lease time.Time) error {
	if batch.ID != 0 {
		return s.q(ctx).QueryRowContext(ctx, `UPDATE lifecycle_outbox SET available_at=?,attempts=attempts+1
			WHERE id=? AND done=0 AND attempts=? RETURNING attempts`, lease.UnixMilli(), batch.ID, batch.Attempts).Scan(&batch.Attempts)
	}
	payload, err := json.Marshal(digestBatchPayload{batch.Group, batch.Pin, batch.Members})
	if err != nil {
		return err
	}
	key, err := ensureID("", "lifecycle-digest")
	if err != nil {
		return err
	}
	batch.Attempts = 1
	return s.q(ctx).QueryRowContext(ctx, `INSERT INTO lifecycle_outbox(event_key,objective_id,origin,payload,available_at,attempts)
		VALUES(?,?,'',?,?,1) RETURNING id`, key, batch.Objective, string(payload), lease.UnixMilli()).Scan(&batch.ID)
}

func (s *Store) FinishLifecycleDigestBatch(ctx context.Context, batch LifecycleDigestBatch, done int, at time.Time) error {
	_, err := s.q(ctx).ExecContext(ctx, `UPDATE lifecycle_outbox SET done=?,available_at=? WHERE id=? AND attempts=? AND done=0`,
		done, at.UnixMilli(), batch.ID, batch.Attempts)
	return err
}

func (s *Store) FinishLifecycleDigestSource(ctx context.Context, id int64) error {
	_, err := s.q(ctx).ExecContext(ctx, `UPDATE lifecycle_outbox SET done=1 WHERE id=? AND done=0`, id)
	return err
}
