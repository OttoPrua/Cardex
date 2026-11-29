// Development step. Design §5 and §6.3–§6.5.
package loop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"

	"github.com/OttoPrua/Cardex/internal/runner"
)

const resultMarker = "\n\n<!-- cardex-result -->\n"

// Notice is one file-adapter delivery.
// Episode distinguishes one fault from a later fault that reuses QuestionID.
type Notice struct {
	QuestionID string
	Origin     string
	Text       string
	Kind       string
	Objective  string
	Episode    string
}

// Notifier writes a development-loop notification. Tests inject a file stand-in.
type Notifier interface {
	Deliver(ctx context.Context, n Notice) error
}

// FileNotifier writes one JSON file per notice. Destination is the objective origin.
type FileNotifier struct {
	Dir string
}

// Deliver writes the notice as a file named by its question id.
func (f FileNotifier) Deliver(ctx context.Context, n Notice) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.Dir == "" {
		return fmt.Errorf("notification directory is empty")
	}
	if err := os.MkdirAll(f.Dir, 0o755); err != nil {
		return err
	}
	name := n.QuestionID
	if name == "" {
		name = n.Kind
	}
	body, err := json.MarshalIndent(map[string]string{
		"adapter":     "file",
		"origin":      n.Origin,
		"destination": n.Origin,
		"objective":   n.Objective,
		"kind":        n.Kind,
		"text":        n.Text,
		"question_id": n.QuestionID,
	}, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(f.Dir, name+".json")
	body = append(body, '\n')
	if n.Kind == cursorQuotaNotice {
		return publishQuotaNotice(path, n.QuestionID, body)
	}
	return os.WriteFile(path, body, 0o644)
}

// A quota notice has a durable ID. Publish a complete file and never rewrite
// that ID after a crash between file delivery and the database receipt.
func publishQuotaNotice(path, id string, body []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".quota-notice-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	err = os.Link(f.Name(), path)
	if errors.Is(err, os.ErrExist) {
		return verifyQuotaNotice(path, id)
	}
	return err
}

func verifyQuotaNotice(path, id string) error {
	const maxNoticeBytes = 64 << 10
	invalid := errors.New("existing quota notice is not a readable regular file for this notice ID")
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(path)
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxNoticeBytes {
		return invalid
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return invalid
	}
	body, err := io.ReadAll(io.LimitReader(f, maxNoticeBytes+1))
	if err != nil || len(body) > maxNoticeBytes {
		return invalid
	}
	after, err := root.Lstat(name)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(opened, after) ||
		after.Size() != int64(len(body)) || !opened.ModTime().Equal(after.ModTime()) {
		return invalid
	}
	var n struct {
		Adapter    string  `json:"adapter"`
		Kind       string  `json:"kind"`
		QuestionID string  `json:"question_id"`
		Text       *string `json:"text"`
	}
	// Matching durable ID, not today's projection of the notice text.
	if json.Unmarshal(body, &n) != nil || id == "" || n.QuestionID != id ||
		n.Adapter != "file" || n.Kind != cursorQuotaNotice || n.Text == nil {
		return invalid
	}
	return nil
}

type notifierKey struct{}

// WithNotifier returns a context that delivers DevStep notices through n.
func WithNotifier(ctx context.Context, n Notifier) context.Context {
	return context.WithValue(ctx, notifierKey{}, n)
}

type clockKey struct{}

// WithClock fixes DevStep's clock. Dispose keeps the wall clock.
func WithClock(ctx context.Context, now time.Time) context.Context {
	return context.WithValue(ctx, clockKey{}, now.UTC())
}

func clockFrom(ctx context.Context) time.Time {
	if now, ok := ctx.Value(clockKey{}).(time.Time); ok && !now.IsZero() {
		return now.UTC()
	}
	return time.Now().UTC()
}

func notifierFrom(ctx context.Context, home string) Notifier {
	var inner Notifier
	if n, ok := ctx.Value(notifierKey{}).(Notifier); ok && n != nil {
		inner = n
	} else {
		inner = FileNotifier{Dir: filepath.Join(home, "notifications")}
	}
	return ackNotifier{inner: inner, home: home}
}

// ackNotifier records a successful delivery so a later DevStep does not send it again.
// The mark uses its own connection because Dispose delivers after its transaction
// and that file is outside this lane.
type ackNotifier struct {
	inner Notifier
	home  string
}

