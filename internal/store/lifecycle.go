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

// Pulse is the compact wait result.
type Pulse struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	Model      string `json:"model"`
	SHA        string `json:"sha"`
	QuestionID string `json:"question_id"`
}

type LifecyclePayload struct {
	Pulse
	CardID          string                `json:"card_id"`
	AttemptID       string                `json:"attempt_id"`
	NextCommand     string                `json:"next_command"`
	Category        string                `json:"category,omitempty"`
	Blocker         string                `json:"blocker,omitempty"`
	RequestedAction string                `json:"requested_action,omitempty"`
	Candidate       string                `json:"candidate,omitempty"`
	Digest          *LifecycleDigestEvent `json:"lifecycle_digest_event,omitempty"`
}

const (
	eventReworkLimit     = "rework_limit"
	eventChannelDegraded = "channel_degraded"
	LifecycleMaxAttempts = 3
	// LifecycleDelivered is lifecycle_outbox.done after a hop landed.
	LifecycleDelivered = 1
	// LifecycleFailed is lifecycle_outbox.done after attempts are exhausted.
	// DueLifecycle will not select it, and it is not left at done=0.
	LifecycleFailed = 2
	// LifecycleRetired marks a superseded row that must never be retried.
	LifecycleRetired = 3
)

type cardNote struct {
	card            model.Card
	kind            string
	reason          string
	questionID      string
	attempt         model.Attempt
	progress        bool
	category        string
	blocker         string
	requestedAction string
	candidate       string
	dedupe          string
}

// ProgressNotice is a host-verified blocked or decision_required signal.
// Card, attempt, and candidate are the host's values. This does not read
// an executor's own card, attempt, or candidate, and it does not change the card.
type ProgressNotice struct {
	Kind            string
	Category        string
	Blocker         string
	RequestedAction string
	Candidate       string
	Dedupe          string
}

// NoteProgressNotice queues one lifecycle notice for a blocked or
// decision_required signal. progress and any other kind queue nothing.
// An objective whose lifecycle events are off queues nothing either.
func (s *Store) NoteProgressNotice(ctx context.Context, card model.Card, attempt model.Attempt, notice ProgressNotice) error {
	switch notice.Kind {
	case "blocked", "decision_required":
	default:
		return nil
	}
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		s.queueCardNote(ctx, cardNote{
			card:            card,
			kind:            notice.Kind,
			reason:          progressNoticeReason(notice),
			attempt:         attempt,
			progress:        true,
			category:        notice.Category,
			blocker:         notice.Blocker,
			requestedAction: notice.RequestedAction,
			candidate:       notice.Candidate,
			dedupe:          notice.Dedupe,
		})
		return nil
	})
}

func progressNoticeReason(notice ProgressNotice) string {
	primary, secondary := notice.Blocker, notice.RequestedAction
	if notice.Kind == "decision_required" {
		primary, secondary = notice.RequestedAction, notice.Blocker
	}
	if strings.TrimSpace(primary) != "" {
		return primary
	}
	return secondary
}

// PublishCardNote is installed by notify for immediate best-effort delivery.
// Even without the hook, committed events remain available to the scheduler.
var PublishCardNote func(context.Context, *Store, int64)

var lifecycleNow = time.Now

func hasLifecycleStatus(status model.CardStatus) bool {
	switch status {
	case model.CardMerged, model.CardNeedsInput, model.CardFailed:
		return true
	default:
		return false
	}
}

// CardWaitState reads only the fields needed by wait and CardPulse.
func (s *Store) CardWaitState(ctx context.Context, id string) (model.Card, error) {
	return scanCardWaitState(s.q(ctx).QueryRowContext(ctx, cardWaitSelect+` WHERE id=?`, id))
}

const cardWaitSelect = `SELECT id, objective_id, status, wait_reason, wait_question_id FROM cards`

func scanCardWaitState(row scanner) (model.Card, error) {
	var card model.Card
	err := row.Scan(&card.ID, &card.Objective, &card.Status, &card.WaitReason, &card.WaitQuestionID)
	return card, err
}

