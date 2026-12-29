package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

// Review policy, docs/review-policy.md.
//
// A passed dev-family card resolves its review mode card → objective →
// project; the first non-empty value wins and all empty means auto.
// auto is review for dev-family kinds. off merges without a review card.
// check opens a T3 completion check. review opens a review whose tier
// follows the diff: small and low-risk goes to T3, risky or large to T1,
// the rest stays at the author's tier.

// Review verdicts beyond pass and rework.
const (
	verdictBlocked  = "blocked"  // 复核方无法核实（环境、权限、缺资料）：转人工，不计返工。
	verdictEscalate = "escalate" // 复核方没把握：升一档重新复核，不计返工。
)

// Diff thresholds for the review tier.
const (
	smallDiffLines = 60
	smallDiffFiles = 3
	largeDiffLines = 600
	largeDiffFiles = 20
)

var riskyPath = regexp.MustCompile(`(?i)(sandbox|permission|auth|secret|credential|token|password|migrat|schema|security|crypto|\.github/workflows/|dockerfile|\.plist$|launchd)`)

type reviewPlan struct {
	Mode model.ReviewMode
	Tier model.Tier
	Why  string
}

// reviewModeFor resolves card, then objective, then project. Batch
// objectives permit only check and review to opt back into a per-card gate.
func reviewModeFor(card model.Card, obj model.Objective, project model.Project) model.ReviewMode {
	if obj.Review == string(model.ReviewBatch) && card.Review != string(model.ReviewFull) && card.Review != string(model.ReviewCheck) {
		return model.ReviewBatch
	}
	for _, v := range []string{card.Review, obj.Review, project.Review} {
		if m := model.ReviewMode(strings.TrimSpace(v)); m != model.ReviewInherit {
			if m == model.ReviewAuto {
				break
			}
			return m
		}
	}
	return model.ReviewFull
}

type diffStat struct {
	Files int
	Lines int
	Paths []string
}

// planReview decides the mode and, for check and review, the reviewer tier.
func planReview(card model.Card, obj model.Objective, project model.Project, stat *diffStat) reviewPlan {
	mode := reviewModeFor(card, obj, project)
	switch mode {
	case model.ReviewBatch:
		return reviewPlan{Mode: mode, Why: "objective batch review"}
	case model.ReviewOff:
		return reviewPlan{Mode: mode, Why: "review off"}
	case model.ReviewCheck:
		return reviewPlan{Mode: mode, Tier: model.TierT3, Why: "completion check"}
	}
	author := card.Tier
	if author == "" {
		author = model.DefaultTier(card.Kind)
	}
	if stat == nil {
		return reviewPlan{Mode: model.ReviewFull, Tier: model.TierT1, Why: "diff unavailable"}
	}
	for _, p := range stat.Paths {
		if riskyPath.MatchString(p) || forbiddenHit(p, project.ForbiddenPaths) {
			return reviewPlan{Mode: model.ReviewFull, Tier: model.TierT1, Why: "risky path " + p}
		}
	}
	if stat.Lines > largeDiffLines || stat.Files > largeDiffFiles {
		return reviewPlan{Mode: model.ReviewFull, Tier: model.TierT1, Why: fmt.Sprintf("large diff %d lines %d files", stat.Lines, stat.Files)}
	}
	if stat.Lines <= smallDiffLines && stat.Files <= smallDiffFiles {
		return reviewPlan{Mode: model.ReviewFull, Tier: model.TierT3, Why: fmt.Sprintf("small diff %d lines %d files", stat.Lines, stat.Files)}
	}
	return reviewPlan{Mode: model.ReviewFull, Tier: author, Why: fmt.Sprintf("author tier, diff %d lines %d files", stat.Lines, stat.Files)}
}

func forbiddenHit(path string, forbidden []string) bool {
	for _, f := range forbidden {
		f = strings.TrimSpace(f)
		if f != "" && (path == f || strings.HasPrefix(path, strings.TrimSuffix(f, "/")+"/")) {
			return true
		}
	}
	return false
}

// attemptDiff reads git numstat between the attempt's base and head.
// nil means the diff could not be read.
func attemptDiff(ctx context.Context, project model.Project, attempt model.Attempt) *diffStat {
	base, head := strings.TrimSpace(attempt.BaseCommit), strings.TrimSpace(attempt.HeadCommit)
	if base == "" || head == "" {
		return nil
	}
	for _, dir := range []string{project.RepoPath, attempt.Worktree} {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, err := proc.Git(cctx, nil, "-C", dir, "diff", "--numstat", "--no-renames", base, head).Output()
		cancel()
		if err != nil {
			continue
		}
		return parseNumstat(string(out))
	}
	return nil
}

type preparedAttemptDiff struct {
	base, head        string
	repo, worktree    string
	stat              *diffStat
	admissionPrepared bool
	admissionPrev     string
	admissionRepo     string
	observed          observedAdmissionRange
	admissionErr      error
}

type preparedAttemptDiffsKey struct{}

func withPreparedAttemptDiffs(ctx context.Context, diffs map[string]preparedAttemptDiff) context.Context {
	return context.WithValue(ctx, preparedAttemptDiffsKey{}, diffs)
}

