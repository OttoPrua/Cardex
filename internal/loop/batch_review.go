package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

type batchVerdict struct {
	ReviewCard string `json:"review_card"`
	AttemptID  string `json:"attempt_id"`
	BatchBase  string `json:"batch_base"`
	BatchHead  string `json:"batch_head"`
	Verdict    string `json:"verdict"`
}

type batchHistory struct {
	batchRange
	passed, open string
	held         map[string]bool
	members      []string
	cards        map[string]model.Card
}

// A concurrent merge can change membership without changing the base.
type batchRange struct {
	objective, repo, ref, base, lastMerge string
}

func batchDevKind(kind model.CardKind) bool {
	switch kind {
	case model.KindDev, model.KindRepair, model.KindRebase, model.KindSkeleton, model.KindBacklog:
		return true
	}
	return false
}

func (st *step) batchHistory() (batchHistory, error) {
	h := batchHistory{cards: make(map[string]model.Card), held: make(map[string]bool)}
	h.objective = st.snap.obj.ID
	h.repo = st.snap.project.RepoPath
	h.ref = model.ComparisonIntegrationRef(st.snap.obj.IntegrationBranch)
	for _, c := range st.snap.cards {
		h.cards[c.ID] = c
	}
	events, err := st.db.BatchReviewEvents(st.ctx, st.snap.obj.ID)
	if err != nil {
		return h, err
	}
	type checkpoint struct {
		model.BatchReviewBind
		offset int
	}
	binds := make(map[string]checkpoint)
	start := 0
	for _, e := range events {
		card := h.cards[strings.TrimPrefix(e.Entity, "card:")]
		switch e.Type {
		case "merge_success":
			if !batchDevKind(card.Kind) {
				continue
			}
			var m struct {
				Old string `json:"expected_old_sha"`
				New string `json:"proposed_sha"`
			}
			// closePredecessors also emits {} for each card in the chain.
			if json.Unmarshal(e.Data, &m) != nil || !model.ExactComparisonOID(m.Old) || m.Old == m.New {
				continue
			}
			if h.base == "" {
				h.base = m.Old
			}
			h.lastMerge = e.ID
			h.members = append(h.members, card.ID)
		case model.EventBatchReviewBind:
			var b model.BatchReviewBind
			if json.Unmarshal(e.Data, &b) != nil || !b.Matches(card) {
				return h, fmt.Errorf("invalid batch review binding on %s", e.Entity)
			}
			binds[card.ID] = checkpoint{b, len(h.members)}
			if !terminalCard(card.Status) {
				h.open = card.ID
			}
		case model.EventBatchReviewVerdict:
			var v batchVerdict
			if err := json.Unmarshal(e.Data, &v); err != nil {
				return h, err
			}
			b, ok := binds[v.ReviewCard]
			if !ok || v.BatchBase != b.BatchBase || v.BatchHead != b.BatchHead {
				continue
			}
			// A retried review cannot reopen or hold an already covered range.
			if b.BatchBase != h.base || b.offset < start {
				continue
			}
			a := st.attempt(v.ReviewCard, v.AttemptID)
			if v.Verdict != "pass" || a.Outcome != model.OutcomePassed || a.BaseCommit != b.BatchHead {
				h.held[b.BatchBase+".."+b.BatchHead] = true
				continue
			}
			h.base, h.passed, start = b.BatchHead, b.BatchHead, b.offset
		}
	}
	h.members = h.members[start:]
	return h, nil
}

func (h batchHistory) participants() ([]string, []string) {
	seen := make(map[string]bool)
	families := make(map[string]bool)
	var members, authors []string
	for _, id := range h.members {
		// Only repair/rebase Deps[0] continues the same branch. Ordinary
		// execution dependencies are not authors of this change.
		for !seen[id] {
			c, ok := h.cards[id]
			if !ok || !batchDevKind(c.Kind) {
				break
			}
			seen[c.ID] = true
			members = append(members, c.ID)
			if f := strings.TrimSpace(c.AuthorFamily); f != "" && !families[f] {
				families[f] = true
				authors = append(authors, f)
			}
			if (c.Kind != model.KindRepair && c.Kind != model.KindRebase) || len(c.Deps) == 0 {
				break
			}
			id = strings.TrimSpace(c.Deps[0])
		}
	}
	slices.Sort(members)
	slices.Sort(authors)
	return members, authors
}

