package sched

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// incrementalReviewScopeKey is the config.json switch for an optional
// previous-candidate range on an independent review handoff. Only the
// exact string "on" enables it. A missing file, empty file, absent key,
// or any other value leaves the handoff unchanged.
const incrementalReviewScopeKey = "incremental_review_scope"

// reviewScope is the proven range from the previous candidate to the current
// one. It carries commit coordinates and paths only: no review prose and no
// earlier verdict.
type reviewScope struct {
	OriginalBase              string   `json:"original_base"`
	PreviousCandidate         string   `json:"previous_candidate"`
	Candidate                 string   `json:"candidate"`
	ChangedPathsSincePrevious []string `json:"changed_paths_since_previous"`
}

func incrementalReviewScopeEnabled(home string) bool {
	if strings.TrimSpace(home) == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return false
	}
	raw, ok := top[incrementalReviewScopeKey]
	if !ok || len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	return value == "on"
}

// deriveIncrementalReviewScope returns the previous-candidate range only when
// the recorded coordinates and git ancestry agree. A fork, rebase, missing
// parent, or ambiguous merge yields nil so the caller keeps today's handoff.
// It does not read review opinions or move an old verdict onto the new SHA.
func deriveIncrementalReviewScope(ctx context.Context, db *store.Store, source model.Card, current model.Attempt, repo string, cumulative *stageDiff) (*reviewScope, error) {
	if cumulative == nil || !harvest.IsCommitID(cumulative.Base) || !harvest.IsCommitID(cumulative.Candidate) {
		return nil, nil
	}
	if current.HeadCommit != cumulative.Candidate || !harvest.IsCommitID(current.BaseCommit) || current.BaseCommit == current.HeadCommit {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	attempts, err := reviewScopeLineageAttempts(ctx, db, source)
	if err != nil || len(attempts) == 0 {
		return nil, err
	}
	heads, ok := priorCandidateHeads(ctx, repo, attempts, current)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	previous, ok := closestAncestorHead(ctx, repo, heads, current.HeadCommit)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ok || previous != current.BaseCommit || previous == current.HeadCommit {
		return nil, nil
	}
	if !stageAncestor(ctx, repo, cumulative.Base, previous) || !stageAncestor(ctx, repo, previous, current.HeadCommit) {
		return nil, ctx.Err()
	}
	paths, err := harvest.FrozenStagePaths(ctx, repo, previous, current.HeadCommit)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	if paths == nil {
		paths = []string{}
	}
	return &reviewScope{
		OriginalBase:              cumulative.Base,
		PreviousCandidate:         previous,
		Candidate:                 current.HeadCommit,
		ChangedPathsSincePrevious: slices.Clone(paths),
	}, nil
}

// priorCandidateHeads collects completed candidate SHAs on the same branch.
// A head that is not an ancestor of the current candidate, or a coordinate
// that is not a full commit id, makes the whole range unusable.
func priorCandidateHeads(ctx context.Context, repo string, attempts []model.Attempt, current model.Attempt) ([]string, bool) {
	var heads []string
	seen := map[string]bool{}
	for _, earlier := range attempts {
		if earlier.ID == current.ID || earlier.Branch != current.Branch || earlier.Outcome == "" {
			continue
		}
		if earlier.Card == current.Card && earlier.Index > current.Index {
			continue
		}
		if earlier.Card == current.Card && earlier.Index == current.Index {
			return nil, false
		}
		head := earlier.HeadCommit
		if head == "" {
			continue
		}
		if !harvest.IsCommitID(head) || !harvest.IsCommitID(earlier.BaseCommit) {
			return nil, false
		}
		if !stageAncestor(ctx, repo, earlier.BaseCommit, head) {
			return nil, false
		}
		if head != current.HeadCommit && !stageAncestor(ctx, repo, head, current.HeadCommit) {
			return nil, false
		}
		if head == current.HeadCommit || seen[head] {
			continue
		}
		seen[head] = true
		heads = append(heads, head)
	}
	return heads, true
}

// closestAncestorHead is the unique recorded candidate that sits immediately
// before current. Two incomparable ancestors, such as merge parents, are not
// a single previous candidate.
func closestAncestorHead(ctx context.Context, repo string, heads []string, current string) (string, bool) {
	if len(heads) == 0 || !harvest.IsCommitID(current) {
		return "", false
	}
	var closest []string
	for _, head := range heads {
		if head == current || !stageAncestor(ctx, repo, head, current) {
			continue
		}
		dominated := false
		for _, other := range heads {
			if other == head || other == current {
				continue
			}
			if stageAncestor(ctx, repo, head, other) && stageAncestor(ctx, repo, other, current) {
				dominated = true
				break
			}
		}
		if !dominated {
			closest = append(closest, head)
		}
	}
	if len(closest) != 1 {
		return "", false
	}
	return closest[0], true
}

// reviewScopeLineageAttempts is the source card plus repair/rebase parents.
// A broken or cyclic parent link is incomplete lineage and returns no attempts.
func reviewScopeLineageAttempts(ctx context.Context, db *store.Store, source model.Card) ([]model.Attempt, error) {
	seen := map[string]bool{}
	cur := source
	var all []model.Attempt
	for {
		if cur.ID == "" || seen[cur.ID] {
			return nil, nil
		}
		seen[cur.ID] = true
		attempts, err := db.ListAttempts(ctx, cur.ID)
		if err != nil {
			return nil, err
		}
		all = append(all, attempts...)
		if cur.Kind != model.KindRepair && cur.Kind != model.KindRebase {
			return all, nil
		}
		if len(cur.Deps) == 0 || strings.TrimSpace(cur.Deps[0]) == "" {
			return nil, nil
		}
		parent, err := db.GetCard(ctx, strings.TrimSpace(cur.Deps[0]))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		cur = parent
	}
}

// acceptsReviewScope reports whether adding the scope keeps every other stage
// field and stays inside the stage prompt budget.
func acceptsReviewScope(without, with []byte) bool {
	if len(with) == 0 || len(with) > stagePromptLimit || !onlyAddsReviewScope(without, with) {
		return false
	}
	var doc struct {
		Scope reviewScope `json:"review_scope"`
	}
	if json.Unmarshal(with, &doc) != nil {
		return false
	}
	scope := doc.Scope
	if !harvest.IsCommitID(scope.OriginalBase) || !harvest.IsCommitID(scope.PreviousCandidate) || !harvest.IsCommitID(scope.Candidate) {
		return false
	}
	if scope.PreviousCandidate == scope.Candidate || scope.ChangedPathsSincePrevious == nil {
		return false
	}
	return true
}

func onlyAddsReviewScope(without, with []byte) bool {
	var base, next map[string]json.RawMessage
	if json.Unmarshal(without, &base) != nil || json.Unmarshal(with, &next) != nil || base == nil || next == nil {
		return false
	}
	raw, ok := next["review_scope"]
	if !ok || len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	delete(next, "review_scope")
	if len(base) != len(next) {
		return false
	}
	for key, value := range base {
		if !bytes.Equal(value, next[key]) {
			return false
		}
	}
	return true
}
