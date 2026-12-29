package sched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/store"
)

func (r *Runner) deliveryMessage(ctx context.Context, db *store.Store, q model.Question) (notify.Message, error) {
	msg := notify.Message{
		QuestionID: q.ID,
		Objective:  q.Objective,
		Text:       q.Text,
	}
	if err := r.fillDelivery(ctx, db, &msg); err != nil {
		return notify.Message{}, err
	}
	return msg, nil
}

// fillDelivery sets the fields every delivery path shares.
// Home is this serve home. SubscriptionID stays empty: the subscription id is
// resolved from notify.receivers when the message is delivered, and a channel
// SourceGroup is an account, not a subscription id.
// Fallback comes only from this home's config.json notify.fallback.
// Origin prefers the card origin event, otherwise the objective origin.
// Receivers, kind, project, and dir come from this home so scope matching can run.
func (r *Runner) fillDelivery(ctx context.Context, db *store.Store, msg *notify.Message) error {
	if r == nil || msg == nil {
		return nil
	}
	msg.Home = r.Home
	msg.SubscriptionID = ""
	if receivers, warnings, loadErr := notify.LoadReceivers(r.Home); loadErr == nil {
		msg.Receivers = receivers
		for _, warning := range warnings {
			if err := r.noteReceiverWarning(ctx, db, warning.String()); err != nil {
				return err
			}
		}
	}
	fallback, err := r.notifyFallback(ctx, db)
	if err != nil {
		return err
	}
	msg.Fallback = fallback
	if db == nil || strings.TrimSpace(msg.QuestionID) == "" {
		return nil
	}
	q, err := db.GetQuestion(ctx, msg.QuestionID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if strings.TrimSpace(msg.Origin) == "" && strings.TrimSpace(msg.Objective) != "" {
			if obj, objErr := db.GetObjective(ctx, msg.Objective); objErr == nil {
				msg.Origin = strings.TrimSpace(obj.Origin)
				msg.Project = strings.TrimSpace(obj.Project)
				msg.Dir = r.projectDir(ctx, db, obj.Project)
			}
		}
		return nil
	}
	// A pinned batch still needs the routes of answered members. Suppress
	// their ordinary deliveries without discarding the routing information.
	msg.RecordEvent = db.AppendEvent
	msg.ShouldDeliver = notify.DeliveryGuard(func(ctx context.Context) (bool, error) {
		if q.Answer != "" {
			return false, nil
		}
		current, err := db.GetQuestion(ctx, q.ID)
		if err != nil || current.Answer != "" {
			return false, err
		}
		finished, err := checkCardFinished(ctx, db, current)
		return !finished, err
	})
	msg.Kind = string(q.Kind)
	msg.OwnerOnly = ownerOnlyQuestion(q)
	if msg.Objective == "" {
		msg.Objective = q.Objective
	}
	origin := ""
	if obj, objErr := db.GetObjective(ctx, q.Objective); objErr == nil {
		origin = strings.TrimSpace(obj.Origin)
		msg.StopLongTail = obj.Status == model.ObjectiveCanceled || obj.Status == model.ObjectiveDone
		msg.Project = strings.TrimSpace(obj.Project)
		msg.Dir = r.projectDir(ctx, db, obj.Project)
	}
	if q.ScopeKind == "card" && strings.TrimSpace(q.Scope) != "" {
		if cardOrigin, cardErr := cardOriginEvent(ctx, db, q.Scope); cardErr == nil && strings.TrimSpace(cardOrigin) != "" {
			origin = strings.TrimSpace(cardOrigin)
		}
	}
	msg.Origin = origin
	return nil
}

func ownerOnlyQuestion(q model.Question) bool {
	switch q.Kind {
	case model.QuestionFreeze, model.QuestionReopen, model.QuestionBudget, model.QuestionManualIntegration, model.QuestionDone:
		return true
	case model.QuestionBreaker:
		return !q.IsStallWake()
	default:
		return false
	}
}

