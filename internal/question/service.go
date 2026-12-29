package question

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/store"
)

// errEmptyAnswer means Answer was called without a chosen option.
// An empty answer is not stored and does not clear Blocked.
var errEmptyAnswer = errors.New("question: empty answer")

// New returns the question service. deliver may be nil in callers that only read;
// Create still stores the question and, when deliver is non-nil, hands it off.
func New(st *store.Store, deliver notify.Deliverer) Service {
	return &svc{store: st, deliver: deliver}
}

type svc struct {
	store       *store.Store
	deliver     notify.Deliverer
	after       func(context.Context, model.Question) error
	manualGuard func(context.Context, model.Question, string) (bool, string, error)
}

// AfterAnswer registers fn on s. fn runs after a non-empty answer is stored.
// A service that is not the one New returns ignores fn. Callers that never
// register still only save the answer. An empty answer is still not stored.
func AfterAnswer(s Service, fn func(context.Context, model.Question) error) {
	impl, ok := s.(*svc)
	if !ok || impl == nil {
		return
	}
	impl.after = fn
}

// GuardManualAnswer installs the application-owned prerequisite check. An
// affirmative option requires a typed proof of exact local landing or exact no-change. False with no
// error denies the answer but commits a revocation recorded by the guard.
func GuardManualAnswer(s Service, guard func(context.Context, model.Question, string) (bool, string, error)) Service {
	if impl, ok := s.(*svc); ok && impl != nil {
		impl.manualGuard = guard
	}
	return s
}

func (s *svc) Create(ctx context.Context, q model.Question) (model.Question, error) {
	if s.store == nil {
		return model.Question{}, errors.New("question: nil store")
	}
	if strings.TrimSpace(q.Scope) == "" {
		return model.Question{}, errors.New("question: scope required")
	}
	if q.ScopeKind != "card" {
		q.ScopeKind = "node"
	}
	// An unanswered row with the same objective, scope, kind, and text is the
	// stored decision. Reuse it and retry delivery instead of inserting another.
	if existing, ok, err := s.storedDecision(ctx, q); err != nil {
		return model.Question{}, err
	} else if ok {
		if err := s.deliverQuestion(ctx, &existing); err != nil {
			return existing, err
		}
		return existing, nil
	}
	if err := s.store.CreateQuestion(ctx, &q); err != nil {
		return model.Question{}, err
	}
	if err := s.deliverQuestion(ctx, &q); err != nil {
		return q, err
	}
	return q, nil
}

func (s *svc) storedDecision(ctx context.Context, q model.Question) (model.Question, bool, error) {
	all, err := s.store.ListQuestions(ctx, q.Objective)
	if err != nil {
		return model.Question{}, false, err
	}
	text := strings.TrimSpace(q.Text)
	for _, item := range all {
		if item.Objective != q.Objective || item.Scope != q.Scope || item.ScopeKind != q.ScopeKind || item.Kind != q.Kind {
			continue
		}
		if strings.TrimSpace(item.Answer) != "" || strings.TrimSpace(item.Text) != text {
			continue
		}
		return item, true, nil
	}
	return model.Question{}, false, nil
}

func (s *svc) deliverQuestion(ctx context.Context, q *model.Question) error {
	if s.deliver == nil || q == nil || len(q.Deliveries) > 0 {
		return nil
	}
	origin, err := s.questionOrigin(ctx, *q)
	if err != nil {
		return err
	}
	if err := s.deliver.Deliver(ctx, notify.Message{
		QuestionID:  q.ID,
		Objective:   q.Objective,
		Origin:      origin,
		Text:        q.Text,
		RecordEvent: s.store.AppendEvent,
		ShouldDeliver: notify.DeliveryGuard(func(ctx context.Context) (bool, error) {
			current, err := s.store.GetQuestion(ctx, q.ID)
			return current.Answer == "", err
		}),
	}); err != nil {
		return err
	}
	// Deliver can store an answer before it returns. Re-read inside the store
	// transaction and merge the delivery onto that row so the answer stays.
	delivery := model.Delivery{
		At:          time.Now().UTC(),
		Adapter:     "notify",
		Destination: origin,
	}
	return s.store.WithTx(ctx, func(ctx context.Context) error {
		current, err := s.store.GetQuestion(ctx, q.ID)
		if err != nil {
			return err
		}
		current.Deliveries = append(current.Deliveries, delivery)
		if err := s.store.UpdateQuestion(ctx, &current); err != nil {
			return err
		}
		*q = current
		return nil
	})
}

