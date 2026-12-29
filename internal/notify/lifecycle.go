package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	// lifecycleTimeout bounds one attempt, including the hermes ack wait.
	// notify test waits 15s for the same ack; 5s returned before a receiver
	// could write it, and each miss consumed one of three attempts.
	lifecycleTimeout = 20 * time.Second
	lifecycleRetry   = time.Second

	// LifecycleWorkerPollInterval and LifecycleWorkerBatchSize match D-18
	// (single worker, 1s poll, batch of 32).
	LifecycleWorkerPollInterval = time.Second
	LifecycleWorkerBatchSize    = 32
)

var (
	lifecycleExec       = CommandExec
	lifecycleHermesWait = 15 * time.Second
)

// lifecycleFailGate, when set, runs after a sweep has chosen an exhausted row
// and before that row is marked failed. Tests use it to overlap that window.
var lifecycleFailGate func()

func init() {
	store.PublishCardNote = func(ctx context.Context, db *store.Store, id int64) {
		now := lifecycleNow()
		objective, status, err := db.LifecycleDigestObjective(ctx, id)
		if err != nil {
			return
		}
		if objective == "" {
			deliverLifecycle(ctx, db, id, now)
		} else if status != string(model.CardMerged) {
			if err := flushLifecycleDigests(ctx, db, objective, lifecycleNow); err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "lifecycle_digest: %v\n", err)
			}
		}
	}
}

var lifecycleNow = time.Now

// FlushLifecycle delivers pending events after a failed attempt or process exit.
func FlushLifecycle(ctx context.Context, db *store.Store) error {
	return flushLifecycleClock(ctx, db, lifecycleNow)
}

// RunLifecycleWorker consumes lifecycle_outbox rows on a single worker (D-18:
// Concurrency=1, PollInterval=1s, BatchSize=32). It scans immediately on start,
// then drains whenever wake signals or the poll ticker fires until ctx is done.
func RunLifecycleWorker(ctx context.Context, db *store.Store, wake <-chan struct{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return nil
	}
	drain := func() {
		if ctx.Err() != nil {
			return
		}
		_ = flushLifecycleBatch(ctx, db, lifecycleNow, LifecycleWorkerBatchSize)
	}
	drain()
	ticker := time.NewTicker(LifecycleWorkerPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
			drain()
		case <-ticker.C:
			drain()
		}
	}
}

func flushLifecycleClock(ctx context.Context, db *store.Store, clock func() time.Time) error {
	return flushLifecycleBatch(ctx, db, clock, 0)
}

func flushLifecycleBatch(ctx context.Context, db *store.Store, clock func() time.Time, limit int) error {
	now := clock()
	ids, err := db.DueLifecycle(ctx, now)
	if err != nil {
		return err
	}
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	for _, id := range ids {
		deliverLifecycle(ctx, db, id, now)
	}
	if err := observeStuckLifecycle(ctx, db); err != nil {
		return err
	}
	return flushLifecycleDigests(ctx, db, "", clock)
}

func deliverLifecycle(ctx context.Context, db *store.Store, id int64, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	// Leave time to record the result before another process can take over.
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, lifecycleTimeout)
	defer cancel()
	claim, err := db.ClaimLifecycle(ctx, id, now, time.Now().Add(3*lifecycleTimeout))
	if err != nil {
		return
	}
	skips, err := deliverOriginEvent(ctx, db, db.Home(), fmt.Sprintf("lifecycle-%d", id), claim)
	finishCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), lifecycleTimeout)
	defer finish()
	retryAt := now.Add(time.Since(started) + lifecycleRetry)
	if err == nil {
		noteLifecycleSkip(finishCtx, db, id, claim, skips)
		_ = db.FinishLifecycle(finishCtx, id, claim.Attempts, true, retryAt)
		return
	}
	if claim.Attempts >= store.LifecycleMaxAttempts {
		noteLifecycleSkip(finishCtx, db, id, claim, skips)
		observeLifecycleFailure(finishCtx, db, id, claim, err)
		return
	}
	_ = db.FinishLifecycle(finishCtx, id, claim.Attempts, false, retryAt)
}

func observeStuckLifecycle(ctx context.Context, db *store.Store) error {
	if db == nil {
		return nil
	}
	rows, err := db.StuckLifecycle(ctx)
	if err != nil {
		return err
	}
	noteCtx := context.WithoutCancel(ctx)
	for _, row := range rows {
		observeLifecycleFailure(noteCtx, db, row.ID, store.LifecycleDelivery{
			Objective: row.Objective,
			Origin:    row.Origin,
			Payload:   row.Payload,
			Attempts:  row.Attempts,
		}, errors.New("delivery attempts exhausted"))
	}
	return nil
}