func preparedAttemptDiffsFrom(ctx context.Context) map[string]preparedAttemptDiff {
	diffs, _ := ctx.Value(preparedAttemptDiffsKey{}).(map[string]preparedAttemptDiff)
	return diffs
}

type reviewCandidateCoord struct {
	repo             string
	parentID         string
	parentObjective  string
	base             string
	coordHead        string
	autoDepPass      bool
	parentAttemptID  string
	parentLatestHead string
}

type preparedReviewCandidate struct {
	coord     reviewCandidateCoord
	reviewed  string
	candidate string
}

type preparedReviewCandidatesKey struct{}

var (
	errReviewCandidateStale     = errors.New("loop: prepared review candidate coordinates changed")
	errPreparedAttemptDiffStale = errors.New("loop: prepared attempt diff coordinates changed")
)

func withPreparedReviewCandidates(ctx context.Context, candidates map[string]preparedReviewCandidate) context.Context {
	return context.WithValue(ctx, preparedReviewCandidatesKey{}, candidates)
}

func preparedReviewCandidatesFrom(ctx context.Context) map[string]preparedReviewCandidate {
	candidates, _ := ctx.Value(preparedReviewCandidatesKey{}).(map[string]preparedReviewCandidate)
	return candidates
}

func latestCardAttemptCoord(attempts []model.Attempt) (id, head string) {
	var best model.Attempt
	found := false
	for _, attempt := range attempts {
		if attempt.ID == "" {
			continue
		}
		if !found || attempt.Index > best.Index || (attempt.Index == best.Index && attempt.ID > best.ID) {
			best = attempt
			found = true
		}
	}
	if !found {
		return "", ""
	}
	return best.ID, strings.TrimSpace(best.HeadCommit)
}

func (st *step) reviewCandidateCoord(parent model.Card, attempt model.Attempt, autoDepPass bool) reviewCandidateCoord {
	obj := strings.TrimSpace(parent.Objective)
	if obj == "" {
		obj = st.snap.obj.ID
	}
	coord := reviewCandidateCoord{
		repo:            strings.TrimSpace(st.snap.project.RepoPath),
		parentID:        parent.ID,
		parentObjective: obj,
		base:            strings.TrimSpace(attempt.BaseCommit),
		autoDepPass:     autoDepPass,
	}
	coord.parentAttemptID, coord.parentLatestHead = latestCardAttemptCoord(st.snap.attempts[parent.ID])
	if autoDepPass {
		if bound := st.boundVerdictCoordinate(parent, attempt); bound.Status == harvest.VerdictBound {
			coord.coordHead = strings.TrimSpace(bound.Head)
		}
	}
	return coord
}

func reviewCandidateNeedsGit(coord reviewCandidateCoord) bool {
	return coord.repo != "" && coord.parentObjective != "" && coord.parentID != ""
}

func probeReviewCandidate(ctx context.Context, coord reviewCandidateCoord) preparedReviewCandidate {
	res := preparedReviewCandidate{coord: coord}
	if !reviewCandidateNeedsGit(coord) {
		return res
	}
	res.candidate = store.CandidateHead(ctx, coord.repo, coord.parentObjective, coord.parentID)
	if coord.base != "" {
		res.reviewed = resolveRepoCommitIn(ctx, coord.repo, coord.base)
	}
	if coord.autoDepPass && res.reviewed == "" && coord.coordHead != "" {
		res.reviewed = resolveRepoCommitIn(ctx, coord.repo, coord.coordHead)
	}
	return res
}

func reviewCandidateCoordsForSnap(ctx context.Context, db *store.Store, home string, s *snap, cfg Config, onlyAttempt string) (map[string]reviewCandidateCoord, error) {
	coords := make(map[string]reviewCandidateCoord)
	st := step{ctx: ctx, db: db, home: home, cfg: cfg, snap: s}
	for _, card := range s.cards {
		if card.StrictComparison() || terminalCard(card.Status) || card.Kind != model.KindReview {
			continue
		}
		singleShotChecked := false
		singleShotEnabled := false
		for _, attempt := range s.attempts[card.ID] {
			if onlyAttempt != "" && attempt.ID != onlyAttempt {
				continue
			}
			if attempt.StrictComparison() || attempt.Outcome == "" || attempt.HistoricalCompatibleHoldQuarantine() || s.disposed(attempt.ID) {
				continue
			}
			dec := Decide(card, attempt.Outcome, attempt.ErrorExcerpt, cfg.ReworkLimit, cfg.TransportRetries, st.budgetLeft(), historyBefore(s.attempts[card.ID], attempt))
			if dec.Action != ActionAbsorb {
				continue
			}
			if !singleShotChecked && db != nil {
				singleShotChecked = true
				shot, err := db.SingleShot(ctx, card.ID)
				if err != nil {
					return nil, err
				}
				singleShotEnabled = shot.Enabled()
			}
			if singleShotEnabled {
				continue
			}
			verdict, _, parsed := ReviewOf(readResult(attempt))
			if !parsed {
				continue
			}
			parent, foreign, standalone, missing, err := st.reviewParent(card, attempt)
			if err != nil {
				return nil, err
			}
			if missing != "" || standalone || parent.Kind != model.KindDev {
				continue
			}
			prefixReview := reviewNames(card, parent.ID)
			autoDepPass := !prefixReview && !foreign && verdict == "pass" && hasDep(card, parent.ID)
			if !prefixReview && !autoDepPass {
				continue
			}
			coord := st.reviewCandidateCoord(parent, attempt, autoDepPass)
			if reviewCandidateNeedsGit(coord) {
				coords[attempt.ID] = coord
			}
		}
	}
	return coords, nil
}