// questionOrigin uses the card's stored origin event for a card-scoped question.
// A card with no origin, and every node-scoped question, keep the objective origin.
func (s *svc) questionOrigin(ctx context.Context, q model.Question) (string, error) {
	origin := ""
	if q.Objective != "" {
		if obj, err := s.store.GetObjective(ctx, q.Objective); err == nil {
			origin = obj.Origin
		}
	}
	if q.ScopeKind != "card" || strings.TrimSpace(q.Scope) == "" {
		return origin, nil
	}
	evs, err := s.store.ListEvents(ctx, "card:"+q.Scope)
	if err != nil {
		return "", err
	}
	for _, ev := range evs {
		if ev.Type != "origin" {
			continue
		}
		var body struct {
			Origin string `json:"origin"`
		}
		if json.Unmarshal(ev.Data, &body) == nil && strings.TrimSpace(body.Origin) != "" {
			origin = body.Origin
		}
	}
	return origin, nil
}

func (s *svc) Answer(ctx context.Context, id, option string) (model.Question, error) {
	q, _, err := s.answer(ctx, id, option, ManualRoute{}, "", nil)
	return q, err
}

// AnswerReviewBlocked is the same answer transaction with optional review
// evidence and a pin for the selected stage. It returns the in-flight review ID.
func AnswerReviewBlocked(ctx context.Context, service Service, id, option string, pin ManualRoute, note string, evidence []string) (model.Question, string, error) {
	s, ok := service.(*svc)
	if !ok || (option != "rereview" && option != "redev" && option != "reject") {
		return model.Question{}, "", errors.New("question: expected a blocked review decision")
	}
	if option == "rereview" && pin.SetChannel && strings.TrimSpace(pin.Channel) == "" {
		return model.Question{}, "", errors.New("question: rereview --channel must not be blank")
	}
	if option == "rereview" && pin.SetModel && strings.TrimSpace(pin.Model) == "" {
		return model.Question{}, "", errors.New("question: rereview --model must not be blank")
	}
	if option == "reject" && pin.Set() {
		return model.Question{}, "", errors.New("question: reject cannot pin a route")
	}
	if option != "rereview" && (note != "" || len(evidence) != 0) {
		return model.Question{}, "", errors.New("question: --note and --evidence require rereview")
	}
	return s.answer(ctx, id, option, pin, note, evidence)
}

func (s *svc) answer(ctx context.Context, id, option string, pin ManualRoute, note string, evidence []string) (model.Question, string, error) {
	var reviewID string
	if s.store == nil {
		return model.Question{}, "", errors.New("question: nil store")
	}
	var q model.Question
	var denied bool
	if err := s.store.WithWriteTx(ctx, func(txCtx context.Context) error {
		var err error
		q, err = s.store.GetQuestion(txCtx, id)
		if err != nil {
			return err
		}
		if strings.TrimSpace(option) == "" {
			return errEmptyAnswer
		}
		if len(q.Options) > 0 && !containsOption(q.Options, option) {
			return fmt.Errorf("question: option %q is not one of the stored choices", option)
		}
		manual := q.Kind == model.QuestionManualIntegration
		decision := model.ManualIntegrationDecision{Question: q.ID, Answer: option}
		count, owner, err := s.store.OptionalManualQuestionClaims(txCtx, q.ID)
		if err != nil {
			return err
		}
		if manual || count != 0 {
			if !manual || count != 1 || owner != "objective:"+q.Objective {
				return errors.New("manual integration decision is not uniquely attributable")
			}
			if os.Getenv(proc.ManagedExecutorEnv) == "1" || s.manualGuard == nil ||
				(option != "confirm" && option != "reject") ||
				(q.Answer != "" && q.Answer != option) {
				return errors.New("manual integration decision is not pending or not from the management session")
			}
			allowed, proof, err := s.manualGuard(txCtx, q, option)
			if err != nil {
				return err
			}
			if !allowed {
				denied = true
				return nil
			}
			if option == "confirm" {
				if proof != model.ManualLandingProofV1 && proof != model.ManualNoChangeProofV1 {
					return errors.New("manual integration confirmation lacks a recognized proof")
				}
				decision.LandingProof = proof
			}
		}
		if !manual && (q.Kind == model.QuestionCustom || option == "rereview" || option == "redev") {
			events, err := s.store.ListEntityEvents(txCtx, "question:"+q.ID, model.EventReviewBlockedDecision)
			if err != nil {
				return err
			}
			if len(events) > 0 || option == "rereview" || option == "redev" {
				answered := q
				reviewID, err = s.answerBlockedReview(txCtx, &answered, events, option, pin, note, evidence)
				if err == nil {
					q = answered
				}
				return err
			}
		}
		if q.Answer == option {
			if !manual {
				if err := s.store.ResumeUnchangedMergeRepair(txCtx, q); err != nil {
					return err
				}
				return s.resumeApprovedCardQuestion(txCtx, q)
			}
			// Journal a validated manual answer if an older row lacks its
			// durable decision; do not duplicate an existing decision.
			events, err := s.store.ListEvents(txCtx, "objective:"+q.Objective)
			if err != nil {
				return err
			}
			attested := false
			for _, e := range events {
				if e.Type != model.EventManualIntegrationDecision {
					continue
				}
				prior, valid := model.ParseHistoricalManualDecision(e.Data)
				if !valid {
					return errors.New("manual integration decision history is not verifiable")
				}
				attested = attested || prior == decision
			}
			if attested {
				return nil
			}
		} else {
			if err := s.saveAnswer(txCtx, &q, option); err != nil {
				return err
			}
			if !manual {
				if err := s.store.ResumeUnchangedMergeRepair(txCtx, q); err != nil {
					return err
				}
				return s.resumeApprovedCardQuestion(txCtx, q)
			}
		}
		body, err := json.Marshal(decision)
		if err != nil {
			return err
		}
		return s.store.AppendEvent(txCtx, &model.Event{Entity: "objective:" + q.Objective, Type: model.EventManualIntegrationDecision, Data: body})
	}); err != nil {
		return q, "", err
	}
	if denied {
		return q, "", errors.New("manual integration decision is no longer authorized by the current handoff")
	}
	if s.after != nil {
		if err := s.after(ctx, q); err != nil {
			return q, "", err
		}
	}
	return q, reviewID, nil
}