func (a ackNotifier) Deliver(ctx context.Context, n Notice) error {
	if n.Kind == cursorQuotaNotice && n.QuestionID != "" && a.home != "" {
		return a.deliverCursorQuota(ctx, n)
	}
	if err := a.inner.Deliver(ctx, n); err != nil {
		return err
	}
	if !redeliverableKind(n.Kind) || n.QuestionID == "" || a.home == "" {
		return nil
	}
	db, err := store.Open(filepath.Join(a.home, "cardex.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	return markNoticeDelivered(ctx, db, n)
}

const cursorQuotaReceiptPrefix = "quota-notice-receipt-"

func (a ackNotifier) deliverCursorQuota(ctx context.Context, n Notice) error {
	db, err := store.Open(filepath.Join(a.home, "cardex.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	return db.WithWriteTx(ctx, func(tx context.Context) error {
		now := quotaNoticeNow(ctx)
		// Reconcile committed completions inside the same writer that
		// chooses notification text. Recovery only writes DB facts/outbox;
		// it does not call a notifier or take an external action here.
		if err := RecoverCursorQuotaCompletions(tx, db, a.home, now); err != nil {
			return err
		}
		now = quotaNoticeNow(ctx)
		id := cursorQuotaReceiptPrefix + n.QuestionID
		rearmed := false
		receipt, err := db.GetEvent(tx, id)
		if err == nil {
			if !expiredCursorQuotaReceipt(receipt) {
				return nil
			}
			rearmID := cursorQuotaNoticeRearmPrefix + n.QuestionID
			marker, err := db.GetEvent(tx, rearmID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if marker.Type != cursorQuotaNoticeRearmEvent || marker.Entity != "notice:"+n.QuestionID ||
				marker.TS.Before(receipt.TS) || marker.TS.After(now) {
				return nil
			}
			id = cursorQuotaReceiptPrefix + rearmID
			if _, err := db.GetEvent(tx, id); !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			rearmed = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Serialize selection with writers as well as the receipt. A queued
		// older claim cannot slip through while another observer refreshes it.
		claims, err := currentCursorQuotaNotices(tx, db, now)
		if err != nil {
			return err
		}
		if action, retired := claims.retired[n.QuestionID]; retired {
			if rearmed && action == quota.ResetNoticeExpired {
				// Another clock expiry does not consume the only unsent
				// rearm; a later active view can still deliver the same ID.
				return nil
			}
			return retireCursorQuotaNotice(tx, db, id, n, action, now)
		}
		current, ok := claims.active[n.QuestionID]
		if !ok {
			return nil
		}
		if expires, timed := claims.expires[n.QuestionID]; timed {
			now = quotaNoticeNow(ctx)
			if !now.Before(expires) {
				if rearmed {
					return nil
				}
				return retireCursorQuotaNotice(tx, db, id, n, quota.ResetNoticeExpired, now)
			}
		}
		n = current
		if err := a.inner.Deliver(ctx, n); err != nil {
			return err
		}
		raw, err := json.Marshal(map[string]string{"kind": n.Kind})
		if err != nil {
			return err
		}
		return db.AppendEvent(tx, &model.Event{
			ID: id, TS: now, Entity: "notice:" + n.QuestionID, Type: "notice_delivered", Data: raw,
		})
	})
}

func retireCursorQuotaNotice(ctx context.Context, db *store.Store, id string, n Notice, action quota.ResetNoticeAction, now time.Time) error {
	raw, err := json.Marshal(map[string]string{"kind": n.Kind, "reason": string(action)})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		ID: id, TS: now, Entity: "notice:" + n.QuestionID, Type: cursorQuotaNoticeRetiredEvent, Data: raw,
	})
}

func markNoticeDelivered(ctx context.Context, db *store.Store, n Notice) error {
	events, err := db.ListEvents(ctx, "notice:"+n.QuestionID)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.Type == "notice_delivered" && eventEpisode(event) == n.Episode {
			return nil
		}
	}
	raw, err := json.Marshal(map[string]string{"kind": n.Kind, "episode": n.Episode})
	if err != nil {
		return err
	}
	event := model.Event{Entity: "notice:" + n.QuestionID, Type: "notice_delivered", Data: raw}
	return db.AppendEvent(ctx, &event)
}

func redeliverableKind(kind string) bool {
	switch kind {
	case "auth_failed", "budget_reminder", string(model.QuestionBreaker), string(model.QuestionBudget), string(model.QuestionDone):
		return true
	default:
		return false
	}
}

// RestoreQuota replays quota_block events into ledger through quota.ObserveLimit.
func RestoreQuota(ctx context.Context, led *quota.Ledger, events []model.Event) error {
	if led == nil {
		return fmt.Errorf("nil ledger")
	}
	for _, event := range events {
		if event.Type != "quota_block" {
			continue
		}
		var data struct {
			Channel string `json:"channel"`
			Reset   string `json:"reset"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil {
			continue
		}
		reset, err := time.Parse(time.RFC3339Nano, data.Reset)
		if err != nil {
			continue
		}
		if err := led.ObserveLimit(ctx, data.Channel, reset); err != nil {
			return err
		}
	}
	return nil
}

func devStep(ctx context.Context, objectiveID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if objectiveID == "" {
		return fmt.Errorf("objective id required")
	}
	home := os.Getenv("CARDEX_HOME")
	if home == "" {
		return fmt.Errorf("CARDEX_HOME is not set")
	}
	ctx = runner.WithCompatibleCredentialEnv(ctx, home)
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	cfg := LoadConfig(home)
	s, err := loadSnap(ctx, db, objectiveID)
	if err != nil {
		return err
	}
	st := &step{ctx: ctx, db: db, home: home, cfg: cfg, snap: s, now: clockFrom(ctx)}
	var notices []Notice
	write := db.WithTx
	if s.hasQuotaDisposition() {
		// Reserve the writer before observing the prior notice/hold; independent
		// objectives can harvest the same quota episode at the same time.
		write = db.WithWriteTx
	}
	err = write(ctx, func(ctx context.Context) error {
		st.ctx = ctx
		if err := st.warn(); err != nil {
			return err
		}
		if err := st.fillCardBudgets(); err != nil {
			return err
		}
		if err := st.releaseBackoff(); err != nil {
			return err
		}
		if err := st.disposeAll(); err != nil {
			return err
		}
		if err := st.advance(); err != nil {
			return err
		}
		if err := st.budgetLines(); err != nil {
			return err
		}
		if err := st.complete(); err != nil {
			return err
		}
		if err := st.queueRedelivery(); err != nil {
			return err
		}
		notices = append(notices, st.notices...)
		return nil
	})
	if err != nil {
		return err
	}
	n := notifierFrom(ctx, home)
	for _, notice := range notices {
		if err := n.Deliver(ctx, notice); err != nil {
			return err
		}
	}
	return nil
}

type step struct {
	ctx     context.Context
	db      *store.Store
	home    string
	cfg     Config
	snap    *snap
	notices []Notice
	now     time.Time
}

type snap struct {
	obj         model.Objective
	project     model.Project
	nodes       []model.DesignNode
	cards       []model.Card
	attempts    map[string][]model.Attempt
	questions   []model.Question
	channels    []model.Channel
	events      []model.Event
	positioning []model.Positioning
}

func loadSnap(ctx context.Context, db *store.Store, objectiveID string) (*snap, error) {
	obj, err := db.GetObjective(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	s := &snap{obj: obj, attempts: map[string][]model.Attempt{}}
	if obj.Project != "" {
		project, err := db.GetProject(ctx, obj.Project)
		if err != nil {
			return nil, err
		}
		s.project = project
	}
	s.nodes, err = db.ListNodes(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	s.cards, err = db.ListCards(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	for _, card := range s.cards {
		attempts, err := db.ListAttempts(ctx, card.ID)
		if err != nil {
			return nil, err
		}
		s.attempts[card.ID] = attempts
	}
	s.questions, err = db.ListQuestions(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	s.channels, err = db.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	s.positioning, err = db.ListPositioning(ctx)
	if err != nil {
		return nil, err
	}
	s.events, err = db.ListEvents(ctx, "")
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *snap) card(id string) (model.Card, bool) {
	for _, card := range s.cards {
		if card.ID == id {
			return card, true
		}
	}
	return model.Card{}, false
}

func (s *snap) putCard(card model.Card) {
	for i := range s.cards {
		if s.cards[i].ID == card.ID {
			s.cards[i] = card
			return
		}
	}
	s.cards = append(s.cards, card)
}

func (s *snap) dropCard(id string) {
	next := s.cards[:0]
	for _, card := range s.cards {
		if card.ID != id {
			next = append(next, card)
		}
	}
	s.cards = next
}

func (s *snap) node(id string) (model.DesignNode, bool) {
	for _, node := range s.nodes {
		if node.ID == id {
			return node, true
		}
	}
	return model.DesignNode{}, false
}

func (s *snap) putNode(node model.DesignNode) {
	for i := range s.nodes {
		if s.nodes[i].ID == node.ID {
			s.nodes[i] = node
			return
		}
	}
	s.nodes = append(s.nodes, node)
}

func (s *snap) channel(id string) (model.Channel, bool) {
	for _, ch := range s.channels {
		if ch.ID == id {
			return ch, true
		}
	}
	return model.Channel{}, false
}

func (s *snap) putChannel(ch model.Channel) {
	for i := range s.channels {
		if s.channels[i].ID == ch.ID {
			s.channels[i] = ch
			return
		}
	}
	s.channels = append(s.channels, ch)
}

func (s *snap) disposed(attemptID string) bool {
	return s.hasEvent(attemptKey(attemptID), model.EventCompatibleAttemptHeld) || s.hasEvent(attemptKey(attemptID), model.EventCompatibleRefusedNoWire) || s.hasEvent(attemptKey(attemptID), "dev_disposed") || s.hasEvent(attemptKey(attemptID), staleDesignAttemptEvent)
}

func (s *snap) hasEvent(entity, typ string) bool {
	for _, event := range s.events {
		if event.Entity == entity && event.Type == typ {
			return true
		}
	}
	return false
}

func (s *snap) spend() int64 {
	var n int64
	for _, list := range s.attempts {
		for _, attempt := range list {
			if attempt.Usage.Tokens > 0 {
				n += attempt.Usage.Tokens
			}
		}
	}
	return n
}

func (st *step) event(entity, typ string, data any) error {
	raw := []byte(`{}`)
	if data != nil {
		encoded, err := json.Marshal(data)
		if err != nil {
			return err
		}
		raw = encoded
	}
	event := model.Event{Entity: entity, Type: typ, Data: raw, TS: st.now}
	if err := st.db.AppendEvent(st.ctx, &event); err != nil {
		return err
	}
	st.snap.events = append(st.snap.events, event)
	return nil
}

func (st *step) warn() error {
	if len(st.cfg.Warnings) == 0 || st.snap.hasEvent("objective:"+st.snap.obj.ID, "config_warning") {
		return nil
	}
	return st.event("objective:"+st.snap.obj.ID, "config_warning", map[string]any{"warnings": st.cfg.Warnings})
}

func (st *step) fillBudget(card *model.Card) {
	if card.Budget.SoftTokens == 0 && card.Budget.HardTokens == 0 {
		card.Budget = st.cfg.BudgetFor(card.Kind)
	}
}

func (st *step) fillCardBudgets() error {
	for _, card := range append([]model.Card{}, st.snap.cards...) {
		if card.Budget.SoftTokens != 0 || card.Budget.HardTokens != 0 {
			continue
		}
		st.fillBudget(&card)
		if err := st.saveCard(card); err != nil {
			return err
		}
	}
	return nil
}

func (st *step) saveCard(card model.Card) error {
	if err := st.db.UpdateCard(st.ctx, &card); err != nil {
		return err
	}
	st.snap.putCard(card)
	return nil
}

// depCard finds a dependency card. A review may live in another objective
// than the card it reviews, so a card missing from this objective's snapshot
// is read from the store; foreign reports that case.
func (st *step) depCard(id string) (card model.Card, foreign, ok bool) {
	if card, ok := st.snap.card(id); ok {
		return card, false, true
	}
	card, err := st.db.GetCard(st.ctx, id)
	if err != nil || card.ID == "" {
		return model.Card{}, false, false
	}
	return card, true, true
}

// saveDep saves a card found by depCard. A foreign card is written to the
// store only, so it never joins this objective's snapshot.
func (st *step) saveDep(card model.Card, foreign bool) error {
	if !foreign {
		return st.saveCard(card)
	}
	return st.db.UpdateCard(st.ctx, &card)
}

func (st *step) createCard(card model.Card) (model.Card, error) {
	st.fillBudget(&card)
	if err := st.db.CreateCard(st.ctx, &card); err != nil {
		return model.Card{}, err
	}
	st.snap.putCard(card)
	return card, nil
}

func (st *step) saveObjective() error {
	return st.db.UpdateObjective(st.ctx, &st.snap.obj)
}

func (st *step) dispose(attempt model.Attempt) error {
	return st.event("attempt:"+attempt.ID, "dev_disposed", map[string]string{
		"outcome": string(attempt.Outcome),
		"card":    attempt.Card,
	})
}