// ListCardWaitStates avoids fetching claims and card bodies on each wait check.
func (s *Store) ListCardWaitStates(ctx context.Context, objectiveID string) ([]model.Card, error) {
	return s.listCardWaitStates(ctx, " WHERE objective_id=?", objectiveID)
}

// ListBackoffWaits keeps the deadline check global without reading payloads.
func (s *Store) ListBackoffWaits(ctx context.Context) ([]model.Card, error) {
	return s.listCardWaitStates(ctx, ` WHERE id IN (SELECT id FROM cards WHERE status='waiting')
		AND wait_reason GLOB 'backoff:*'`)
}

func (s *Store) listCardWaitStates(ctx context.Context, where string, args ...any) ([]model.Card, error) {
	rows, err := s.q(ctx).QueryContext(ctx, cardWaitSelect+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cards []model.Card
	for rows.Next() {
		card, err := scanCardWaitState(rows)
		if err != nil {
			return nil, err
		}
		cards = append(cards, card)
	}
	return cards, rows.Err()
}

func (s *Store) noteStatus(ctx context.Context, next model.Card) {
	if hasLifecycleStatus(next.Status) {
		s.queueCardNote(ctx, cardNote{card: next, kind: string(next.Status)})
	}
}

// NoteReworkLimit records the explicit rework decision, even if the card was already blocked.
func (s *Store) NoteReworkLimit(ctx context.Context, card model.Card, reason, questionID string) error {
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		s.queueCardNote(ctx, cardNote{card: card, kind: eventReworkLimit, reason: reason, questionID: questionID})
		return nil
	})
}

// NoteChannelDegraded records the attempt that caused the channel to degrade.
func (s *Store) NoteChannelDegraded(ctx context.Context, card model.Card, attempt model.Attempt, reason string) error {
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		s.queueCardNote(ctx, cardNote{card: card, kind: eventChannelDegraded, reason: reason, attempt: attempt})
		return nil
	})
}

func (s *Store) queueCardNote(ctx context.Context, note cardNote) {
	notes := ctx.Value(notesKey{}).(*commitNotes)
	notes.pending = append(notes.pending, note)
}

const effectiveEvents = `CASE o.events WHEN 'on' THEN 'on' WHEN 'blockers' THEN 'blockers' WHEN 'off' THEN 'off'
    ELSE CASE p.events WHEN 'on' THEN 'on' WHEN 'blockers' THEN 'blockers' ELSE 'off' END END`

// LifecycleQuestionTarget prefers the queued card question, even if answered
// since claim. Only an unbound row may fall back to a current open question.
func (s *Store) LifecycleQuestionTarget(ctx context.Context, claim LifecycleDelivery) (model.Question, string, error) {
	var q model.Question
	var p LifecyclePayload
	if err := json.Unmarshal([]byte(claim.Payload), &p); err != nil {
		return q, "", err
	}
	switch p.Status {
	case string(model.CardNeedsInput), eventReworkLimit, string(model.CardFailed):
	default:
		return q, "", nil
	}
	if p.CardID == "" {
		p.CardID = p.ID
	}
	var origin string
	err := s.q(ctx).QueryRowContext(ctx, `SELECT q.id, q.objective_id, q.scope_kind, q.kind, q.answer, COALESCE(r.origin,'')
		FROM cards c JOIN questions q ON q.scope=c.id AND q.scope_kind IN ('card','')
		LEFT JOIN objectives r ON r.id=q.objective_id
		WHERE c.objective_id=?1 AND c.id=?2 AND (q.answer='' OR q.id=?3)
		ORDER BY (q.id=?3) DESC, (q.id=c.wait_question_id) DESC, q.rowid DESC LIMIT 1`,
		claim.Objective, p.CardID, p.QuestionID).Scan(&q.ID, &q.Objective, &q.ScopeKind, &q.Kind, &q.Answer, &origin)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return q, origin, err
}