func batchHead(ctx context.Context, repo, ref string) (string, bool) {
	if ref == "" || repo == "" {
		return "", false
	}
	out, err := acceptGit(proc.WithExactGitObjects(ctx), repo, "show-ref", "--verify", "--hash", ref)
	head := strings.TrimSpace(out)
	if err != nil || !model.ExactComparisonOID(head) {
		return "", false
	}
	return head, true
}

// Resolve the exact integration ref both before and after acceptance. The
// completion writer only checks the resulting pin against durable verdicts.
func (st *step) completionHead() (string, bool) {
	if st.snap.obj.Review == string(model.ReviewBatch) {
		return batchHead(st.ctx, st.snap.project.RepoPath, model.ComparisonIntegrationRef(st.snap.obj.IntegrationBranch))
	}
	return st.integrationOID(st.snap.obj.IntegrationBranch)
}

func (st *step) batchCovered(accepted string) (bool, error) {
	if st.snap.obj.Review != string(model.ReviewBatch) {
		return true, nil
	}
	h, err := st.batchHistory()
	if err != nil {
		return false, err
	}
	if h.base == "" {
		return true, nil
	}
	return h.open == "" && accepted != "" && accepted == h.passed, nil
}

// ReviewBatch requests an early checkpoint or explicitly retries a rejected range.
func ReviewBatch(ctx context.Context, db *store.Store, objective string) (string, error) {
	return requestBatchReview(ctx, db, objective, true)
}

// MaybeReviewBatch checks a manual objective after the scheduler drains its
// merge queue without running the automatic design or completion loop.
func MaybeReviewBatch(ctx context.Context, db *store.Store, objective string) error {
	_, err := requestBatchReview(ctx, db, objective, false)
	return err
}

func requestBatchReview(ctx context.Context, db *store.Store, objective string, manual bool) (string, error) {
	var history batchHistory
	err := db.WithTx(ctx, func(tx context.Context) error {
		s, err := loadObjectiveState(tx, db, objective, true)
		if err != nil {
			return err
		}
		st := &step{ctx: tx, db: db, snap: s}
		history, err = st.pendingBatch(manual)
		return err
	})
	if err != nil || history.open != "" || history.base == "" {
		return history.open, err
	}
	ctx = runner.WithCompatibleCredentialEnv(ctx, db.Home())
	return history.triggerBatchReview(ctx, db, LoadConfig(db.Home()), manual)
}

// pendingBatch is database-only. Recompute it under the writer after Git
// verification so a concurrent merge, verdict, or open review takes priority.
func (st *step) pendingBatch(manual bool) (batchHistory, error) {
	obj := st.snap.obj
	if obj.Review != string(model.ReviewBatch) || obj.Status != model.ObjectiveActive {
		if manual {
			return batchHistory{}, fmt.Errorf("objective %s must be active with --review batch", obj.ID)
		}
		return batchHistory{}, nil
	}
	if !manual {
		for _, card := range st.snap.cards {
			if batchDevKind(card.Kind) {
				switch card.Status {
				case model.CardReady, model.CardRunning, model.CardWaiting, model.CardReviewing, model.CardMergeQueued, model.CardHarvesting:
					return batchHistory{}, nil
				}
			}
		}
	}
	return st.batchHistory()
}

