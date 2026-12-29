package question

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/textclip"
)

// RetryResult is the compact acknowledgment of an answer and a queued retry.
type RetryResult struct {
	Question string           `json:"question"`
	Answer   string           `json:"answer"`
	Card     string           `json:"card"`
	Status   model.CardStatus `json:"status"`
}

// ManualRoute is an optional operator pin supplied with recover or --retry.
type ManualRoute struct {
	Channel    string
	Model      string
	SetChannel bool
	SetModel   bool
}

func (r ManualRoute) Set() bool {
	return r.SetChannel || r.SetModel
}

// AnswerAndRetry records approval and returns a card to the scheduler in one
// transaction. It does not bypass routing, authorization, or budget checks, or
// start an executor itself.
func AnswerAndRetry(ctx context.Context, db *store.Store, id, option string) (RetryResult, error) {
	return AnswerAndRetryRoute(ctx, db, id, option, ManualRoute{})
}

// AnswerAndRetryRoute is AnswerAndRetry with an optional replacement pin.
func AnswerAndRetryRoute(ctx context.Context, db *store.Store, id, option string, routePin ManualRoute) (RetryResult, error) {
	return queueRetry(ctx, db, id, option, "", routePin)
}

// RetryApprovedAutoRoute consumes a previously answered, exact current
// scheduler offer. Bare recovery is not approval and cannot target a stale
// question. Use AnswerAndRetry for the combined, unanswered form.
func RetryApprovedAutoRoute(ctx context.Context, db *store.Store, cardID string) (RetryResult, error) {
	return RetryApprovedAutoRoutePin(ctx, db, cardID, ManualRoute{})
}

// RetryApprovedAutoRoutePin recovers an approved card, optionally writing a
// replacement channel/model pin and returning a needs_input card to ready.
// A replacement pin uses the same approval, kind, wait, budget, and pending
// checks as bare recover; it only changes the route source.
func RetryApprovedAutoRoutePin(ctx context.Context, db *store.Store, cardID string, routePin ManualRoute) (RetryResult, error) {
	if cardID == "" {
		return RetryResult{}, retryError("a card ID is required")
	}
	return queueRetry(ctx, db, "", "approve", cardID, routePin)
}

// AnswerWithManualRoute routes a blocked decision to the selected stage.
// For a card-scoped approve it saves the answer and writes an operator
// channel/model pin in one transaction. Returning the card to ready follows
// resumeApprovedCardQuestion: the card must be waiting on this question, the
// question must not be a retry offer, and no other blocker may remain.
func AnswerWithManualRoute(ctx context.Context, db *store.Store, svc Service, id, option string, routePin ManualRoute) (model.Question, error) {
	if svc == nil {
		svc = New(db, nil)
	}
	if !routePin.Set() {
		return svc.Answer(ctx, id, option)
	}
	if option == "rereview" || option == "redev" {
		q, _, err := AnswerReviewBlocked(ctx, svc, id, option, routePin, "", nil)
		return q, err
	}
	var q model.Question
	err := db.WithWriteTx(ctx, func(ctx context.Context) error {
		var err error
		q, err = svc.Answer(ctx, id, option)
		if err != nil {
			return err
		}
		if option != "approve" || q.ScopeKind != "card" || strings.TrimSpace(q.Scope) == "" {
			return fmt.Errorf("question answer --channel/--model requires a card-scoped approve")
		}
		c, err := db.GetCard(ctx, q.Scope)
		if err != nil {
			return err
		}
		if err := writeManualRoute(ctx, db, &c, routePin); err != nil {
			return err
		}
		return db.UpdateCard(ctx, &c)
	})
	if err != nil {
		return q, err
	}
	return q, nil
}

type rereviewReceipt struct {
	ReviewCardID    string `json:"review_card_id"`
	CandidateHead   string `json:"candidate_head"`
	SourceAttemptID string `json:"source_attempt_id"`
}