func deliverOriginEvent(ctx context.Context, db *store.Store, home, eventID string, claim store.LifecycleDelivery) ([]string, error) {
	if strings.TrimSpace(home) == "" && db != nil {
		home = db.Home()
	}
	// The outbox keeps the objective origin so the due-row gate still matches.
	// Questions prefer a card origin event; lifecycle delivery follows that hop.
	origin := claim.Origin
	_, cardOrigin := lifecycleCardOrigin(ctx, db, claim.Payload)
	if cardOrigin != "" {
		origin = cardOrigin
	}
	msg := Message{
		QuestionID:   eventID,
		Objective:    claim.Objective,
		Origin:       origin,
		Text:         claim.Payload,
		Home:         home,
		Fallback:     configuredFallback(home),
		hermesHeader: lifecycleHermesHeader(claim.Payload),
	}
	// projects and dir_prefixes receivers are dropped by scopeMatches when these
	// stay empty. Question delivery fills the same fields in sched.fillDelivery.
	fillLifecycleScope(ctx, db, &msg)
	if receivers, _, err := LoadReceivers(home); err == nil {
		msg.Receivers = receivers
	}
	hops, skips, problems := Resolve(msg)
	svc := New(lifecycleExec, nil)
	var errs []error
	for _, problem := range problems {
		var unknown *UnknownAdapterError
		if errors.As(problem, &unknown) {
			skips = append(skips, problem.Error())
			continue
		}
		errs = append(errs, problem)
	}
	id, _ := strconv.ParseInt(strings.TrimPrefix(eventID, "lifecycle-"), 10, 64)
	hops, questionID, err := pendingLifecycleHops(ctx, db, id, claim, msg, cardOrigin, hops)
	if err != nil {
		return skips, err
	}
	for _, hop := range hops {
		if db != nil && questionID != "" {
			q, err := db.GetQuestion(ctx, questionID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return skips, err
			}
			if q.Answer != "" {
				return nil, db.RetireLifecycleClaim(ctx, id, claim.Attempts, questionID, "answered")
			}
		}
		// Sending precedes the receipt, so a crash between them can repeat a hop.
		hopErr := deliverLifecycleHop(ctx, svc, msg, hop)
		if hopErr == nil {
			if db != nil && id > 0 && hop.Kind != "hermes" {
				raw, err := json.Marshal(map[string]string{"hop": hop.Key, "address": hop.Address, "question_id": questionID})
				if err != nil {
					errs = append(errs, err)
					continue
				}
				if err := db.AppendEvent(ctx, &model.Event{
					Entity: fmt.Sprintf("lifecycle:%d", id),
					Type:   "lifecycle_hop_delivered",
					Data:   raw,
				}); err != nil {
					errs = append(errs, err)
					continue
				}
			}
			continue
		}
		var unknown *UnknownAdapterError
		if errors.As(hopErr, &unknown) {
			skips = append(skips, hopErr.Error())
			continue
		}
		if reason := SkipReason(hopErr); reason != "" {
			skips = append(skips, reason)
			continue
		}
		errs = append(errs, hopErr)
	}
	return skips, errors.Join(errs...)
}