// notifyFallback reads <home>/config.json top-level notify.fallback.
// A missing file, missing key, empty value, or unparsable document selects no hop.
// A present value that is not <kind>:<id> also selects no hop and records one warning.
func (r *Runner) notifyFallback(ctx context.Context, db *store.Store) (string, error) {
	if r == nil || strings.TrimSpace(r.Home) == "" {
		return "", nil
	}
	data, err := os.ReadFile(filepath.Join(r.Home, "config.json"))
	if err != nil {
		return "", nil
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return "", nil
	}
	raw, ok := top["notify"]
	if !ok {
		return "", nil
	}
	var body struct {
		Fallback string `json:"fallback"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return "", nil
	}
	fallback := strings.TrimSpace(body.Fallback)
	if fallback == "" {
		return "", nil
	}
	if _, _, ok := notify.ParseOrigin(fallback); !ok {
		if err := r.noteNotifyWarning(ctx, db, fallback); err != nil {
			return "", err
		}
		return "", nil
	}
	return fallback, nil
}

func (r *Runner) projectDir(ctx context.Context, db *store.Store, projectID string) string {
	if db == nil || strings.TrimSpace(projectID) == "" {
		return ""
	}
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(project.RepoPath)
}

func (r *Runner) noteReceiverWarning(ctx context.Context, db *store.Store, reason string) error {
	if db == nil || strings.TrimSpace(reason) == "" {
		return nil
	}
	const entity = "config:notify"
	events, err := db.ListEvents(ctx, entity)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.Type == "notify_warning" && strings.Contains(string(event.Data), reason) {
			return nil
		}
	}
	raw, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: entity,
		Type:   "notify_warning",
		Data:   raw,
	})
}

func (r *Runner) noteNotifyWarning(ctx context.Context, db *store.Store, fallback string) error {
	if db == nil {
		return nil
	}
	const entity = "config:notify"
	events, err := db.ListEvents(ctx, entity)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.Type == "notify_warning" {
			return nil
		}
	}
	raw, err := json.Marshal(map[string]string{
		"fallback": fallback,
		"reason":   "invalid notify.fallback",
	})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: entity,
		Type:   "notify_warning",
		Data:   raw,
	})
}

// handoffDelivery records a missing hermes subscription as a skip, not a delivery
// failure and not a design exception. Any other hop error is a delivery_error.
// Both notes still return nil so the design step does not store design_error.
// ErrNotImplemented is left for the scheduler to continue past.
func (r *Runner) handoffDelivery(ctx context.Context, db *store.Store, msg notify.Message, cause error) error {
	if cause == nil || errors.Is(cause, notify.ErrNotImplemented) || errors.Is(cause, notify.ErrDeliveryCheck) {
		return cause
	}
	var unknown *notify.UnknownAdapterError
	if errors.As(cause, &unknown) {
		// Warn once per adapter kind; the home inbox already has the message.
		if err := r.noteReceiverWarning(ctx, db, "unknown notify adapter "+unknown.Kind+"; delivering to the home inbox only"); err != nil {
			return err
		}
	}
	skip, failed := deliveryErrorParts(cause)
	if skip {
		if err := r.noteDeliverySkip(ctx, db, msg.QuestionID, cause); err != nil {
			return err
		}
	}
	if failed {
		if err := r.noteDelivery(ctx, db, model.Question{ID: msg.QuestionID}, cause); err != nil {
			return err
		}
	}
	return nil
}

func deliveryErrorParts(cause error) (skip, failed bool) {
	var inspect func(error)
	inspect = func(err error) {
		if err == nil {
			return
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, item := range joined.Unwrap() {
				inspect(item)
			}
			return
		}
		if unwrapped, ok := err.(interface{ Unwrap() error }); ok {
			inspect(unwrapped.Unwrap())
			return
		}
		var skipErr *notify.SkipError
		if errors.As(err, &skipErr) {
			skip = true
			return
		}
		var unknown *notify.UnknownAdapterError
		if errors.As(err, &unknown) {
			return
		}
		text := strings.TrimSpace(err.Error())
		if text == "" {
			return
		}
		if strings.Contains(text, "invalid_subscription_id") {
			skip = true
		}
		if text != "invalid_subscription_id" {
			failed = true
		}
	}
	inspect(cause)
	return skip, failed
}

func (r *Runner) noteDeliverySkip(ctx context.Context, db *store.Store, questionID string, cause error) error {
	if db == nil {
		return nil
	}
	reason := notify.SkipReason(cause)
	if reason == "" {
		reason = "缺订阅 id"
	}
	raw, err := json.Marshal(map[string]string{
		"question": questionID,
		"reason":   reason,
	})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "question:" + questionID,
		Type:   "delivery_skip",
		Data:   raw,
	})
}

func cardOriginEvent(ctx context.Context, db *store.Store, cardID string) (string, error) {
	events, err := db.ListEvents(ctx, "card:"+cardID)
	if err != nil {
		return "", err
	}
	origin := ""
	for _, event := range events {
		if event.Type != "origin" {
			continue
		}
		var body struct {
			Origin string `json:"origin"`
		}
		if json.Unmarshal(event.Data, &body) == nil && strings.TrimSpace(body.Origin) != "" {
			origin = body.Origin
		}
	}
	return origin, nil
}

func (r *Runner) noteDelivery(ctx context.Context, db *store.Store, q model.Question, cause error) error {
	raw, err := json.Marshal(map[string]string{
		"question": q.ID,
		"error":    cause.Error(),
	})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "question:" + q.ID,
		Type:   "delivery_error",
		Data:   raw,
	})
}
