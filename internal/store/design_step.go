package store

import (
	"context"

	"github.com/OttoPrua/Cardex/internal/model"
)

const stepCardsSQL = `SELECT id,objective_id,node_id,kind,status,requires,wait_reason,deps,strict_deps,
    base,author_family,soft_tokens,hard_tokens FROM cards WHERE objective_id=? ORDER BY id`

// ListStepCards is a read-only projection for design, breaker and batch
// decisions. Always fetch the complete card before a whole-row update.
func (s *Store) ListStepCards(ctx context.Context, objective string) ([]model.Card, error) {
	rows, err := s.q(ctx).QueryContext(ctx, stepCardsSQL, objective)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cards []model.Card
	for rows.Next() {
		var c model.Card
		var requires, deps string
		if err := rows.Scan(&c.ID, &c.Objective, &c.Node, &c.Kind, &c.Status, &requires, &c.WaitReason, &deps, &c.StrictDeps,
			&c.Base, &c.AuthorFamily, &c.Budget.SoftTokens, &c.Budget.HardTokens); err != nil {
			return nil, err
		}
		if err := parseJSON(requires, &c.Requires); err != nil {
			return nil, err
		}
		if err := parseJSON(deps, &c.Deps); err != nil {
			return nil, err
		}
		readStrictDependencies(&c)
		cards = append(cards, c)
	}
	return cards, rows.Err()
}

// ListDesignCards also supplies claims for unmerged design-file checks.
func (s *Store) ListDesignCards(ctx context.Context, objective string) ([]model.Card, error) {
	cards, err := s.ListStepCards(ctx, objective)
	if err != nil {
		return nil, err
	}
	return cards, s.loadClaimsForCards(ctx, cards)
}

const stepAttemptsSQL = `SELECT a.id,a.card_id,a.attempt_index,a.base_commit,a.started_at,a.ended_at,
    a.usage,a.outcome,a.error_class,a.error_excerpt FROM attempts a
    JOIN cards c ON c.id=a.card_id WHERE c.objective_id=? ORDER BY a.card_id,a.id`