// Record question coverage before any send. A retry can outlive the binding,
// and a digest source can be claimed separately for each remaining address.
func pendingLifecycleHops(ctx context.Context, db *store.Store, id int64, claim store.LifecycleDelivery, msg Message, cardOrigin string, hops []Hop) ([]Hop, string, error) {
	if db == nil {
		return hops, "", nil
	}
	var pulse store.Pulse
	if err := json.Unmarshal([]byte(claim.Payload), &pulse); err != nil {
		return nil, "", err
	}
	entity := fmt.Sprintf("lifecycle:%d", id)
	delivered, covered := map[string]bool{}, map[string]bool{}
	if id > 0 {
		events, err := db.ListEvents(ctx, entity)
		if err != nil {
			return nil, "", err
		}
		for _, event := range events {
			switch event.Type {
			case "lifecycle_hop_delivered":
				var receipt struct {
					Hop string `json:"hop"`
				}
				if json.Unmarshal(event.Data, &receipt) == nil && receipt.Hop != "" {
					delivered[receipt.Hop] = true
				}
			case "lifecycle_question_covered":
				if err := json.Unmarshal(event.Data, &covered); err != nil {
					return nil, "", err
				}
			}
		}
	}
	addressKey := func(address string) string { return transportKey(Hop{Address: address}) }
	hops = slices.DeleteFunc(hops, func(h Hop) bool {
		return (h.Kind != "hermes" && delivered[h.Key]) || (len(covered) > 0 && covered[addressKey(h.Address)])
	})
	if len(hops) == 0 {
		return hops, pulse.QuestionID, nil
	}
	q, questionOrigin, err := db.LifecycleQuestionTarget(ctx, claim)
	if err != nil {
		return nil, "", err
	}
	if q.ID == "" {
		return hops, pulse.QuestionID, nil
	}
	if cardOrigin != "" && q.ScopeKind == "card" {
		questionOrigin = cardOrigin
	}
	question := Message{
		QuestionID: q.ID, Objective: q.Objective, Kind: string(q.Kind),
		Origin: questionOrigin, Home: msg.Home, Receivers: msg.Receivers, Fallback: msg.Fallback,
	}
	fillLifecycleScope(ctx, db, &question)
	targets, _, _ := Resolve(question)

	current := map[string]bool{}
	for _, target := range targets {
		current[target.Address] = true
	}
	before := len(hops)
	hops = slices.DeleteFunc(hops, func(h Hop) bool {
		if !current[h.Address] {
			return false
		}
		covered[addressKey(h.Address)] = true
		return true
	})
	if len(hops) != before && id > 0 {
		raw, err := json.Marshal(covered)
		if err != nil {
			return nil, "", err
		}
		err = db.WithWriteTx(ctx, func(tx context.Context) error {
			if err := db.AppendEvent(tx, &model.Event{Entity: entity, Type: "lifecycle_question_covered", Data: raw}); err != nil {
				return err
			}
			if len(hops) == 0 {
				return db.RetireLifecycleClaim(tx, id, claim.Attempts, q.ID, "question_covered")
			}
			return nil
		})
		if err != nil {
			return nil, "", err
		}
	}
	return hops, q.ID, nil
}

func deliverLifecycleHop(ctx context.Context, svc *Service, msg Message, hop Hop) error {
	if hop.Kind != "hermes" {
		return svc.deliverHop(ctx, msg, hop, time.Now().UTC(), 1)
	}
	root := hop.Root
	if strings.TrimSpace(root) == "" {
		root = msg.Home
	}
	const seq = 1
	wake, ids := msg.hermesWake(hop.Sub, seq)
	digest := inboundDigest(wake)
	if hermesAckCovers(root, hop.Sub, ids[0], digest) {
		return nil
	}
	err := svc.deliverHop(ctx, msg, hop, time.Now().UTC(), seq)
	if err == nil || hermesAckCovers(root, hop.Sub, ids[0], digest) {
		return nil
	}
	if !strings.Contains(err.Error(), "hermes_ack_missing") {
		return err
	}
	if waitLifecycleAck(ctx, root, hop.Sub, ids[0], digest) {
		return nil
	}
	return err
}

func lifecycleHermesHeader(payload string) string {
	var p store.LifecyclePayload
	if json.Unmarshal([]byte(payload), &p) != nil || p.CardID == "" {
		return ""
	}
	header := fmt.Sprintf("card_id=%s attempt_id=%s question_id=%s next_command=%s", url.QueryEscape(p.CardID),
		url.QueryEscape(p.AttemptID), url.QueryEscape(p.QuestionID), url.QueryEscape(p.NextCommand))
	if p.Status != "blocked" && p.Status != "decision_required" {
		return header
	}
	return header + fmt.Sprintf(" candidate=%s category=%s blocker=%s requested_action=%s",
		url.QueryEscape(p.Candidate), url.QueryEscape(p.Category),
		url.QueryEscape(p.Blocker), url.QueryEscape(p.RequestedAction))
}

