package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func prepareCard(c *model.Card) error {
	if c == nil {
		return fmt.Errorf("nil card")
	}
	id, err := ensureID(c.ID, "c")
	if err != nil {
		return err
	}
	c.ID = id
	if !c.Kind.Valid() {
		return invalid("card kind", c.Kind)
	}
	if !c.Tier.Valid() {
		return invalid("tier", c.Tier)
	}
	if !c.Status.Valid() {
		return invalid("card status", c.Status)
	}
	if c.Status != model.CardNeedsInput {
		c.WaitQuestionID = ""
	}
	switch c.Sandbox {
	case "", "on", "off":
	default:
		return invalid("card sandbox", c.Sandbox)
	}
	if err := normReview("card review", &c.Review, false); err != nil {
		return err
	}
	c.Requires = normStrings(c.Requires)
	c.Deps = normStrings(c.Deps)
	if c.ID == strictRuntimeGuard {
		return fmt.Errorf("reserved card id %q", c.ID)
	}
	for _, id := range c.Deps {
		if strings.TrimSpace(id) == strictRuntimeGuard {
			return fmt.Errorf("reserved dependency id %q", id)
		}
	}
	c.Acceptance = normStrings(c.Acceptance)
	if c.Claims == nil {
		c.Claims = []model.Claim{}
	}
	for i := range c.Claims {
		c.Claims[i].Card = c.ID
		if c.Claims[i].Path == "" {
			return fmt.Errorf("claim path required")
		}
		cid, err := ensureID(c.Claims[i].ID, "cl")
		if err != nil {
			return err
		}
		c.Claims[i].ID = cid
	}
	return nil
}

func (s *Store) CreateCard(ctx context.Context, c *model.Card) error {
	if err := prepareCard(c); err != nil {
		return err
	}
	return s.WithTx(ctx, func(ctx context.Context) error {
		if err := s.insertCard(ctx, c); err != nil {
			return err
		}
		for i := range c.Claims {
			if err := s.insertClaim(ctx, &c.Claims[i]); err != nil {
				return err
			}
		}
		if err := s.recordManualPin(ctx, c); err != nil {
			return err
		}
		s.noteStatus(ctx, *c)
		return nil
	})
}