func (s *Store) persistLifecycle(ctx context.Context, note cardNote) (int64, error) {
	var origin, events string
	err := s.q(ctx).QueryRowContext(ctx, `SELECT o.origin, `+effectiveEvents+` FROM objectives o
        LEFT JOIN projects p ON p.id=o.project_id WHERE o.id=?`, note.card.Objective).Scan(&origin, &events)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if events == "off" || strings.TrimSpace(origin) == "" {
		return 0, nil
	}
	if events == "blockers" {
		switch note.kind {
		case string(model.CardMerged), eventChannelDegraded:
			return 0, nil
		}
	}
	pulse, attempt, cardQuestion, err := s.cardPulse(ctx, note.card)
	if err != nil {
		return 0, err
	}
	pulse.Status = note.kind
	if note.reason != "" {
		pulse.Reason = note.reason
	}
	if note.attempt.ID != "" {
		attempt = note.attempt
		pulse.Model = attempt.Route.Model
		pulse.SHA = firstCommit(attempt.HeadCommit, attempt.BaseCommit)
	}
	attemptID := attempt.ID
	episode := attemptID
	if note.kind == eventReworkLimit {
		pulse.QuestionID = note.questionID
		episode = note.questionID
	} else if note.kind == string(model.CardNeedsInput) && pulse.QuestionID != "" {
		episode = pulse.QuestionID
	}
	candidate := ""
	if note.progress {
		// The signal is not a card transition and not a pending question.
		pulse.QuestionID = ""
		pulse.Reason = note.reason
		candidate = note.candidate
		if candidate != "" {
			pulse.SHA = candidate
		} else {
			candidate = pulse.SHA
		}
		episode = attemptID
	}
	pulse.Reason = compactReason(pulse.Reason)
	var key []byte
	if note.progress {
		identity := note.dedupe
		if identity == "" {
			identity = note.candidate + "\n" + note.category + "\n" + note.blocker + "\n" + note.requestedAction
		}
		key, err = json.Marshal([]string{pulse.ID, pulse.Status, attemptID, identity})
	} else {
		key, err = json.Marshal([]string{pulse.ID, pulse.Status, episode})
	}
	if err != nil {
		return 0, err
	}
	var digest *LifecycleDigestEvent
	if events == "on" && !(note.kind == string(model.CardFailed) && cardQuestion) {
		digest, err = s.lifecycleDigestEvent(ctx, note, pulse, attempt)
		if err != nil {
			return 0, err
		}
	}
	body, err := json.Marshal(LifecyclePayload{
		Pulse: pulse, CardID: note.card.ID, AttemptID: attemptID,
		NextCommand:     lifecycleNextCommand(note.card.ID, pulse.QuestionID),
		Category:        note.category,
		Blocker:         note.blocker,
		RequestedAction: note.requestedAction,
		Candidate:       candidate,
		Digest:          digest,
	})
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.q(ctx).QueryRowContext(ctx, `INSERT INTO lifecycle_outbox(event_key, objective_id, origin, payload)
		VALUES(?,?,?,?) ON CONFLICT(event_key) DO NOTHING RETURNING id`,
		string(key), note.card.Objective, origin, string(body)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, err
}

func lifecycleNextCommand(cardID, questionID string) string {
	if questionID != "" {
		return "cardex --json question show -- " + lifecycleCommandArg(questionID)
	}
	return "cardex --json card show --brief -- " + lifecycleCommandArg(cardID)
}

func lifecycleCommandArg(id string) string {
	if id != "" && strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.')
	}) == -1 {
		return id
	}
	return "'" + strings.ReplaceAll(id, "'", "'\"'\"'") + "'"
}

// CardPulse reports observed attempt metadata and unanswered question, if any.
func (s *Store) CardPulse(ctx context.Context, card model.Card) (Pulse, error) {
	pulse, _, _, err := s.cardPulse(ctx, card)
	return pulse, err
}