func prepareReviewCandidates(ctx context.Context, coords map[string]reviewCandidateCoord) map[string]preparedReviewCandidate {
	prepared := make(map[string]preparedReviewCandidate, len(coords))
	for attemptID, coord := range coords {
		if ctx.Err() != nil {
			break
		}
		prepared[attemptID] = probeReviewCandidate(ctx, coord)
	}
	return prepared
}

func preparedReviewCandidatesCover(coords map[string]reviewCandidateCoord, prepared map[string]preparedReviewCandidate) bool {
	for attemptID, coord := range coords {
		got, ok := prepared[attemptID]
		if !ok || got.coord != coord {
			return false
		}
	}
	return true
}

func preparedReviewCandidatesCurrent(ctx context.Context, prepared map[string]preparedReviewCandidate) bool {
	for _, candidate := range prepared {
		if !reviewCandidateNeedsGit(candidate.coord) {
			continue
		}
		if current := store.CandidateHead(ctx, candidate.coord.repo, candidate.coord.parentObjective, candidate.coord.parentID); current != candidate.candidate {
			return false
		}
	}
	return ctx.Err() == nil
}

func (st *step) reviewCandidateMatch(parent model.Card, attempt model.Attempt, autoDepPass bool) (reviewed, candidate string, ok bool) {
	coord := st.reviewCandidateCoord(parent, attempt, autoDepPass)
	if !reviewCandidateNeedsGit(coord) {
		return "", "", true
	}
	prepared, exists := st.reviewCandidates[attempt.ID]
	if !exists || prepared.coord != coord {
		return "", "", false
	}
	return prepared.reviewed, prepared.candidate, true
}

func effectiveReviewMode(s *snap, card model.Card) model.ReviewMode {
	mode := reviewModeFor(card, s.obj, s.project)
	st := step{snap: s}
	prior, hasPrior := st.priorReview(card.ID)
	if !hasPrior {
		return mode
	}
	return raiseReviewFloor(reviewPlan{Mode: mode}, prior).Mode
}

func reviewDiffAttempts(s *snap, cfg Config, onlyAttempt string) []model.Attempt {
	var attempts []model.Attempt
	st := step{snap: s, cfg: cfg}
	for _, card := range s.cards {
		if card.StrictComparison() || terminalCard(card.Status) || !mayNeedReviewDiff(s, card, onlyAttempt == "") {
			continue
		}
		for _, attempt := range s.attempts[card.ID] {
			if onlyAttempt != "" && attempt.ID != onlyAttempt {
				continue
			}
			if attempt.StrictComparison() || attempt.Outcome == "" || attempt.HistoricalCompatibleHoldQuarantine() || s.disposed(attempt.ID) {
				continue
			}
			dec := Decide(card, attempt.Outcome, attempt.ErrorExcerpt, cfg.ReworkLimit, cfg.TransportRetries, st.budgetLeft(), historyBefore(s.attempts[card.ID], attempt))
			if dec.Action != ActionReview {
				continue
			}
			attempts = append(attempts, attempt)
		}
	}
	return attempts
}

// A covering review can finish earlier in disposeAll, so fresh review
// evidence may be needed even when a review covers the card in this snapshot.
func mayNeedReviewDiff(s *snap, card model.Card, batch bool) bool {
	if effectiveReviewMode(s, card) == model.ReviewFull {
		return true
	}
	if batch {
		plan := reviewPlan{Mode: reviewModeFor(card, s.obj, s.project)}
		for _, review := range s.cards {
			if review.Kind == model.KindReview && !terminalCard(review.Status) && hasDep(review, card.ID) &&
				raiseReviewFloor(plan, review).Mode == model.ReviewFull {
				return true
			}
		}
	}
	return false
}

func reviewDiffsNeedGit(attempts []model.Attempt) bool {
	for _, attempt := range attempts {
		if strings.TrimSpace(attempt.BaseCommit) != "" && strings.TrimSpace(attempt.HeadCommit) != "" {
			return true
		}
	}
	return false
}

func preparedAttemptDiffsCover(project model.Project, attempts []model.Attempt, diffs map[string]preparedAttemptDiff) bool {
	for _, attempt := range attempts {
		base := strings.TrimSpace(attempt.BaseCommit)
		head := strings.TrimSpace(attempt.HeadCommit)
		if base == "" || head == "" {
			continue
		}
		prepared, ok := diffs[attempt.ID]
		if !ok || !prepared.matches(project, attempt) {
			return false
		}
	}
	return true
}

func prepareAttemptDiffs(ctx context.Context, s *snap, home string, cfg Config, onlyAttempt string) map[string]preparedAttemptDiff {
	return probeAttemptDiffs(ctx, s, home, reviewDiffAttempts(s, cfg, onlyAttempt))
}