func (s *svc) saveAnswer(ctx context.Context, q *model.Question, option string) error {
	q.Answer = option
	if err := s.store.UpdateQuestion(ctx, q); err != nil {
		return err
	}
	retired, err := s.store.RetireLifecycleForQuestion(ctx, q.ID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	answer, err := json.Marshal(map[string]any{
		"answer": q.Answer, "at_ms": now.UnixMilli(), "retired_lifecycle_rows": retired,
	})
	if err != nil {
		return err
	}
	if err := s.store.AppendEvent(ctx, &model.Event{
		Entity: "question:" + q.ID, Type: "question_answered", TS: now, Data: answer,
	}); err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		Question string `json:"question"`
	}{q.ID})
	if err != nil {
		return err
	}
	return s.store.AppendEvent(ctx, &model.Event{
		Entity: "objective:" + q.Objective, Type: model.EventObjectiveDecision, Data: body,
	})
}

// resumeApprovedCardQuestion returns a card-level needs_input wait to ready
// after the bound question is approved. Retry-offer questions keep the
// existing --retry / card recover path. Manual integration answers stay on
// confirm/reject and never enter this helper.
func (s *svc) resumeApprovedCardQuestion(ctx context.Context, q model.Question) error {
	if q.ScopeKind != "card" || q.Answer != "approve" || strings.TrimSpace(q.Scope) == "" {
		return nil
	}
	offered, err := questionHasRetryOffer(ctx, s.store, q.ID)
	if err != nil || offered {
		return err
	}
	card, err := s.store.GetCard(ctx, q.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if card.Objective != q.Objective || card.Status != model.CardNeedsInput || card.WaitQuestionID != q.ID {
		return nil
	}
	if blocker, err := s.resumeBlocker(ctx, card); err != nil || blocker != "" {
		return err
	}
	card.Status = model.CardReady
	card.WaitQuestionID = ""
	card.WaitReason = ""
	return s.store.UpdateCard(ctx, &card)
}

// Called after the current answer has been stored in the writer transaction.
func (s *svc) resumeBlocker(ctx context.Context, card model.Card) (string, error) {
	if other, err := s.store.FindPendingCardQuestion(ctx, card.ID); err != nil {
		return "", err
	} else if other != nil {
		return "another card question is open", nil
	}
	questions, err := s.store.ListQuestions(ctx, card.Objective)
	if err != nil {
		return "", err
	}
	for _, other := range questions {
		if other.Kind == model.QuestionBudget && other.Scope == card.Objective && strings.TrimSpace(other.Answer) == "" {
			return "an objective budget question is open", nil
		}
	}
	return "", nil
}

func questionHasRetryOffer(ctx context.Context, db *store.Store, questionID string) (bool, error) {
	events, err := db.ListEvents(ctx, "question:"+questionID)
	if err != nil {
		return false, err
	}
	for _, event := range events {
		if event.Type == model.EventCardRetryOffered {
			return true, nil
		}
	}
	return false, nil
}

func (s *svc) Pending(ctx context.Context, scope string) ([]model.Question, error) {
	if s.store == nil {
		return nil, errors.New("question: nil store")
	}
	all, err := s.store.ListQuestions(ctx, "")
	if err != nil {
		return nil, err
	}
	out := []model.Question{}
	for _, q := range all {
		if q.Scope == scope && strings.TrimSpace(q.Answer) == "" {
			out = append(out, q)
		}
	}
	return out, nil
}

func (s *svc) Blocked(ctx context.Context, scope string) (bool, error) {
	pending, err := s.Pending(ctx, scope)
	if err != nil {
		return false, err
	}
	return len(pending) > 0, nil
}

func containsOption(options []string, option string) bool {
	for _, item := range options {
		if item == option {
			return true
		}
	}
	return false
}
