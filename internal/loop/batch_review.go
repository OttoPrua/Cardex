package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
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
	base, passed, open string
	held               map[string]bool
	members            []string
	cards              map[string]model.Card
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
			h.members = append(h.members, card.ID)
		case model.EventBatchReviewBind:
			var b model.BatchReviewBind
			if json.Unmarshal(e.Data, &b) != nil || !b.Matches(card) {
				return h, fmt.Errorf("invalid batch review binding on %s", e.Entity)
			}
			binds[card.ID] = checkpoint{b, len(h.members)}
			if !TerminalCard(card.Status) || card.Status == model.CardNeedsInput {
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

func (st *step) batchHead() (string, bool) {
	ref := model.ComparisonIntegrationRef(st.snap.obj.IntegrationBranch)
	if ref == "" || st.snap.project.RepoPath == "" {
		return "", false
	}
	out, err := acceptGit(proc.WithExactGitObjects(st.ctx), st.snap.project.RepoPath, "show-ref", "--verify", "--hash", ref)
	head := strings.TrimSpace(out)
	return head, err == nil && model.ExactComparisonOID(head)
}

// batchCovered is rechecked under the completion writer against the commit
// that passed objective acceptance. No nonempty merge means no checkpoint.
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
	if h.open != "" || accepted == "" || accepted != h.passed {
		return false, nil
	}
	head, ok := st.batchHead()
	return ok && head == accepted, nil
}

// ReviewBatch requests an early checkpoint or explicitly retries a rejected
// range. The automatic caller holds the same writer throughout devStep.
func ReviewBatch(ctx context.Context, db *store.Store, objective string) (string, error) {
	var id string
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		s, err := loadSnap(tx, db, objective)
		if err != nil {
			return err
		}
		if s.obj.Review != string(model.ReviewBatch) || s.obj.Status != model.ObjectiveActive {
			return fmt.Errorf("objective %s must be active with --review batch", objective)
		}
		st := &step{ctx: tx, db: db, home: db.Home(), snap: s, cfg: LoadConfig(db.Home()), now: clockFrom(tx)}
		id, err = st.triggerBatchReview(true)
		return err
	})
	return id, err
}

func (st *step) triggerBatchReview(manual bool) (string, error) {
	obj := st.snap.obj
	if obj.Review != string(model.ReviewBatch) || obj.Status != model.ObjectiveActive {
		return "", nil
	}
	if !manual {
		for _, card := range st.snap.cards {
			if batchDevKind(card.Kind) {
				switch card.Status {
				case model.CardReady, model.CardRunning, model.CardWaiting, model.CardReviewing, model.CardMergeQueued, model.CardHarvesting:
					return "", nil
				}
			}
		}
	}
	h, err := st.batchHistory()
	if err != nil || h.open != "" || h.base == "" {
		return h.open, err
	}
	head, ok := st.batchHead()
	ref := model.ComparisonIntegrationRef(obj.IntegrationBranch)
	if !ok {
		return "", st.batchQuestion(fmt.Sprintf("无法验证集成分支 %s，请恢复分支后重试。", ref))
	}
	if h.base == head || !manual && h.held[h.base+".."+head] {
		return "", nil
	}
	if _, err := acceptGit(proc.WithExactGitObjects(st.ctx), st.snap.project.RepoPath, "merge-base", "--is-ancestor", h.base, head); err != nil {
		if st.ctx.Err() != nil {
			return "", st.ctx.Err()
		}
		return "", st.batchQuestion(fmt.Sprintf("无法确认 %s 是 %s 当前提交 %s 的祖先，请检查集成分支历史并恢复连续的复核范围。", h.base, ref, head))
	}
	members, authors := h.participants()
	review, err := st.createCard(model.Card{
		Objective: obj.ID, Kind: model.KindReview, Tier: model.TierT1, Status: model.CardReady,
		Base: head, Review: string(model.ReviewFull), Title: "批次复核 " + obj.Title,
		Body: fmt.Sprintf("独立复核目标 %s 的集成差异 %s..%s，检查各卡合并后的交互和回归。\n", obj.Title, h.base, head),
	})
	if err != nil {
		return "", err
	}
	return review.ID, st.event("card:"+review.ID, model.EventBatchReviewBind, model.BatchReviewBind{
		Objective: obj.ID, Ref: ref, BatchBase: h.base, BatchHead: head, Members: members, AuthorFamilies: authors, ReviewCard: review.ID,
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