func probeAttemptDiffs(ctx context.Context, s *snap, home string, attempts []model.Attempt) map[string]preparedAttemptDiff {
	diffs := make(map[string]preparedAttemptDiff, len(attempts))
	admissionEnabled := incrementalReviewAdmissionEnabled(home)
	for _, attempt := range attempts {
		card, _ := s.card(attempt.Card)
		base := strings.TrimSpace(attempt.BaseCommit)
		head := strings.TrimSpace(attempt.HeadCommit)
		if base == "" || head == "" {
			continue
		}
		entry := preparedAttemptDiff{
			base: base, head: head,
			repo: s.project.RepoPath, worktree: attempt.Worktree,
			stat: attemptDiff(ctx, s.project, attempt),
		}
		if admissionEnabled && card.ID != "" && attempt.Card == card.ID && card.Kind != model.KindRepair && card.Kind != model.KindRebase {
			entry.admissionPrepared = true
			entry.admissionPrev = base
			repo := admissionRepo(ctx, admissionDirs(s.project, attempt), base, head)
			if err := ctx.Err(); err != nil {
				entry.admissionErr = err
			} else if repo != "" {
				observed, err := observeAdmissionRange(ctx, repo, base, head, base)
				entry.admissionRepo = repo
				entry.observed = observed
				entry.admissionErr = err
			}
		}
		diffs[attempt.ID] = entry
	}
	return diffs
}

func (prepared preparedAttemptDiff) matches(project model.Project, attempt model.Attempt) bool {
	return prepared.base == strings.TrimSpace(attempt.BaseCommit) &&
		prepared.head == strings.TrimSpace(attempt.HeadCommit) &&
		prepared.repo == project.RepoPath && prepared.worktree == attempt.Worktree
}

func (st *step) reviewAttemptDiff(attempt model.Attempt) (*diffStat, error) {
	if strings.TrimSpace(attempt.BaseCommit) == "" || strings.TrimSpace(attempt.HeadCommit) == "" {
		return nil, nil
	}
	prepared, ok := st.diffs[attempt.ID]
	card, cardOK := st.snap.card(attempt.Card)
	if !ok || !cardOK || terminalCard(card.Status) || !prepared.matches(st.snap.project, attempt) {
		return nil, errPreparedAttemptDiffStale
	}
	return prepared.stat, nil
}

func parseNumstat(out string) *diffStat {
	stat := &diffStat{}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		stat.Files++
		stat.Paths = append(stat.Paths, parts[2])
		add, errA := strconv.Atoi(parts[0])
		del, errD := strconv.Atoi(parts[1])
		if errA != nil || errD != nil {
			// Binary file: count it as a large change of one file.
			stat.Lines += 100
			continue
		}
		stat.Lines += add + del
	}
	return stat
}

func reviewBody(plan reviewPlan, family string) string {
	var b strings.Builder
	switch plan.Mode {
	case model.ReviewCheck:
		b.WriteString("复核模式：check（完成度检查）。只对照卡的目标和交付物清单，检查是否都做到了；不评审代码质量。\n")
	default:
		fmt.Fprintf(&b, "复核模式：review，档位 %s（%s）。\n", plan.Tier, plan.Why)
	}
	if family != "" {
		fmt.Fprintf(&b, "作者模型族：%s。\n", family)
	}
	return b.String()
}

// ReviewHoldMarker starts the floor a rework review must keep.
const ReviewHoldMarker = model.ReviewHoldMarker

// AppendReviewHold records the tier and model pin a later launch must not lower.
func AppendReviewHold(body string, tier model.Tier, channel, modelName string) string {
	var b strings.Builder
	b.WriteString(strings.TrimRight(body, "\n"))
	b.WriteByte('\n')
	b.WriteString(ReviewHoldMarker)
	b.WriteByte('\n')
	wire, _ := model.TranslateLegacyTier(tier)
	fmt.Fprintf(&b, "tier=%s\n", wire)
	if channel != "" {
		fmt.Fprintf(&b, "channel=%s\n", channel)
	}
	if modelName != "" {
		fmt.Fprintf(&b, "model=%s\n", modelName)
	}
	return b.String()
}

// ReviewHold reads the floor written by AppendReviewHold.
// ok is false when the card has no floor.
func ReviewHold(card model.Card) (tier model.Tier, channel, modelName string, ok bool) {
	if card.Kind != "" && card.Kind != model.KindReview {
		return "", "", "", false
	}
	tier, channel, modelName, found, err := model.ParseReviewHold(card.Body)
	return tier, channel, modelName, found && err == nil
}

func raiseReviewFloor(plan reviewPlan, prior model.Card) reviewPlan {
	if plan.Mode == model.ReviewOff || plan.Mode == model.ReviewBatch {
		plan.Mode = model.ReviewFull
		if prior.Review == string(model.ReviewCheck) {
			plan.Mode = model.ReviewCheck
		}
		plan.Why = "rework keeps review"
	}
	if prior.Review == string(model.ReviewFull) && plan.Mode == model.ReviewCheck {
		plan.Mode = model.ReviewFull
		if plan.Why == "completion check" {
			plan.Why = "rework keeps review"
		}
	}
	if prior.Tier.Rank() > plan.Tier.Rank() {
		plan.Tier = prior.Tier
		plan.Why = "rework keeps " + string(prior.Tier) + "; " + plan.Why
	}
	return plan
}