func (s *Store) cardPulse(ctx context.Context, card model.Card) (Pulse, model.Attempt, bool, error) {
	pulse := Pulse{ID: card.ID, Status: string(card.Status), Reason: card.WaitReason}
	attempt, err := scanAttempt(s.q(ctx).QueryRowContext(ctx, attemptSelect+
		` WHERE card_id=? ORDER BY attempt_index DESC, ended_at DESC, id DESC LIMIT 1`, card.ID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return pulse, attempt, false, err
	}
	pulse.Model = attempt.Route.Model
	pulse.SHA = firstCommit(attempt.HeadCommit, attempt.BaseCommit)
	question, err := s.pendingLifecycleQuestion(ctx, card.Objective, card.ID, card.WaitQuestionID)
	if err != nil {
		return pulse, attempt, false, err
	}
	pulse.QuestionID = question.ID
	if pulse.Reason == "" {
		switch card.Status {
		case model.CardNeedsInput:
			pulse.Reason = question.Text
			if pulse.Reason == "" {
				pulse.Reason = attempt.ErrorExcerpt
			}
		case model.CardFailed:
			pulse.Reason = attempt.ErrorExcerpt
		}
	}
	pulse.Reason = compactReason(pulse.Reason)
	cardQuestion := question.ID != "" && question.Scope == card.ID && (question.ScopeKind == "card" || question.ScopeKind == "")
	return pulse, attempt, cardQuestion, nil
}

// ObjectivePulse uses the objective's latest observed attempt when its own state is reported.
func (s *Store) ObjectivePulse(ctx context.Context, obj model.Objective) (Pulse, error) {
	pulse := Pulse{ID: obj.ID, Status: string(obj.Status)}
	err := s.q(ctx).QueryRowContext(ctx, `SELECT a.model, COALESCE(NULLIF(a.head_commit,''), a.base_commit)
		FROM attempts a JOIN cards c ON c.id=a.card_id WHERE c.objective_id=?
		ORDER BY a.started_at DESC, a.ended_at DESC, a.id DESC LIMIT 1`, obj.ID).Scan(&pulse.Model, &pulse.SHA)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return pulse, err
	}
	question, err := s.pendingLifecycleQuestion(ctx, obj.ID, "", "")
	pulse.QuestionID = question.ID
	return pulse, err
}

func compactReason(reason string) string {
	const limit = 512
	runes := []rune(strings.Join(strings.Fields(reason), " "))
	if len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return string(runes)
}

func firstCommit(head, base string) string {
	if head != "" {
		return head
	}
	return base
}

func (s *Store) pendingLifecycleQuestion(ctx context.Context, objectiveID, cardID, boundID string) (model.Question, error) {
	var q model.Question
	// An answered bound question must not be replaced by an unrelated pending one.
	err := s.q(ctx).QueryRowContext(ctx, `SELECT id, scope, scope_kind, text FROM questions
		WHERE answer='' AND ((?3<>'' AND id=?3 AND scope=?2)
			OR (?3='' AND ((objective_id=?1 AND (scope IN ('', ?1, ?2) OR ?2=''))
				OR (?2<>'' AND scope_kind='card' AND scope=?2))))
		ORDER BY (scope=?2) DESC, rowid DESC LIMIT 1`, objectiveID, cardID, boundID).
		Scan(&q.ID, &q.Scope, &q.ScopeKind, &q.Text)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return q, err
}

// LifecycleDelivery is a claimed event. Attempts is also the claim version.
type LifecycleDelivery struct {
	Objective string
	Origin    string
	Payload   string
	Attempts  int
}

// LifecycleState is one outbox row. Done is 0 while it can still be claimed,
// LifecycleDelivered after delivery, LifecycleFailed after exhausting retries,
// or 3 when retired without delivery.
type LifecycleState struct {
	ID        int64
	Objective string
	Origin    string
	Payload   string
	Attempts  int
	Done      int
}

// Question coverage is decided per destination, after resolving both routes.
const lifecycleCanDeliver = `CASE ` + effectiveEvents + `
    WHEN 'on' THEN 1
    WHEN 'blockers' THEN json_extract(l.payload,'$.status') IN
        ('blocked','decision_required','needs_input','rework_limit','failed') END`