// answerBlockedReview runs inside Answer's writer transaction. An answer
// belongs to a single round, even when another round reviews the same SHA.
func (s *svc) answerBlockedReview(ctx context.Context, q *model.Question, events []model.Event, option string, pin ManualRoute, note string, evidence []string) (string, error) {
	var binding model.ReviewBlockedDecision
	if len(events) != 1 || json.Unmarshal(events[0].Data, &binding) != nil ||
		q.Kind != model.QuestionCustom || q.ScopeKind != "card" || q.Scope == "" || q.Scope != binding.ParentCardID ||
		binding.ReviewCardID == "" || binding.ReviewAttemptID == "" || !containsOption(q.Options, option) {
		return "", errors.New("question: missing or invalid review_blocked_decision binding")
	}
	if option != "rereview" && option != "redev" && option != "reject" {
		return "", errors.New("question: blocked review requires rereview, redev or reject")
	}
	parent, err := s.store.GetCard(ctx, binding.ParentCardID)
	if err != nil {
		return "", err
	}
	if q.Answer != "" {
		if q.Answer != option {
			return "", errors.New("question: blocked review already answered")
		}
		target := parent
		var reviewID string
		if option == "rereview" {
			target, err = s.liveRereview(ctx, q.ID, parent, binding)
			if err != nil {
				return "", err
			}
			reviewID = target.ID
		}
		if (pin.SetChannel && strings.TrimSpace(pin.Channel) != target.ManualChannel) ||
			(pin.SetModel && strings.TrimSpace(pin.Model) != target.ManualModel) {
			return "", errors.New("question: already answered, --channel/--model does not match the recorded manual pin")
		}
		if note != "" || len(evidence) > 0 {
			if err := s.checkSupplementReplay(ctx, binding, note, evidence); err != nil {
				return "", err
			}
		}
		return reviewID, nil
	}
	if parent.Status != model.CardNeedsInput || parent.WaitQuestionID != q.ID {
		return "", errors.New("question: parent is no longer waiting on this blocked review")
	}
	if option == "reject" {
		return "", s.saveAnswer(ctx, q, option)
	}
	switch parent.Kind {
	case model.KindDev, model.KindSkeleton, model.KindRepair, model.KindRebase, model.KindBacklog:
	default:
		return "", errors.New("question: blocked review has no development parent")
	}
	if option == "rereview" {
		if err := s.verifyReviewCandidate(ctx, parent, binding); err != nil {
			return "", err
		}
	}
	if err := s.saveAnswer(ctx, q, option); err != nil {
		return "", err
	}
	if blocker, err := s.resumeBlocker(ctx, parent); err != nil {
		return "", err
	} else if blocker != "" {
		return "", fmt.Errorf("question: cannot %s while %s", option, blocker)
	}
	parent.WaitQuestionID, parent.WaitReason = "", ""
	if option == "redev" {
		if pin.Set() {
			if err := writeManualRoute(ctx, s.store, &parent, pin); err != nil {
				return "", err
			}
		}
		parent.Status = model.CardReady
		return "", s.store.UpdateCard(ctx, &parent)
	}
	return s.openRereview(ctx, *q, parent, binding, pin, note, evidence)
}