// ListStepAttempts reads breaker, spend and batch-verdict inputs without
// decoding historical routing decisions. The caller upgrades to full attempts
// before acting on any possible pending disposition or subscription retry.
func (s *Store) ListStepAttempts(ctx context.Context, objective string) ([]model.Attempt, error) {
	rows, err := s.q(ctx).QueryContext(ctx, stepAttemptsSQL, objective)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Attempt
	for rows.Next() {
		var a model.Attempt
		var started, ended, usage string
		if err := rows.Scan(&a.ID, &a.Card, &a.Index, &a.BaseCommit, &started, &ended, &usage,
			&a.Outcome, &a.ErrorClass, &a.ErrorExcerpt); err != nil {
			return nil, err
		}
		if err := parseJSON(usage, &a.Usage); err != nil {
			return nil, err
		}
		if a.StartedAt, err = parseTime(started); err != nil {
			return nil, err
		}
		if a.EndedAt, err = parseTime(ended); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DesignTerminal identifies work that may need absorption. The first ID
// at the highest attempt index wins, just as in ListAttempts + currentAttempt.
type DesignTerminal struct {
	ID         string
	Kind       model.CardKind
	Status     model.CardStatus
	Outcome    model.Outcome
	Consumed   bool
	Unanswered bool
}

const designTerminalsSQL = `SELECT c.id,c.kind,c.status,coalesce(a.outcome,''),
    EXISTS (SELECT 1 FROM events WHERE entity=coalesce('attempt:'||a.id,'card:'||c.id)
        AND event_type IN (?2,?3))
    OR (a.id IS NULL AND EXISTS (SELECT 1 FROM events WHERE entity='card:'||c.id AND event_type=?4)),
    CASE WHEN c.kind='research' THEN EXISTS (
        SELECT 1 FROM events WHERE entity=coalesce('attempt:'||a.id,'card:'||c.id) AND event_type=?5)
    ELSE 0 END
    FROM cards c LEFT JOIN attempts a ON a.id=(
        SELECT id FROM attempts WHERE card_id=c.id ORDER BY attempt_index DESC,id LIMIT 1)
    WHERE c.objective_id=?1 AND (c.status IN ('done','merged','failed','canceled')
        OR (c.status='merge_queued' AND c.kind IN ('research','spike')))
    ORDER BY c.id`

func (s *Store) ListDesignTerminals(ctx context.Context, objective, absorbed, blocked, continued, unanswered string) ([]DesignTerminal, error) {
	rows, err := s.q(ctx).QueryContext(ctx, designTerminalsSQL, objective, absorbed, blocked, continued, unanswered)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DesignTerminal
	for rows.Next() {
		var item DesignTerminal
		if err := rows.Scan(&item.ID, &item.Kind, &item.Status, &item.Outcome, &item.Consumed, &item.Unanswered); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

const hasEventSQL = `SELECT EXISTS(SELECT 1 FROM events WHERE entity=? AND event_type=?)`

func (s *Store) HasEvent(ctx context.Context, entity, typ string) (bool, error) {
	var yes bool
	err := s.q(ctx).QueryRowContext(ctx, hasEventSQL, entity, typ).Scan(&yes)
	return yes, err
}

const entityEventsSQL = `SELECT id,ts,entity,event_type,data FROM events WHERE entity=? AND event_type=?` + eventTimeOrder

// ListEntityEvents narrows ListEvents before reading or sorting payloads.
func (s *Store) ListEntityEvents(ctx context.Context, entity, typ string) ([]model.Event, error) {
	return s.listEvents(ctx, entityEventsSQL, entity, typ)
}

const nodeMergeTimesSQL = `SELECT id,ts,entity,event_type,'{}' FROM events
    WHERE event_type='merge_success' AND entity IN (
        SELECT 'card:'||id FROM cards WHERE objective_id=? AND node_id=?
        AND (status='merged' OR EXISTS (SELECT 1 FROM attempts WHERE card_id=cards.id)))`

// NodeMergeTimes supplies breaker anchors. Only the maximum timestamp per
// card matters, so neither payloads nor a chronological sort are needed.
func (s *Store) NodeMergeTimes(ctx context.Context, objective, node string) ([]model.Event, error) {
	return s.listEvents(ctx, nodeMergeTimesSQL, objective, node)
}

// Advance only uses existence for attempt dispositions and objective markers,
// and timestamps for merges. Orphan plan splits still belong to this pass.
const stepEventsSQL = `SELECT id,ts,entity,event_type,
    CASE WHEN event_type IN ('plan_split','replan_consumed')
        THEN data ELSE '{}' END
    FROM events WHERE
        (entity='objective:'||?1 AND event_type IN ('config_warning','budget_reminder',?2))
        OR (event_type='merge_success' AND entity IN (SELECT 'card:'||id FROM cards WHERE objective_id=?1))
        OR (event_type IN ('reopen_gap','replan_consumed') AND entity IN (SELECT 'node:'||id FROM design_nodes WHERE objective_id=?1))
        OR (event_type IN (?3,?4,?5,?6,?7,?8) AND entity IN (
            SELECT 'attempt:'||a.id FROM cards c JOIN attempts a ON a.card_id=c.id WHERE c.objective_id=?1))
        OR (event_type='plan_split' AND entity >= 'card:' AND entity < 'card;'
            AND NOT EXISTS (SELECT 1 FROM cards WHERE id=substr(events.entity,6) AND objective_id<>?1))` + eventTimeOrder

func (s *Store) ListStepEvents(ctx context.Context, objective string, dispositions [6]string) ([]model.Event, error) {
	return s.listEvents(ctx, stepEventsSQL, objective, model.EventOptionalComparisonCompletion,
		dispositions[0], dispositions[1], dispositions[2], dispositions[3], dispositions[4], dispositions[5])
}

const noticeEventsSQL = `SELECT id,ts,entity,event_type,data FROM events
    WHERE event_type IN ('notice_due','notice_delivered') AND entity >= 'notice:' AND entity < 'notice;'` + eventTimeOrder

func (s *Store) ListNoticeEvents(ctx context.Context) ([]model.Event, error) {
	return s.listEvents(ctx, noticeEventsSQL)
}

// A negative answer only skips work. A positive answer still needs the full,
// fresh completion snapshot and all writer-side checks. Needs-input comparisons,
// scheduled rankings and operator dispositions require the original evaluator.
const mayCompleteSQL = `SELECT status <> 'active'
    OR EXISTS(SELECT 1 FROM events WHERE entity='objective:'||?1 AND event_type IN (?2,?3,?4))
    OR (EXISTS(SELECT 1 FROM design_nodes WHERE objective_id=?1)
        AND NOT EXISTS(SELECT 1 FROM design_nodes WHERE objective_id=?1 AND status<>'frozen')
        AND (EXISTS(SELECT 1 FROM cards WHERE objective_id=?1 AND status='needs_input' AND wait_reason IN (?5,?6))
            OR NOT EXISTS(SELECT 1 FROM cards WHERE objective_id=?1
                AND status NOT IN ('done','merged')
                AND NOT (kind='ranking' AND id GLOB 'sch-ranking-*')
                AND NOT (status IN ('failed','canceled') AND EXISTS(
                    SELECT 1 FROM events WHERE entity='objective:'||?1 AND event_type=?7)))))
    FROM objectives WHERE id=?1`

func (s *Store) MayComplete(ctx context.Context, objective, gitUnknown, disposition string) (bool, error) {
	var yes bool
	err := s.q(ctx).QueryRowContext(ctx, mayCompleteSQL, objective, model.EventOptionalGitEntry, model.EventOptionalGitEntryClosed,
		gitUnknown, model.CompatibleRuntimeHold, StrictComparisonDisabled, disposition).Scan(&yes)
	return yes, err
}