// A pulse may mention a pending objective question for context. Only a
// blocker for the question's own card becomes obsolete with its answer.
const lifecycleAnsweredBinding = `q.id=json_extract(l.payload,'$.question_id') AND q.answer<>''
	AND json_extract(l.payload,'$.status') IN ('needs_input','rework_limit','failed')
	AND q.scope_kind IN ('card','')
	AND q.scope=COALESCE(NULLIF(json_extract(l.payload,'$.card_id'),''),json_extract(l.payload,'$.id'))`

const lifecycleAnswered = `EXISTS (SELECT 1 FROM questions q WHERE ` + lifecycleAnsweredBinding + `)`

// RetireLifecycleForQuestion joins the answer transaction, including leased rows.
func (s *Store) RetireLifecycleForQuestion(ctx context.Context, questionID string) (int64, error) {
	if questionID == "" {
		return 0, nil
	}
	return s.retireLifecycle(ctx, questionID, "answered", `json_extract(l.payload,'$.question_id')=? AND `+lifecycleAnswered, questionID)
}

// RetireLifecycleClaim also handles late bindings absent from the queued payload.
func (s *Store) RetireLifecycleClaim(ctx context.Context, id int64, attempt int, questionID, reason string) error {
	_, err := s.retireLifecycle(ctx, questionID, reason, `id=? AND attempts=?`, id, attempt)
	return err
}

func (s *Store) retireLifecycle(ctx context.Context, questionID, reason, where string, args ...any) (int64, error) {
	var ids []int64
	err := s.WithWriteTx(ctx, func(tx context.Context) error {
		rows, err := s.q(tx).QueryContext(tx, `UPDATE lifecycle_outbox AS l SET done=3 WHERE done=0 AND `+where+` RETURNING id`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		raw, err := json.Marshal(map[string]string{"question_id": questionID, "reason": reason})
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.AppendEvent(tx, &model.Event{Entity: fmt.Sprintf("lifecycle:%d", id), Type: "lifecycle_retired", Data: raw}); err != nil {
				return err
			}
		}
		return nil
	})
	return int64(len(ids)), err
}

const lifecycleDecision = `(SELECT ` + lifecycleCanDeliver + ` FROM objectives o LEFT JOIN projects p ON p.id=o.project_id
    WHERE o.id=l.objective_id AND o.origin=l.origin)`

const lifecycleOrdinary = `json_extract(payload,'$.lifecycle_digest_event') IS NULL
	AND json_extract(payload,'$.lifecycle_digest_batch') IS NULL`

const lifecycleAvailable = `done=0 AND attempts < ? AND available_at <= ? AND ` + lifecycleOrdinary
const dueLifecycleSQL = `SELECT l.id, ` + lifecycleDecision + `, q.id
	FROM lifecycle_outbox l LEFT JOIN questions q ON ` + lifecycleAnsweredBinding + `
	WHERE l.done=0 AND (q.id IS NOT NULL OR (` + lifecycleAvailable + `)) ORDER BY l.id`
const stuckLifecycleSQL = lifecycleStateSelect + ` WHERE done=0 AND attempts>=? AND available_at<=? AND ` + lifecycleOrdinary + ` ORDER BY id`