func (s *svc) openRereview(ctx context.Context, q model.Question, parent model.Card, binding model.ReviewBlockedDecision, pin ManualRoute, note string, evidence []string) (string, error) {
	prior, err := s.store.GetCard(ctx, binding.ReviewCardID)
	if err != nil {
		return "", err
	}
	attempt, err := s.store.GetAttempt(ctx, binding.ReviewAttemptID)
	if err != nil {
		return "", err
	}
	subject, _ := model.ReviewSubject(prior)
	if prior.Kind != model.KindReview || subject != parent.ID || prior.Objective != q.Objective || attempt.Card != prior.ID ||
		(attempt.BaseCommit != "" && attempt.BaseCommit != binding.CandidateHead && attempt.BaseCommit != binding.CandidateBase) {
		return "", errors.New("question: prior review does not match the blocked decision")
	}
	if note != "" || len(evidence) > 0 {
		if err := s.store.AppendReviewSupplement(ctx, parent.ID, model.ReviewSupplement{
			CandidateHead: binding.CandidateHead, SourceAttemptID: binding.SourceAttemptID,
			Note: note, EvidencePaths: evidence, AddedBy: "manager", At: time.Now().UTC(),
		}); err != nil {
			return "", err
		}
	}
	if prior.Review == "" {
		prior.Review = string(model.ReviewFull)
	}
	prior.RetainReviewFloor(attempt)
	hold := &prior
	if pin.Set() {
		hold = nil
	}
	body := "复核模式：review（正常复核）。\n"
	if prior.Review == string(model.ReviewCheck) {
		body = "复核模式：check（完成度检查）。只核对目标和交付物清单，不评审代码质量。\n"
	}
	body += "请独立复核当前候选，核实补充证据。\n"
	review := model.NewReviewChild(parent, prior.Review, prior.Tier, body, hold)
	review.Budget = prior.Budget
	if pin.Set() {
		// CreateCard records the manual pin once it has allocated the child ID.
		applyManualRoute(&review, pin)
	}
	if err := s.store.CreateCard(ctx, &review); err != nil {
		return "", err
	}
	data, err := json.Marshal(rereviewReceipt{review.ID, binding.CandidateHead, binding.SourceAttemptID})
	if err != nil {
		return "", err
	}
	if err := s.store.AppendEvent(ctx, &model.Event{Entity: "question:" + q.ID, Type: model.EventBlockedReviewRereview, Data: data}); err != nil {
		return "", err
	}
	// ReviewProgress follows the latest plan on the parent, even for the same SHA.
	wire, _ := model.TranslateLegacyTier(review.Tier)
	plan, err := json.Marshal(map[string]string{
		"card": parent.ID, "review": review.ID, "mode": review.Review, "reason": "rereview",
		"tier": string(wire), "tier_convention": model.LegacyTierWire,
	})
	if err != nil {
		return "", err
	}
	if err := s.store.AppendEvent(ctx, &model.Event{Entity: "card:" + parent.ID, Type: "review_planned", Data: plan}); err != nil {
		return "", err
	}
	parent.Status = model.CardReviewing
	return review.ID, s.store.UpdateCard(ctx, &parent)
}

func (s *svc) verifyReviewCandidate(ctx context.Context, parent model.Card, binding model.ReviewBlockedDecision) error {
	attempts, err := s.store.ListAttempts(ctx, parent.ID)
	if err != nil {
		return err
	}
	var latest model.Attempt
	for _, a := range attempts {
		if latest.ID == "" || a.Index > latest.Index || (a.Index == latest.Index && a.ID > latest.ID) {
			latest = a
		}
	}
	if latest.Outcome != model.OutcomePassed || latest.ID != binding.SourceAttemptID ||
		latest.HeadCommit == "" || latest.HeadCommit != binding.CandidateHead ||
		latest.BaseCommit == "" || latest.BaseCommit != binding.CandidateBase {
		return errors.New("question: blocked candidate no longer matches the latest passed attempt")
	}
	obj, err := s.store.GetObjective(ctx, parent.Objective)
	if err != nil || obj.Project == "" {
		return err
	}
	project, err := s.store.GetProject(ctx, obj.Project)
	if err != nil || project.RepoPath == "" {
		return err
	}
	if !harvest.IsCommitID(binding.CandidateBase) || !harvest.IsCommitID(binding.CandidateHead) ||
		proc.Git(proc.WithExactGitObjects(ctx), nil, "-C", project.RepoPath, "merge-base", "--is-ancestor", binding.CandidateBase, binding.CandidateHead).Run() != nil {
		return errors.New("question: cannot verify candidate base is an ancestor of the reviewed head")
	}
	return nil
}

func (s *svc) liveRereview(ctx context.Context, qid string, parent model.Card, binding model.ReviewBlockedDecision) (model.Card, error) {
	events, err := s.store.ListEntityEvents(ctx, "question:"+qid, model.EventBlockedReviewRereview)
	if err != nil {
		return model.Card{}, err
	}
	var receipt rereviewReceipt
	if parent.Status != model.CardReviewing || len(events) != 1 || json.Unmarshal(events[0].Data, &receipt) != nil ||
		receipt.CandidateHead != binding.CandidateHead || receipt.SourceAttemptID != binding.SourceAttemptID {
		return model.Card{}, errors.New("question: no matching rereview in flight")
	}
	review, err := s.store.GetCard(ctx, receipt.ReviewCardID)
	if err != nil {
		return model.Card{}, err
	}
	if review.Kind != model.KindReview || review.Objective != parent.Objective || !slices.Equal(review.Deps, []string{parent.ID}) ||
		review.Status == model.CardDone || review.Status == model.CardMerged || review.Status == model.CardFailed || review.Status == model.CardCanceled {
		return model.Card{}, errors.New("question: recorded rereview is no longer active")
	}
	return review, nil
}