func waitLifecycleAck(ctx context.Context, root, sub, wakeID, digest string) bool {
	deadline := time.Now().Add(lifecycleHermesWait)
	for {
		if hermesAckCovers(root, sub, wakeID, digest) {
			return true
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		wait := 20 * time.Millisecond
		if remain := time.Until(deadline); remain < wait {
			wait = remain
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return hermesAckCovers(root, sub, wakeID, digest)
		case <-timer.C:
		}
	}
}

// fillLifecycleScope sets Message.Project from the objective and Message.Dir
// from that project's repo path. A missing objective or project leaves the
// fields empty and still lets origin and inbox delivery proceed.
func fillLifecycleScope(ctx context.Context, db *store.Store, msg *Message) {
	if db == nil || msg == nil {
		return
	}
	objective := strings.TrimSpace(msg.Objective)
	if objective == "" {
		return
	}
	obj, err := db.GetObjective(ctx, objective)
	if err != nil {
		return
	}
	msg.Project = strings.TrimSpace(obj.Project)
	if msg.Project == "" {
		return
	}
	project, err := db.GetProject(ctx, msg.Project)
	if err != nil {
		return
	}
	msg.Dir = strings.TrimSpace(project.RepoPath)
}

func configuredFallback(home string) string {
	doc, _, err := readConfigDoc(home)
	if err != nil {
		return ""
	}
	return lifecycleFallback(doc)
}

func lifecycleFallback(doc map[string]json.RawMessage) string {
	raw, ok := doc["notify"]
	if !ok {
		return ""
	}
	var body struct {
		Fallback string `json:"fallback"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	fallback := strings.TrimSpace(body.Fallback)
	if _, _, ok := ParseOrigin(fallback); !ok {
		return ""
	}
	return fallback
}

func lifecycleCardOrigin(ctx context.Context, db *store.Store, payload string) (cardID, origin string) {
	var pulse store.Pulse
	if json.Unmarshal([]byte(payload), &pulse) != nil {
		return "", ""
	}
	cardID = pulse.ID
	if db == nil || cardID == "" {
		return cardID, ""
	}
	origin, _ = cardLifecycleOrigin(ctx, db, cardID)
	return cardID, origin
}

func cardLifecycleOrigin(ctx context.Context, db *store.Store, cardID string) (origin string, err error) {
	events, err := db.ListEvents(ctx, "card:"+cardID)
	if err != nil {
		return "", err
	}
	for _, ev := range events {
		if ev.Type != "origin" {
			continue
		}
		var body struct {
			Origin string `json:"origin"`
		}
		if json.Unmarshal(ev.Data, &body) == nil && strings.TrimSpace(body.Origin) != "" {
			origin = strings.TrimSpace(body.Origin)
		}
	}
	return origin, nil
}

func noteLifecycleSkip(ctx context.Context, db *store.Store, id int64, claim store.LifecycleDelivery, skips []string) {
	if db == nil || len(skips) == 0 {
		return
	}
	reason := strings.Join(skips, "; ")
	cardID, _ := lifecycleCardOrigin(ctx, db, claim.Payload)
	fmt.Fprintf(os.Stderr, "lifecycle_skip outbox=%d card=%s objective=%s origin=%s reason=%s\n",
		id, cardID, claim.Objective, claim.Origin, reason)
	raw, err := json.Marshal(map[string]string{
		"outbox":    strconv.FormatInt(id, 10),
		"card":      cardID,
		"objective": claim.Objective,
		"origin":    claim.Origin,
		"reason":    reason,
	})
	if err != nil {
		return
	}
	_ = db.AppendEvent(ctx, &model.Event{
		Entity: lifecycleEntity(cardID, claim.Objective),
		Type:   "lifecycle_skip",
		Data:   raw,
	})
}

func observeLifecycleFailure(ctx context.Context, db *store.Store, id int64, claim store.LifecycleDelivery, cause error) {
	if db == nil {
		return
	}
	if lifecycleFailGate != nil {
		lifecycleFailGate()
	}
	// Mark the pending row first. A delivered row and a row another sweep
	// already failed both stay unchanged, and only the call that changed the
	// row records the event.
	marked, err := db.FailLifecycle(ctx, id)
	if err != nil || !marked {
		return
	}
	text := "delivery attempts exhausted"
	if cause != nil && strings.TrimSpace(cause.Error()) != "" {
		text = cause.Error()
	}
	if len(text) > 512 {
		text = text[:512]
	}
	cardID, _ := lifecycleCardOrigin(ctx, db, claim.Payload)
	fmt.Fprintf(os.Stderr, "lifecycle_failed outbox=%d card=%s objective=%s origin=%s attempts=%d error=%s\n",
		id, cardID, claim.Objective, claim.Origin, claim.Attempts, text)
	raw, err := json.Marshal(map[string]string{
		"outbox":    strconv.FormatInt(id, 10),
		"card":      cardID,
		"objective": claim.Objective,
		"origin":    claim.Origin,
		"attempts":  strconv.Itoa(claim.Attempts),
		"error":     text,
	})
	if err != nil {
		return
	}
	_ = db.AppendEvent(ctx, &model.Event{
		Entity: lifecycleEntity(cardID, claim.Objective),
		Type:   "lifecycle_failed",
		Data:   raw,
	})
}

func lifecycleEntity(cardID, objective string) string {
	if cardID != "" {
		return "card:" + cardID
	}
	return "objective:" + objective
}