// DueLifecycle lists events available for delivery or retry and retires
// available rows suppressed by the current blockers policy.
func (s *Store) DueLifecycle(ctx context.Context, now time.Time) ([]int64, error) {
	rows, err := s.q(ctx).QueryContext(ctx, dueLifecycleSQL,
		LifecycleMaxAttempts, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	var suppressed bool
	answered := map[string]bool{}
	for rows.Next() {
		var id int64
		var deliver sql.NullBool
		var question sql.NullString
		if err := rows.Scan(&id, &deliver, &question); err != nil {
			return nil, err
		}
		if question.Valid {
			answered[question.String] = true
		} else if deliver.Bool {
			ids = append(ids, id)
		} else if deliver.Valid {
			suppressed = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for id := range answered {
		if _, err := s.RetireLifecycleForQuestion(ctx, id); err != nil {
			return nil, err
		}
	}
	// Retire skipped rows once. Recheck policy and lease after releasing the cursor.
	if suppressed {
		if _, err := s.q(ctx).ExecContext(ctx, `UPDATE lifecycle_outbox AS l SET done=? WHERE `+lifecycleAvailable+
			` AND `+lifecycleDecision+`=0`, LifecycleRetired, LifecycleMaxAttempts, now.UnixMilli()); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// ClaimLifecycle advances the attempt count before calling the adapter. The
// lease lets a later tick retry an event if the delivery process exited.
func (s *Store) ClaimLifecycle(ctx context.Context, id int64, now, leaseUntil time.Time) (LifecycleDelivery, error) {
	var delivery LifecycleDelivery
	err := s.q(ctx).QueryRowContext(ctx, `UPDATE lifecycle_outbox AS l SET attempts=attempts+1, available_at=?
		WHERE id=? AND `+lifecycleAvailable+` AND `+lifecycleDecision+` AND NOT `+lifecycleAnswered+` RETURNING objective_id, origin, payload, attempts`,
		leaseUntil.UnixMilli(), id, LifecycleMaxAttempts, now.UnixMilli()).
		Scan(&delivery.Objective, &delivery.Origin, &delivery.Payload, &delivery.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		// A different writer may have answered between the scan and claim.
		var questionID string
		check := s.q(ctx).QueryRowContext(ctx, `SELECT json_extract(payload,'$.question_id')
			FROM lifecycle_outbox l WHERE id=? AND done=0 AND `+lifecycleAnswered, id).Scan(&questionID)
		if check == nil {
			_, check = s.RetireLifecycleForQuestion(ctx, questionID)
		}
		if check != nil && !errors.Is(check, sql.ErrNoRows) {
			return delivery, check
		}
	}
	return delivery, err
}

func (s *Store) FinishLifecycle(ctx context.Context, id int64, claim int, delivered bool, retryAt time.Time) error {
	// done=0 keeps a later FailLifecycle from being reopened by a stale retry write.
	_, err := s.q(ctx).ExecContext(ctx, `UPDATE lifecycle_outbox SET done=?, available_at=? WHERE id=? AND attempts=? AND done=0`,
		delivered, retryAt.UnixMilli(), id, claim)
	return err
}

// FailLifecycle marks one pending row failed and reports whether this call
// changed it. The update matches only done=0, so a row already delivered or
// already failed stays as it is. Callers record a failure only when it reports
// true; a stale stuck snapshot and a second sweep then leave no extra event.
func (s *Store) FailLifecycle(ctx context.Context, id int64) (bool, error) {
	res, err := s.q(ctx).ExecContext(ctx, `UPDATE lifecycle_outbox SET done=? WHERE id=? AND done=0`,
		LifecycleFailed, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

const lifecycleStateSelect = `SELECT id, objective_id, origin, payload, attempts, done FROM lifecycle_outbox`

// ListLifecycle returns every outbox row, oldest first.
func (s *Store) ListLifecycle(ctx context.Context) ([]LifecycleState, error) {
	return s.listLifecycle(ctx, lifecycleStateSelect+` ORDER BY id`)
}

// StuckLifecycle returns unmarked rows that used their attempt budget and whose
// claim lease has expired. available_at is that lease. Its writer uses the wall
// clock, so this check does too. An in-flight final attempt still owns the
// lease; failing it blocks FinishLifecycle, which records a result only while done=0.
func (s *Store) StuckLifecycle(ctx context.Context) ([]LifecycleState, error) {
	return s.listLifecycle(ctx, stuckLifecycleSQL,
		LifecycleMaxAttempts, time.Now().UnixMilli())
}

func (s *Store) listLifecycle(ctx context.Context, query string, args ...any) ([]LifecycleState, error) {
	rows, err := s.q(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LifecycleState
	for rows.Next() {
		var row LifecycleState
		if err := rows.Scan(&row.ID, &row.Objective, &row.Origin, &row.Payload, &row.Attempts, &row.Done); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