func (s *svc) checkSupplementReplay(ctx context.Context, binding model.ReviewBlockedDecision, note string, evidence []string) error {
	hints, err := s.store.ListReviewSupplements(ctx, binding.ParentCardID, binding.CandidateHead)
	if err != nil {
		return err
	}
	// Compare the bounded values returned by ListReviewSupplements. Mirror
	// store.normalizeReviewSupplement without mutating a shared request slice.
	note = strings.TrimSpace(textclip.TruncateHead(strings.TrimSpace(note), 1024))
	var paths []string
	for _, path := range evidence {
		path = strings.TrimSpace(path)
		if path == "" || len(path) > 512 || strings.ContainsAny(path, "\x00\r\n") {
			continue
		}
		path = filepath.Clean(path)
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
			if len(paths) == 8 {
				break
			}
		}
	}
	if note == "" && len(paths) == 0 {
		return errors.New("question: rereview supplement requires a note or evidence path")
	}
	for _, hint := range hints {
		if hint.SourceAttemptID == binding.SourceAttemptID && hint.AddedBy == "manager" &&
			(note == "" || hint.Note == note) &&
			(len(paths) == 0 || slices.Equal(hint.EvidencePaths, paths)) {
			return nil
		}
	}
	return errors.New("question: already answered, --note/--evidence does not match a recorded review supplement")
}