func reviewHoldUnmetReason(tier model.Tier, channel, modelName string) string {
	return fmt.Sprintf("review hold unmet: tier %s channel %s model %s is not available without lowering the tier", tier, channel, modelName)
}

// ReviewFloorMet reports whether channel and model can take a review at floor.
// An empty channel and an empty model means there is no pin to miss.
func ReviewFloorMet(channels []model.Channel, rows []model.Positioning, channel, modelName string, floor model.Tier) bool {
	return ReviewRouteFloorMet(route.Request{Channels: channels, Positioning: rows}, channel, modelName, floor)
}

// ReviewRouteFloorMet checks a held reviewer against the same eligibility as selection.
func ReviewRouteFloorMet(req route.Request, channel, modelName string, floor model.Tier) bool {
	channels, rows := req.Channels, req.Positioning
	if strings.TrimSpace(channel) == "" && strings.TrimSpace(modelName) == "" {
		return true
	}
	if floor.Rank() == 0 {
		return false
	}
	for _, ch := range channels {
		if channel != "" && ch.ID != channel {
			continue
		}
		if ch.HealthBlocksRoute(modelName, req.HealthProbeEligible) {
			if channel != "" {
				return false
			}
			continue
		}
		names := ch.Models
		if modelName != "" {
			if !channelOffersModel(ch, modelName) {
				continue
			}
			names = []string{modelName}
		}
		for _, name := range names {
			if ch.HealthBlocksRoute(name, req.HealthProbeEligible) {
				continue
			}
			if modelMeetsFloor(rows, ch, name, floor) {
				return true
			}
		}
	}
	return false
}

func channelOffersModel(ch model.Channel, name string) bool {
	for _, item := range ch.Models {
		if item == name {
			return true
		}
	}
	return false
}

func modelMeetsFloor(rows []model.Positioning, ch model.Channel, name string, floor model.Tier) bool {
	saw := false
	for _, row := range rows {
		if row.Model == "" || row.Model != name {
			continue
		}
		saw = true
		if len(row.Kinds) != 0 && !slices.Contains(row.Kinds, model.KindReview) {
			continue
		}
		for _, tier := range row.Tiers {
			if tier.Rank() >= floor.Rank() {
				return true
			}
		}
	}
	if saw {
		return false
	}
	return ch.Tier.Rank() >= floor.Rank()
}

func upTier(t model.Tier) (model.Tier, bool) {
	switch t {
	case model.TierT3:
		return model.TierT2, true
	case model.TierT2:
		return model.TierT1, true
	default:
		return t, false
	}
}

// incrementalReviewAdmissionKey is the config.json switch for a targeted
// recheck after a fix. Only the exact string "on" enables it. A missing
// file, empty file, absent key, or any other value leaves review admission
// on today's path.
const incrementalReviewAdmissionKey = "incremental_review_admission"

const (
	reviewAdmissionCurrent     = ""
	reviewAdmissionIncremental = "incremental"
	reviewAdmissionFull        = "full"

	admissionReasonTask            = "different task"
	admissionReasonCoordinates     = "coordinates unreliable"
	admissionReasonFork            = "history fork"
	admissionReasonRebase          = "rebase"
	admissionReasonAncestry        = "ancestry unknown"
	admissionReasonInterface       = "public interface changed"
	admissionReasonScope           = "scope not limited"
	admissionReasonContract        = "acceptance contract changed"
	admissionReasonContractMissing = "acceptance contract unverified"
	admissionReasonDescription     = "acceptance description changed"
	admissionReasonStrong          = "strong review"
	admissionReasonEscalation      = "high risk escalation"
	admissionReasonBlocked         = "blocked is not pass"
	admissionReasonPrior           = "prior conclusion unverified"
	admissionReasonIncremental     = "targeted review"
)

// reviewAdmissionFacts is the evidence for one post-fix review. It carries
// coordinates and verdict labels only. Review prose is not an input.
type reviewAdmissionFacts struct {
	Enabled                bool
	SameTask               bool
	CoordinatesReliable    bool
	Ancestry               string
	LimitedScope           bool
	PublicInterfaceChanged bool
	ContractKnown          bool
	ContractUnchanged      bool
	DescriptionChanged     bool
	StrongReview           bool
	HighRiskEscalation     bool
	PriorVerified          bool
	PriorVerdict           string
	Previous               string
	Current                string
	Paths                  []string
}

// reviewAdmission is the loop decision. Note is empty unless the recheck is
// targeted, and it never contains an old verdict or an old opinion.
type reviewAdmission struct {
	Mode   string
	Reason string
	Note   string
}

func incrementalReviewAdmissionEnabled(home string) bool {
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
	raw, ok := top[incrementalReviewAdmissionKey]
	if !ok || len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	return value == "on"
}