func (p batchHistory) triggerBatchReview(ctx context.Context, db *store.Store, cfg Config, manual bool) (string, error) {
	head, ok := batchHead(ctx, p.repo, p.ref)
	var blocked error
	if !ok {
		blocked = fmt.Errorf("无法验证集成分支 %s，请恢复分支后重试。", p.ref)
	} else if p.base == head || !manual && p.held[p.base+".."+head] {
		return "", nil
	} else {
		if _, err := acceptGit(proc.WithExactGitObjects(ctx), p.repo, "merge-base", "--is-ancestor", p.base, head); err != nil {
			blocked = fmt.Errorf("无法确认 %s 是 %s 当前提交 %s 的祖先，请检查集成分支历史并恢复连续的复核范围。", p.base, p.ref, head)
		}
		if current, valid := batchHead(ctx, p.repo, p.ref); !valid || current != head {
			return "", fmt.Errorf("批次复核期间集成分支 %s 已变化，请重试", p.ref)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var id string
	var notices []Notice
	var triggerErr error
	err := db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		s, err := loadSnap(tx, db, p.objective)
		if err != nil {
			return err
		}
		st := &step{ctx: tx, db: db, home: db.Home(), cfg: cfg, snap: s, now: clockFrom(tx)}
		h, err := st.pendingBatch(manual)
		if err != nil || h.open != "" || h.base == "" {
			id = h.open
			return err
		}
		if h.batchRange != p.batchRange {
			return fmt.Errorf("目标 %s 的批次复核范围已变化，请重试", p.objective)
		}
		if blocked != nil {
			if err := st.batchQuestion(blocked.Error()); err != nil {
				return err
			}
			notices = st.notices
			if manual {
				triggerErr = blocked // Return only after committing the question.
			}
			return nil
		}
		if !manual && h.held[p.base+".."+head] {
			return nil
		}
		id, err = st.queueBatchReview(h, head)
		return err
	})
	if err != nil {
		return "", err
	}
	for _, n := range notices {
		triggerErr = errors.Join(triggerErr, notifierFrom(ctx, db.Home()).Deliver(ctx, n))
	}
	return id, triggerErr
}

func (st *step) queueBatchReview(h batchHistory, head string) (string, error) {
	obj := st.snap.obj
	members, authors := h.participants()
	plan := reviewPlan{Mode: model.ReviewFull, Tier: model.TierT1, Why: "批次复核"}
	review, err := st.createCard(model.Card{
		Objective: obj.ID, Kind: model.KindReview, Tier: plan.Tier, Status: model.CardReady,
		Base: head, Review: string(plan.Mode), Title: "批次复核 " + obj.Title,
		Body: reviewBody(plan, "") + fmt.Sprintf("独立复核目标 %s 的集成差异 %s..%s，检查各卡合并后的交互和回归。\n", obj.Title, h.base, head),
	})
	if err != nil {
		return "", err
	}
	return review.ID, st.event("card:"+review.ID, model.EventBatchReviewBind, model.BatchReviewBind{
		Objective: obj.ID, Ref: h.ref, BatchBase: h.base, BatchHead: head, Members: members, AuthorFamilies: authors, ReviewCard: review.ID,
	})
}

func (st *step) batchQuestion(reason string) error {
	id := st.snap.obj.ID
	text := fmt.Sprintf("批次复核受阻。%s 修复后合并新提交，或运行 cardex objective review-batch %s。", reason, id)
	for _, q := range st.snap.questions {
		if q.Scope == id && q.Kind == model.QuestionCustom && q.Answer == "" && q.Text == text {
			return nil
		}
	}
	_, err := st.openFreshQuestion(model.QuestionCustom, id, "objective", text, true)
	return err
}

func (st *step) absorbBatchReview(card model.Card, attempt model.Attempt, b model.BatchReviewBind, verdict, opinion string) error {
	if attempt.BaseCommit != b.BatchHead {
		verdict = verdictBlocked
		opinion = fmt.Sprintf("复核尝试的起点 %s 与绑定提交 %s 不一致。", attempt.BaseCommit, b.BatchHead)
	}
	if err := st.event("objective:"+card.Objective, model.EventBatchReviewVerdict, batchVerdict{
		ReviewCard: card.ID, AttemptID: attempt.ID, BatchBase: b.BatchBase, BatchHead: b.BatchHead, Verdict: verdict,
	}); err != nil {
		return err
	}
	card.Status = model.CardDone
	if err := st.saveCard(card); err != nil {
		return err
	}
	if verdict != "pass" {
		text, _ := truncateOpinion(opinion)
		return st.batchQuestion(fmt.Sprintf("%s (%s..%s) %s %s", card.ID, b.BatchBase, b.BatchHead, verdict, text))
	}
	return nil
}