func queueRetry(ctx context.Context, db *store.Store, id, option, approvedCard string, routePin ManualRoute) (RetryResult, error) {
	var result RetryResult
	err := db.WithWriteTx(ctx, func(ctx context.Context) error {
		if approvedCard != "" {
			c, err := db.GetCard(ctx, approvedCard)
			if err != nil {
				return err
			}
			if shot, err := db.SingleShot(ctx, c.ID); err != nil {
				return err
			} else if shot.Enabled() {
				return retryError("a protected single-shot card never authorizes retry")
			}
			if c.WaitQuestionID == "" {
				return retryError("there is no current retry decision to recover")
			}
			id = c.WaitQuestionID
		}
		q, err := db.GetQuestion(ctx, id)
		if err != nil {
			return err
		}
		if option != "approve" || !containsOption(q.Options, option) {
			return retryError("select the stored approve option to queue a retry")
		}
		if approvedCard == "" && q.Answer != "" {
			return retryError("the question is already answered")
		}
		if approvedCard != "" && (q.Answer != option || q.Scope != approvedCard) {
			return retryError("the current card retry has not been approved")
		}
		if q.ScopeKind != "card" || q.Kind != model.QuestionCustom || q.Scope == "" || q.Objective == "" {
			return retryError("this is not a card retry question")
		}
		c, err := db.GetCard(ctx, q.Scope)
		if err != nil {
			return err
		}
		if approvedCard == "" {
			if shot, err := db.SingleShot(ctx, c.ID); err != nil {
				return err
			} else if shot.Enabled() {
				return retryError("a protected single-shot card never authorizes retry")
			}
		}
		if c.Objective != q.Objective || c.Status != model.CardNeedsInput || c.WaitQuestionID != q.ID || c.WaitReason != "" ||
			!c.Kind.CanRecoverManually() || readOnlyHistory(c.Legacy.Status) {
			return retryError("the question is not the current retry blocker for this card")
		}
		obj, err := db.GetObjective(ctx, c.Objective)
		if err != nil {
			return err
		}
		if obj.Status != model.ObjectiveActive {
			return retryError("the objective is not active")
		}
		if c.Node != "" {
			node, err := db.GetNode(ctx, c.Node)
			if err != nil {
				return err
			}
			if node.Objective != obj.ID || node.Status != model.NodeFrozen {
				return retryError("the card is not on a frozen node in this objective")
			}
		}
		var pin route.RecoveryAuthorization
		if c.Kind != model.KindReview {
			attempts, err := db.ListAttempts(ctx, c.ID)
			if err != nil {
				return err
			}
			latest, ok := latestSettledAttempt(attempts)
			if !ok {
				return retryError("there is no settled transient failure to retry")
			}
			offered, err := hasRetryOffer(ctx, db, q.ID, c.ID, latest)
			if err != nil {
				return err
			}
			if !offered {
				return retryError("the scheduler did not offer a retry for the latest transient failure")
			}
			if !routePin.Set() {
				pin, err = recoverPin(ctx, db, c, obj, latest, q.ID, approvedCard != "")
				if err != nil {
					return err
				}
			}
		} else if !routePin.Set() {
			attempts, err := db.ListAttempts(ctx, c.ID)
			if err != nil {
				return err
			}
			if latest, ok := latestSettledAttempt(attempts); ok {
				offered, err := hasRetryOffer(ctx, db, q.ID, c.ID, latest)
				if err != nil {
					return err
				}
				if offered {
					pin, err = recoverPin(ctx, db, c, obj, latest, q.ID, approvedCard != "")
					if err != nil {
						return err
					}
				}
			}
		}
		questions, err := db.ListQuestions(ctx, obj.ID)
		if err != nil {
			return err
		}
		for _, other := range questions {
			if other.Kind == model.QuestionBudget && other.Scope == obj.ID && strings.TrimSpace(other.Answer) == "" {
				return retryError("the objective has a pending budget decision")
			}
		}
		policy, err := db.StrictAttemptPolicy(ctx, obj.ID)
		if err != nil {
			return err
		}
		if policy != nil {
			attempts, err := db.ListAttempts(ctx, c.ID)
			if err != nil {
				return err
			}
			target := model.Route{Channel: c.Channel, Model: c.Model}
			if target.Channel == "" {
				target.Channel = obj.Channel
			}
			if target.Model == "" {
				target.Model = obj.Model
			}
			if len(attempts) > 0 {
				target = attempts[len(attempts)-1].Route
			}
			if pin.Route.Channel != "" {
				target = pin.Route
			}
			if routePin.Channel != "" {
				target = model.Route{Channel: routePin.Channel, Model: routePin.Model}
			}
			if _, err := db.StrictBudgetAdmission(ctx, c, target); err != nil {
				if errors.Is(err, store.ErrStrictBudgetBlocked) {
					return retryError(err.Error())
				}
				return err
			}
		} else {
			atLimit, err := db.ObjectiveTokenLimitReached(ctx, obj.ID, obj.Budget.HardTokens)
			if err != nil {
				return err
			}
			if atLimit {
				return retryError("the objective has reached its hard token budget")
			}
		}

		if approvedCard == "" {
			if _, err := New(db, nil).Answer(ctx, q.ID, option); err != nil {
				return err
			}
		}
		// The cross-objective check comes after recording this answer so the
		// pending lookup can't just return the question we're clearing. This
		// temporary answer is rolled back if another blocker exists.
		if other, err := db.FindPendingCardQuestion(ctx, c.ID); err != nil {
			return err
		} else if other != nil {
			return retryError("the card has another pending question")
		}
		c.Status = model.CardReady
		c.WaitQuestionID = ""
		c.WaitReason = ""
		if routePin.Set() {
			if err := writeManualRoute(ctx, db, &c, routePin); err != nil {
				return err
			}
		} else if pin.Route.Channel != "" {
			ev, err := route.RecoveryPinEvent(c.ID, pin)
			if err != nil {
				return err
			}
			if err := db.AppendEvent(ctx, &ev); err != nil {
				return err
			}
			c.Channel, c.Model = pin.Route.Channel, pin.Route.Model
		}
		if err := db.UpdateCard(ctx, &c); err != nil {
			return err
		}
		data, err := json.Marshal(struct {
			Question string `json:"question"`
		}{Question: q.ID})
		if err != nil {
			return err
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + c.ID, Type: "question_retry", Data: data}); err != nil {
			return err
		}
		result = RetryResult{Question: q.ID, Answer: option, Card: c.ID, Status: c.Status}
		return nil
	})
	if err != nil {
		return RetryResult{}, err
	}
	return result, nil
}