// decideReviewAdmission allows a targeted recheck only when every condition
// holds. Anything else is a full review. A disabled switch returns the
// current admission and does not describe a new mode. The result is not a
// verdict: an old pass is not moved onto the new commit, and blocked is not
// turned into pass.
func decideReviewAdmission(f reviewAdmissionFacts) reviewAdmission {
	if !f.Enabled {
		return reviewAdmission{Mode: reviewAdmissionCurrent}
	}
	full := func(reason string) reviewAdmission {
		return reviewAdmission{Mode: reviewAdmissionFull, Reason: reason}
	}
	if !f.SameTask {
		return full(admissionReasonTask)
	}
	if !f.CoordinatesReliable {
		return full(admissionReasonCoordinates)
	}
	switch f.Ancestry {
	case "ancestor":
	case "fork":
		return full(admissionReasonFork)
	case "rebase":
		return full(admissionReasonRebase)
	default:
		return full(admissionReasonAncestry)
	}
	if f.PublicInterfaceChanged {
		return full(admissionReasonInterface)
	}
	if !f.LimitedScope {
		return full(admissionReasonScope)
	}
	if !f.ContractKnown {
		return full(admissionReasonContractMissing)
	}
	if !f.ContractUnchanged {
		return full(admissionReasonContract)
	}
	if f.DescriptionChanged {
		return full(admissionReasonDescription)
	}
	if f.StrongReview {
		return full(admissionReasonStrong)
	}
	if f.HighRiskEscalation || f.PriorVerdict == verdictEscalate {
		return full(admissionReasonEscalation)
	}
	if f.PriorVerdict == verdictBlocked {
		return full(admissionReasonBlocked)
	}
	switch f.PriorVerdict {
	case "pass", "rework", "missing":
		if !f.PriorVerified {
			return full(admissionReasonPrior)
		}
	default:
		return full(admissionReasonPrior)
	}
	note := formatIncrementalAdmission(f.Previous, f.Current, f.Paths)
	if note == "" {
		return full(admissionReasonScope)
	}
	return reviewAdmission{Mode: reviewAdmissionIncremental, Reason: admissionReasonIncremental, Note: note}
}

func formatIncrementalAdmission(previous, current string, paths []string) string {
	if !harvest.IsCommitID(previous) || !harvest.IsCommitID(current) || previous == current || len(paths) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<!-- cardex-review-admission -->\n")
	b.WriteString("复核范围：定向\n")
	fmt.Fprintf(&b, "增量范围 %s %s\n", previous, current)
	b.WriteString("自上一候选变更的路径：\n")
	for _, p := range paths {
		if !safeAdmissionPath(p) {
			return ""
		}
		fmt.Fprintf(&b, "- %s\n", p)
	}
	b.WriteString("复核结论要求不变：blocked 不能写成 pass。本次结论只绑定当前候选，不要把旧 pass 移到新的提交，也不要把旧审核意见正文写进本次判断。\n")
	b.WriteString("<!-- /cardex-review-admission -->\n")
	return b.String()
}