func (s *Store) insertCard(ctx context.Context, c *model.Card) error {
	requires, err := mustJSON(c.Requires)
	if err != nil {
		return err
	}
	deps, err := mustJSON(storedDependencies(*c))
	if err != nil {
		return err
	}
	acceptance, err := mustJSON(c.Acceptance)
	if err != nil {
		return err
	}
	legacy, err := mustJSON(c.Legacy)
	if err != nil {
		return err
	}
	_, err = s.q(ctx).ExecContext(ctx, `INSERT INTO cards(id, objective_id, node_id, kind, title, body, tier, requires, deps, acceptance, base, status, wait_reason, rework_count, legacy, channel, model, rework_note, author_family, soft_tokens, hard_tokens, sandbox, review, changed_at, wait_question_id, strict_deps) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.Objective, c.Node, string(c.Kind), c.Title, c.Body, wireTier(c.Tier), requires, deps, acceptance, c.Base, string(c.Status), c.WaitReason, c.ReworkCount, legacy, c.Channel, c.Model, c.ReworkNote, c.AuthorFamily, c.Budget.SoftTokens, c.Budget.HardTokens, c.Sandbox, c.Review, formatTime(time.Now()), c.WaitQuestionID, c.StrictDeps)
	return err
}

func (s *Store) GetCard(ctx context.Context, id string) (model.Card, error) {
	row := s.q(ctx).QueryRowContext(ctx, s.cardSelect()+` WHERE id=?`, id)
	c, err := scanCard(row)
	if err != nil {
		return c, err
	}
	c.Claims, err = s.claimsFor(ctx, c.ID)
	if err != nil {
		return c, err
	}
	if err = s.loadManualPin(ctx, &c); err != nil {
		return c, err
	}
	err = s.loadCardSpeed(ctx, &c)
	return c, err
}

// ExecutionDependencyBlocker checks the current stored statuses and returns the
// first unsatisfied execution dependency (not a review or repair subject).
func (s *Store) ExecutionDependencyBlocker(ctx context.Context, card model.Card) (string, error) {
	for _, id := range card.ExecutionDependencyIDs() {
		dep, err := s.GetCard(ctx, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if reason := card.DependencyBlocker(id, dep); reason != "" {
			return reason, nil
		}
	}
	return "", nil
}

func (s *Store) UpdateCard(ctx context.Context, c *model.Card) error {
	if c == nil || c.ID == "" {
		return fmt.Errorf("card id required")
	}
	saved := c.ID
	if err := prepareCard(c); err != nil {
		return err
	}
	if c.ID != saved {
		return fmt.Errorf("card id changed")
	}
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		previous, err := s.GetCard(ctx, c.ID)
		if err != nil {
			return err
		}
		definitionChanged := !reflect.DeepEqual(previous, *c)
		requires, err := mustJSON(c.Requires)
		if err != nil {
			return err
		}
		deps, err := mustJSON(storedDependencies(*c))
		if err != nil {
			return err
		}
		acceptance, err := mustJSON(c.Acceptance)
		if err != nil {
			return err
		}
		if !slices.Equal(previous.Acceptance, c.Acceptance) {
			shot, err := s.SingleShot(ctx, c.ID)
			if err != nil {
				return err
			}
			if shot.Enabled() {
				return fmt.Errorf("single-shot spike verifier is immutable")
			}
		}
		legacy, err := mustJSON(c.Legacy)
		if err != nil {
			return err
		}
		q := `UPDATE cards SET objective_id=?, node_id=?, kind=?, title=?, body=?, tier=?, requires=?, deps=?, acceptance=CASE WHEN EXISTS(SELECT 1 FROM single_shot_spikes WHERE card_id=cards.id) THEN '[]' ELSE ? END, base=?, status=?, wait_reason=?, rework_count=?, legacy=?, channel=?, model=?, rework_note=?, author_family=?, soft_tokens=?, hard_tokens=?, review=?, wait_question_id=?, strict_deps=?,
			changed_at=CASE WHEN ? THEN ? ELSE changed_at END WHERE id=?`
		args := []any{c.Objective, c.Node, string(c.Kind), c.Title, c.Body, wireTier(c.Tier), requires, deps, acceptance, c.Base, string(c.Status), c.WaitReason, c.ReworkCount, legacy, c.Channel, c.Model, c.ReworkNote, c.AuthorFamily, c.Budget.SoftTokens, c.Budget.HardTokens, c.Review, c.WaitQuestionID, c.StrictDeps, definitionChanged, formatTime(time.Now()), c.ID}
		var transitioned bool
		if hasLifecycleStatus(c.Status) {
			res, err := s.q(ctx).ExecContext(ctx, q+` AND (status<>? OR wait_question_id<>?)`, append(args, c.Status, c.WaitQuestionID)...)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			transitioned = n != 0
		}
		if !transitioned {
			if err := rowsAffected(s.q(ctx).ExecContext(ctx, q, args...)); err != nil {
				return err
			}
		}
		if _, err := s.q(ctx).ExecContext(ctx, `DELETE FROM claims WHERE card_id=?`, c.ID); err != nil {
			return err
		}
		for i := range c.Claims {
			if err := s.insertClaim(ctx, &c.Claims[i]); err != nil {
				return err
			}
		}
		if transitioned {
			s.noteStatus(ctx, *c)
		}
		return nil
	})
}

func (s *Store) DeleteCard(ctx context.Context, id string) error {
	return s.WithTx(ctx, func(ctx context.Context) error {
		if _, err := s.q(ctx).ExecContext(ctx, `DELETE FROM claims WHERE card_id=?`, id); err != nil {
			return err
		}
		res, err := s.q(ctx).ExecContext(ctx, `DELETE FROM cards WHERE id=?`, id)
		return rowsAffected(res, err)
	})
}

const cardSelect = `SELECT id, objective_id, node_id, kind, title, body, tier, requires, deps, acceptance, base, status, wait_reason, rework_count, legacy, channel, model, rework_note, author_family, soft_tokens, hard_tokens, sandbox, review, wait_question_id, strict_deps FROM cards`

// A process already connected before migration still sees an empty
// acceptance in the legacy cards column. Only the protected-aware reader
// resolves the frozen verifier, so the legacy harvester cannot execute it.
func (s *Store) cardSelect() string {
	if s == nil || !s.singleShotProjection {
		return cardSelect
	}
	return strings.Replace(cardSelect, ", acceptance,", ", COALESCE((SELECT ss.acceptance FROM single_shot_spikes ss WHERE ss.card_id=cards.id),cards.acceptance),", 1)
}

func (s *Store) ListCards(ctx context.Context, objectiveID string) ([]model.Card, error) {
	return s.listCards(ctx, objectiveID, nil)
}

// ListDispatchCards selects IDs before loading card bodies, claims and pins.
// Occupants, unstarted preparations and unclaimed single shots need attention
// even when their objective or card has since been stopped.
func (s *Store) ListDispatchCards(ctx context.Context) ([]model.Card, error) {
	return s.queryCards(ctx, s.cardSelect()+` WHERE id IN (
		SELECT id FROM cards WHERE status IN ('running','harvesting')
		UNION ALL
		SELECT id FROM cards WHERE status IN ('ready','waiting') AND objective_id IN (
			SELECT id FROM objectives WHERE status IN ('active','done_candidate'))
		UNION ALL
		SELECT card_id FROM attempts WHERE outcome='' AND exited=0 AND ended_at='' AND pid=0
		UNION ALL
		SELECT card_id FROM single_shot_spikes WHERE attempt_id IS NOT NULL AND host_claimed=0 AND stopped=0
	) ORDER BY id`)
}

// Select ready IDs from the covering index before reading kind and channel.
const readyChannelsQuery = `SELECT DISTINCT channel FROM cards
	WHERE id IN (SELECT id FROM cards WHERE status='ready') AND kind<>'backlog'`

// ReadyChannels preserves the global demand check for backlog fill, including
// ready cards outside the dispatch set. An empty channel claims any channel.
func (s *Store) ReadyChannels(ctx context.Context) (map[string]bool, error) {
	rows, err := s.q(ctx).QueryContext(ctx, readyChannelsQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var channel string
		if err := rows.Scan(&channel); err != nil {
			return nil, err
		}
		out[channel] = true
	}
	return out, rows.Err()
}

// ListCardsChangedSince includes card and attempt writes after since. For
// historical rows, the stored attempt times and status events provide evidence.
func (s *Store) ListCardsChangedSince(ctx context.Context, objectiveID string, since time.Time) ([]model.Card, error) {
	return s.listCards(ctx, objectiveID, &since)
}

func (s *Store) listCards(ctx context.Context, objectiveID string, since *time.Time) ([]model.Card, error) {
	var conditions []string
	var args []any
	if objectiveID != "" {
		conditions = append(conditions, `objective_id=?`)
		args = append(args, objectiveID)
	}
	if since != nil {
		// Stored times are UTC. Stripping Z makes the exact-second value sort
		// before a fractional value in the same second, at nanosecond precision.
		cutoff := strings.TrimSuffix(since.UTC().Format(time.RFC3339Nano), "Z")
		conditions = append(conditions, `(rtrim(cards.changed_at, 'Z') > ?
			OR EXISTS (SELECT 1 FROM attempts a WHERE a.card_id=cards.id AND (
				rtrim(a.changed_at, 'Z') > ? OR rtrim(a.started_at, 'Z') > ? OR rtrim(a.ended_at, 'Z') > ?))
			OR EXISTS (SELECT 1 FROM events e WHERE e.entity='card:' || cards.id
				AND e.event_type IN ('origin', 'card_created', 'card_status', 'card_marked_merged', 'merge_success') AND rtrim(e.ts, 'Z') > ?))`)
		args = append(args, cutoff, cutoff, cutoff, cutoff, cutoff)
	}
	q := s.cardSelect()
	if len(conditions) > 0 {
		q += ` WHERE ` + strings.Join(conditions, ` AND `)
	}
	q += ` ORDER BY id`
	return s.queryCards(ctx, q, args...)
}

func (s *Store) queryCards(ctx context.Context, q string, args ...any) ([]model.Card, error) {
	rows, err := s.q(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Card{}
	for rows.Next() {
		item, err := scanCard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := s.loadClaimsForCards(ctx, out); err != nil {
		return nil, err
	}
	if err := s.loadManualPins(ctx, out); err != nil {
		return nil, err
	}
	if err := s.loadCardSpeeds(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

const idBatchSize = 400

func (s *Store) loadClaimsForCards(ctx context.Context, cards []model.Card) error {
	if len(cards) == 0 {
		return nil
	}
	byID := make(map[string][]model.Claim, len(cards))
	for start := 0; start < len(cards); start += idBatchSize {
		end := start + idBatchSize
		if end > len(cards) {
			end = len(cards)
		}
		batch := cards[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, c := range batch {
			placeholders[i] = "?"
			args[i] = c.ID
		}
		query := `SELECT id, card_id, path, symbol FROM claims WHERE card_id IN (` + strings.Join(placeholders, ",") + `) ORDER BY card_id, id`
		rows, err := s.q(ctx).QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, cardID, path, symbol string
			if err := rows.Scan(&id, &cardID, &path, &symbol); err != nil {
				_ = rows.Close()
				return err
			}
			byID[cardID] = append(byID[cardID], model.Claim{ID: id, Card: cardID, Path: path, Symbol: symbol})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	for i := range cards {
		if claims, ok := byID[cards[i].ID]; ok {
			cards[i].Claims = claims
		} else {
			cards[i].Claims = []model.Claim{}
		}
	}
	return nil
}

// CardScope is the narrow projection needed by board question rendering.
type CardScope struct {
	ID     string
	Title  string
	Status model.CardStatus
}

// ListQuestionCardScopes loads id, title, and status for the requested card IDs
// in batches of up to 400 IDs.
func (s *Store) ListQuestionCardScopes(ctx context.Context, ids []string) (map[string]CardScope, error) {
	out := make(map[string]CardScope, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	for start := 0; start < len(unique); start += idBatchSize {
		end := start + idBatchSize
		if end > len(unique) {
			end = len(unique)
		}
		batch := unique[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			placeholders[i] = "?"
			args[i] = id
		}
		query := `SELECT id, title, status FROM cards WHERE id IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := s.q(ctx).QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var scope CardScope
			var status string
			if err := rows.Scan(&scope.ID, &scope.Title, &status); err != nil {
				_ = rows.Close()
				return nil, err
			}
			scope.Status = model.CardStatus(status)
			out[scope.ID] = scope
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func scanCard(sc scanner) (model.Card, error) {
	var c model.Card
	var kind, tier, requires, deps, acceptance, status, legacy string
	if err := sc.Scan(&c.ID, &c.Objective, &c.Node, &kind, &c.Title, &c.Body, &tier, &requires, &deps, &acceptance, &c.Base, &status, &c.WaitReason, &c.ReworkCount, &legacy, &c.Channel, &c.Model, &c.ReworkNote, &c.AuthorFamily, &c.Budget.SoftTokens, &c.Budget.HardTokens, &c.Sandbox, &c.Review, &c.WaitQuestionID, &c.StrictDeps); err != nil {
		return c, err
	}
	c.Kind = model.CardKind(kind)
	var err error
	if c.Tier, err = model.TranslateLegacyTier(model.Tier(tier)); err != nil {
		return c, err
	}
	c.Status = model.CardStatus(status)
	if err := parseJSON(requires, &c.Requires); err != nil {
		return c, err
	}
	if err := parseJSON(deps, &c.Deps); err != nil {
		return c, err
	}
	readStrictDependencies(&c)
	if err := parseJSON(acceptance, &c.Acceptance); err != nil {
		return c, err
	}
	if err := parseJSON(legacy, &c.Legacy); err != nil {
		return c, err
	}
	c.Requires = normStrings(c.Requires)
	c.Deps = normStrings(c.Deps)
	c.Acceptance = normStrings(c.Acceptance)
	c.Claims = []model.Claim{}
	return c, nil
}

// CardRevision is the compact card clock used by incremental management reads.
// It omits bodies, claims, and attempt logs.
type CardRevision struct {
	ID        string
	Objective string
	Status    model.CardStatus
	ChangedAt time.Time
}

// ListCardRevisions returns id, objective, status, and changed_at for stored cards.
func (s *Store) ListCardRevisions(ctx context.Context, objectiveID string) ([]CardRevision, error) {
	q := `SELECT id, objective_id, status, changed_at FROM cards`
	var args []any
	if objectiveID != "" {
		q += ` WHERE objective_id=?`
		args = append(args, objectiveID)
	}
	q += ` ORDER BY id`
	rows, err := s.q(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CardRevision{}
	for rows.Next() {
		var item CardRevision
		var status, changed string
		if err := rows.Scan(&item.ID, &item.Objective, &status, &changed); err != nil {
			return nil, err
		}
		item.Status = model.CardStatus(status)
		if item.ChangedAt, err = parseTime(changed); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// SetUnassignedStrictTier only updates the tier of a still-strict, unassigned
// card. The scheduler validates the rest of the observed card under its
// surrounding writer transaction before calling this field-level CAS.
func (s *Store) SetUnassignedStrictTier(ctx context.Context, id string, tier model.Tier) (bool, error) {
	if tier == model.TierNone || !tier.Valid() {
		return false, invalid("tier", tier)
	}
	write, err := s.q(ctx).ExecContext(ctx, `UPDATE cards SET tier=?, changed_at=? WHERE id=? AND strict_deps=1 AND tier=''`, wireTier(tier), formatTime(time.Now()), id)
	if err != nil {
		return false, err
	}
	n, err := write.RowsAffected()
	return n == 1, err
}

// SetUnassignedTier only updates the tier of a card still in expectedStatus
// with an empty tier. It leaves claims and manual pins untouched.
func (s *Store) SetUnassignedTier(ctx context.Context, id string, expectedStatus model.CardStatus, tier model.Tier) (bool, error) {
	if tier == model.TierNone || !tier.Valid() {
		return false, invalid("tier", tier)
	}
	if !expectedStatus.Valid() {
		return false, invalid("card status", expectedStatus)
	}
	write, err := s.q(ctx).ExecContext(ctx, `UPDATE cards SET tier=?, changed_at=? WHERE id=? AND status=? AND tier=''`, wireTier(tier), formatTime(time.Now()), id, string(expectedStatus))
	if err != nil {
		return false, err
	}
	n, err := write.RowsAffected()
	return n == 1, err
}

// FillEmptyCardBudget only fills soft/hard token budgets on a card still in
// expectedStatus whose budgets are both zero. It leaves claims and manual pins untouched.
func (s *Store) FillEmptyCardBudget(ctx context.Context, id string, expectedStatus model.CardStatus, budget model.Budget) (bool, error) {
	if !expectedStatus.Valid() {
		return false, invalid("card status", expectedStatus)
	}
	write, err := s.q(ctx).ExecContext(ctx, `UPDATE cards SET soft_tokens=?, hard_tokens=?, changed_at=? WHERE id=? AND status=? AND soft_tokens=0 AND hard_tokens=0`, budget.SoftTokens, budget.HardTokens, formatTime(time.Now()), id, string(expectedStatus))
	if err != nil {
		return false, err
	}
	n, err := write.RowsAffected()
	return n == 1, err
}

// ReleaseCardBackoff promotes a waiting card back to ready only when its
// wait_reason still matches expectedReason. It leaves claims and manual pins untouched.
func (s *Store) ReleaseCardBackoff(ctx context.Context, id string, expectedReason string) (bool, error) {
	write, err := s.q(ctx).ExecContext(ctx, `UPDATE cards SET status='ready', wait_reason='', wait_question_id='', changed_at=? WHERE id=? AND status='waiting' AND wait_reason=?`, formatTime(time.Now()), id, expectedReason)
	if err != nil {
		return false, err
	}
	n, err := write.RowsAffected()
	return n == 1, err
}