// recoverPin checks the precise previous fallback, not historical questions or
// terminal attempts on the same channel from an earlier switch generation.
func recoverPin(ctx context.Context, db *store.Store, c model.Card, obj model.Objective, latest model.Attempt, questionID string, requireAuto bool) (route.RecoveryAuthorization, error) {
	events, err := db.ListEvents(ctx, "card:"+c.ID)
	if err != nil {
		return route.RecoveryAuthorization{}, err
	}
	auto := route.LatestAutoSelection(events, c.ID)
	if auto.Channel == "" || c.Channel != auto.Channel {
		if requireAuto {
			return route.RecoveryAuthorization{}, retryError("the card is not on the current automatic route")
		}
		return route.RecoveryAuthorization{}, nil
	}
	if auto.EventID == "" || latest.Route.Channel != auto.Channel ||
		latest.StartedAt.IsZero() || latest.StartedAt.Before(auto.At) {
		return route.RecoveryAuthorization{}, retryError("the approved attempt is not from the current automatic switch")
	}
	block, exists := route.FallbackRetryBlockFor(c, events)
	if !exists || block.Question != questionID || block.Attempt != latest.ID {
		return route.RecoveryAuthorization{}, retryError("this question no longer authorizes the current automatic switch")
	}
	channelID, modelName, ok := route.RestartTarget(c, obj, events, auto.Channel)
	if !ok {
		return route.RecoveryAuthorization{}, retryError("there is no recorded channel to recover")
	}
	channel, err := db.GetChannel(ctx, channelID)
	if err != nil || channel.HealthBlocksModel(modelName) || (modelName != "" && !slices.Contains(channel.Models, modelName)) {
		return route.RecoveryAuthorization{}, retryError("the recorded recovery channel or model is unavailable")
	}
	return route.RecoveryAuthorization{Route: model.Route{Channel: channelID, Model: modelName}, Question: questionID, Attempt: latest.ID, AutoRoute: auto.EventID}, nil
}

func retryError(reason string) error {
	return fmt.Errorf("question --retry: %s; no answer or retry was recorded", reason)
}

func readOnlyHistory(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "done", "failed", "canceled", "unparsed":
		return true
	default:
		return false
	}
}

func latestSettledAttempt(attempts []model.Attempt) (model.Attempt, bool) {
	var last model.Attempt
	seen := make(map[int]bool, len(attempts))
	for _, a := range attempts {
		if a.EndedAt.IsZero() || a.Outcome == "" || seen[a.Index] {
			return model.Attempt{}, false
		}
		seen[a.Index] = true
		if last.ID == "" || a.Index > last.Index {
			last = a
		}
	}
	return last, last.ID != ""
}

func hasRetryOffer(ctx context.Context, db *store.Store, questionID, cardID string, latest model.Attempt) (bool, error) {
	events, err := db.ListEvents(ctx, "question:"+questionID)
	if err != nil {
		return false, err
	}
	var matched bool
	for _, event := range events {
		if event.Type != model.EventCardRetryOffered {
			continue
		}
		// There is exactly one offer per newly issued question.
		var offer model.CardRetryOffer
		if matched || json.Unmarshal(event.Data, &offer) != nil ||
			offer.Card != cardID || offer.Attempt != latest.ID || !offer.Reason.Permits(latest) {
			return false, nil
		}
		matched = true
	}
	return matched, nil
}

func writeManualRoute(ctx context.Context, db *store.Store, c *model.Card, routePin ManualRoute) error {
	applyManualRoute(c, routePin)
	return db.SetManualPin(ctx, c)
}

func applyManualRoute(c *model.Card, routePin ManualRoute) {
	if routePin.SetChannel {
		c.Channel = strings.TrimSpace(routePin.Channel)
	}
	if routePin.SetModel {
		c.Model = strings.TrimSpace(routePin.Model)
	}
	c.ManualChannel, c.ManualModel = c.Channel, c.Model
}