func safeAdmissionPath(p string) bool {
	return p != "" && p != "." && p != ".." && !strings.ContainsAny(p, "\r\n") && !strings.Contains(p, "<!--") && !strings.HasPrefix(p, "/") && !strings.Contains(p, `\`)
}

func strongReviewTriggered(plan reviewPlan) bool {
	if plan.Mode != model.ReviewFull {
		return false
	}
	why := plan.Why
	if rest, ok := strings.CutPrefix(why, "rework keeps "); ok {
		if _, after, found := strings.Cut(rest, "; "); found {
			why = after
		}
	}
	return strings.HasPrefix(why, "risky path ") || strings.HasPrefix(why, "large diff ") || why == "diff unavailable"
}

// postFixReviewAdmission decides whether the review about to open can be a
// targeted recheck of the fix. The switch off, and any mode other than
// review, return a zero decision so the caller keeps today's card and event.
func (st *step) postFixReviewAdmission(card model.Card, attempt model.Attempt, plan reviewPlan) (reviewAdmission, error) {
	if err := st.ctx.Err(); err != nil {
		return reviewAdmission{}, err
	}
	if !incrementalReviewAdmissionEnabled(st.home) || plan.Mode != model.ReviewFull {
		return reviewAdmission{}, nil
	}
	facts, err := st.reviewAdmissionFacts(card, attempt, plan)
	if err != nil {
		return reviewAdmission{}, err
	}
	return decideReviewAdmission(facts), nil
}

func (st *step) reviewAdmissionFacts(card model.Card, attempt model.Attempt, plan reviewPlan) (reviewAdmissionFacts, error) {
	facts := reviewAdmissionFacts{
		Enabled:      true,
		SameTask:     card.ID != "" && attempt.Card == card.ID && card.Kind != model.KindRepair && card.Kind != model.KindRebase,
		StrongReview: strongReviewTriggered(plan),
	}
	if !facts.SameTask {
		return facts, nil
	}
	prior, verdict, coord, ok := st.reviewedPredecessor(card, attempt)
	facts.PriorVerdict = verdict
	facts.Previous = strings.TrimSpace(attempt.BaseCommit)
	facts.Current = strings.TrimSpace(attempt.HeadCommit)
	if ok {
		facts.Previous = prior.HeadCommit
		facts.PriorVerified = coord.Status == harvest.VerdictBound && coord.Head == prior.HeadCommit && harvest.IsCommitID(coord.Base) && harvest.IsCommitID(coord.Head)
	}
	known, unchanged := st.acceptanceContract(card, prior)
	facts.ContractKnown = known
	facts.ContractUnchanged = unchanged
	changed, err := st.acceptanceDescriptionChanged(card)
	if err != nil {
		return facts, err
	}
	facts.DescriptionChanged = changed
	if !harvest.IsCommitID(facts.Previous) || !harvest.IsCommitID(facts.Current) {
		return facts, nil
	}
	prepared, ok := st.diffs[attempt.ID]
	if !ok || !prepared.admissionPrepared || terminalCard(card.Status) ||
		!prepared.matches(st.snap.project, attempt) || prepared.admissionPrev != facts.Previous {
		return facts, errPreparedAttemptDiffStale
	}
	if prepared.admissionErr != nil {
		return facts, prepared.admissionErr
	}
	if prepared.admissionRepo == "" {
		return facts, nil
	}
	observed := prepared.observed
	facts.CoordinatesReliable = observed.reliable
	facts.Ancestry = observed.ancestry
	facts.LimitedScope = observed.limited
	facts.Paths = observed.paths
	facts.PublicInterfaceChanged = observed.iface
	for _, p := range observed.paths {
		if riskyPath.MatchString(p) || forbiddenHit(p, st.snap.project.ForbiddenPaths) {
			facts.HighRiskEscalation = true
			break
		}
	}
	return facts, nil
}

func (st *step) reviewedPredecessor(card model.Card, current model.Attempt) (model.Attempt, string, harvest.VerdictCoordinate, bool) {
	var found model.Attempt
	var verdict string
	var coord harvest.VerdictCoordinate
	ok := false
	base := strings.TrimSpace(current.BaseCommit)
	for _, earlier := range st.snap.attempts[card.ID] {
		if earlier.ID == "" || earlier.ID == current.ID || earlier.Outcome == "" || !harvest.IsCommitID(earlier.HeadCommit) {
			continue
		}
		if earlier.Branch != "" && current.Branch != "" && earlier.Branch != current.Branch {
			continue
		}
		if earlier.Index > current.Index || (earlier.Index == current.Index && earlier.ID >= current.ID) {
			continue
		}
		if earlier.HeadCommit != base {
			continue
		}
		v, c, bound := st.boundVerdict(card.ID, earlier.HeadCommit)
		if !bound {
			continue
		}
		if !ok || earlier.Index > found.Index || (earlier.Index == found.Index && earlier.ID > found.ID) {
			found = earlier
			verdict = v
			coord = c
			ok = true
		}
	}
	return found, verdict, coord, ok
}

func (st *step) boundVerdict(cardID, head string) (string, harvest.VerdictCoordinate, bool) {
	var verdict string
	var coord harvest.VerdictCoordinate
	found := false
	for _, e := range st.snap.events {
		if e.Entity != "card:"+cardID || e.Type != "review_verdict" {
			continue
		}
		var payload struct {
			Verdict    string                    `json:"verdict"`
			Opinion    string                    `json:"opinion"`
			Coordinate harvest.VerdictCoordinate `json:"verdict_coordinate"`
		}
		if json.Unmarshal(e.Data, &payload) != nil {
			continue
		}
		payload.Opinion = ""
		if payload.Coordinate.Status != harvest.VerdictBound || payload.Coordinate.Head != head {
			continue
		}
		if !harvest.IsCommitID(payload.Coordinate.Base) || !harvest.IsCommitID(payload.Coordinate.Head) {
			continue
		}
		verdict = payload.Verdict
		coord = payload.Coordinate
		found = true
	}
	return verdict, coord, found
}

func (st *step) acceptanceContract(card model.Card, previous model.Attempt) (known, unchanged bool) {
	if previous.ID == "" {
		return false, false
	}
	pack, err := harvest.LoadShortEvidence(st.home, previous)
	if err != nil || pack.Card != card.ID || pack.Head != previous.HeadCommit || pack.Base != previous.BaseCommit {
		return false, false
	}
	cmds := make([]string, len(pack.Checks))
	for i, check := range pack.Checks {
		cmds[i] = check.Command
	}
	return true, model.AcceptanceContractDigest(cmds) == model.AcceptanceContractDigest(card.Acceptance)
}

func (st *step) acceptanceDescriptionChanged(card model.Card) (bool, error) {
	if err := st.ctx.Err(); err != nil {
		return false, err
	}
	want := model.AcceptanceTaskVersion(card)
	var digests []string
	for _, e := range st.snap.events {
		if e.Entity != "card:"+card.ID || e.Type != model.AcceptanceSpecEvent {
			continue
		}
		rec, ok := model.ParseAcceptanceSpecRecord(e.Data)
		if !ok || rec.SubjectCard != card.ID || rec.TaskVersion != want {
			return true, nil
		}
		digests = append(digests, rec.SpecDigest)
	}
	if len(digests) == 0 {
		return false, nil
	}
	for _, digest := range digests[1:] {
		if digest != digests[0] {
			return true, nil
		}
	}
	return false, nil
}

func admissionDirs(project model.Project, attempt model.Attempt) []string {
	var dirs []string
	for _, dir := range []string{attempt.Worktree, project.RepoPath} {
		dir = strings.TrimSpace(dir)
		if dir == "" || slices.Contains(dirs, dir) {
			continue
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

func admissionRepo(ctx context.Context, dirs []string, previous, current string) string {
	if !harvest.IsCommitID(previous) || !harvest.IsCommitID(current) {
		return ""
	}
	for _, dir := range dirs {
		if reviewCommitExists(ctx, dir, previous) && reviewCommitExists(ctx, dir, current) {
			return dir
		}
		if ctx.Err() != nil {
			return ""
		}
	}
	return ""
}

type observedAdmissionRange struct {
	reliable bool
	ancestry string
	limited  bool
	paths    []string
	iface    bool
}

func observeAdmissionRange(ctx context.Context, repo, previous, current, recordedBase string) (observedAdmissionRange, error) {
	var out observedAdmissionRange
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if !harvest.IsCommitID(previous) || !harvest.IsCommitID(current) || previous == current {
		out.ancestry = "unknown"
		return out, nil
	}
	if !reviewCommitExists(ctx, repo, previous) || !reviewCommitExists(ctx, repo, current) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		out.ancestry = "unknown"
		return out, nil
	}
	ancestry, err := classifyReviewAncestry(ctx, repo, previous, current, recordedBase)
	if err != nil {
		return out, err
	}
	out.reliable = true
	out.ancestry = ancestry
	numstat, err := reviewGitOutput(ctx, repo, "diff", "--numstat", "--no-renames", previous, current)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, nil
	}
	stat := parseNumstat(string(numstat))
	out.paths = append([]string(nil), stat.Paths...)
	out.limited = stat.Files > 0 && stat.Files <= smallDiffFiles && stat.Lines > 0 && stat.Lines <= smallDiffLines
	for _, p := range out.paths {
		if !safeAdmissionPath(p) {
			out.limited = false
		}
		if publicAPIPath(p) {
			out.iface = true
		}
	}
	diff, err := reviewGitOutput(ctx, repo, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", previous, current)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		out.iface = true
		return out, nil
	}
	if len(diff) > 1<<20 {
		out.iface = true
		out.limited = false
		return out, nil
	}
	if diffChangesPublicInterface(string(diff)) {
		out.iface = true
	}
	return out, nil
}

func classifyReviewAncestry(ctx context.Context, repo, previous, current, recordedBase string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	parents, err := reviewParentCount(ctx, repo, current)
	if err != nil {
		return "", err
	}
	if parents != 1 {
		return "unknown", nil
	}
	prevAnc, err := reviewIsAncestor(ctx, repo, previous, current)
	if err != nil {
		return "", err
	}
	baseKnown := harvest.IsCommitID(recordedBase)
	baseExists := false
	baseAnc := false
	if baseKnown {
		baseExists = reviewCommitExists(ctx, repo, recordedBase)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if baseExists {
			baseAnc, err = reviewIsAncestor(ctx, repo, recordedBase, current)
			if err != nil {
				return "", err
			}
		}
	}
	if prevAnc && recordedBase == previous {
		return "ancestor", nil
	}
	if !prevAnc && (!baseKnown || !baseExists || !baseAnc) {
		return "rebase", nil
	}
	if !prevAnc {
		return "fork", nil
	}
	return "unknown", nil
}

func reviewParentCount(ctx context.Context, repo, sha string) (int, error) {
	out, err := reviewGitOutput(ctx, repo, "rev-list", "--parents", "-n", "1", sha)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, nil
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, nil
	}
	return len(fields) - 1, nil
}

func reviewIsAncestor(ctx context.Context, repo, old, next string) (bool, error) {
	if !harvest.IsCommitID(old) || !harvest.IsCommitID(next) {
		return false, nil
	}
	_, err := reviewGitOutput(ctx, repo, "merge-base", "--is-ancestor", old, next)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return err == nil, nil
}

func reviewCommitExists(ctx context.Context, repo, sha string) bool {
	if !harvest.IsCommitID(sha) {
		return false
	}
	_, err := reviewGitOutput(ctx, repo, "cat-file", "-e", sha+"^{commit}")
	return err == nil && ctx.Err() == nil
}

func reviewGitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := proc.Git(cctx, nil, append([]string{"-C", dir}, args...)...).Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, err
}

var exportedAPIChange = regexp.MustCompile(`(?m)^[+-](?:func(?:\s+\([^)\n]*\))?\s+[A-Z]|type\s+[A-Z]|var\s+[A-Z]|const\s+[A-Z])`)

func diffChangesPublicInterface(diff string) bool {
	file := ""
	for _, line := range strings.Split(diff, "\n") {
		if rest, ok := strings.CutPrefix(line, "diff --git "); ok {
			file = gitDiffBPath(rest)
			if publicAPIPath(file) {
				return true
			}
			continue
		}
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		if exportedAPIChange.MatchString(line) {
			return true
		}
	}
	return false
}

func gitDiffBPath(rest string) string {
	i := strings.LastIndex(rest, " b/")
	if i < 0 {
		return ""
	}
	return rest[i+len(" b/"):]
}

func publicAPIPath(p string) bool {
	if p == "" || strings.HasSuffix(p, "_test.go") {
		return false
	}
	base := strings.ToLower(path.Base(p))
	switch base {
	case "api.go", "openapi.yaml", "openapi.yml", "openapi.json":
		return true
	}
	lower := strings.ToLower(p)
	return strings.HasSuffix(lower, ".proto") || strings.Contains(lower, "/api/") || strings.HasPrefix(lower, "api/")
}
