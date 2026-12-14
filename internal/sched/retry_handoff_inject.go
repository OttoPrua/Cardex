package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	retryHandoffAppliedEvent = "retry_handoff_applied"
	retryHandoffSkippedEvent = "retry_handoff_skipped"

	retryInjectReview   = "review_excluded"
	retryInjectStrict   = "strict_comparison"
	retryInjectAPI      = "api_evidence_path"
	retryInjectResume   = "resume_capability_unknown"
	retryInjectStage    = "stage_handoff_present"
	retryInjectCanceled = "card_canceled"
	retryInjectArchived = "card_archived"
	retryInjectContract = "acceptance_contract"
	retryInjectConflict = "check_conflict"
	retryInjectSafety   = "safety_limit"
)

// retryHandoffForPrompt attaches one verified summary to an explicit cold-start
// redispatch. A missing or empty whitelist returns no bytes and writes nothing,
// which leaves the prompt on the path it already had.
func (r *Runner) retryHandoffForPrompt(ctx context.Context, db *store.Store, card model.Card, attempt model.Attempt, stage *prompt.StageContext, stageFallback bool) (json.RawMessage, error) {
	cfg := loop.LoadConfig(r.Home).RetryHandoff
	if len(cfg.Directions) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetRunner, targetChannel, ok := configuredRunner(ctx, db, attempt.Route.Channel)
	if !ok {
		return nil, nil
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil {
		return nil, retryReadErr(ctx, err)
	}
	source, found := latestRetrySource(attempts, card.ID, attempt.ID)
	if !found {
		return nil, nil
	}
	sourceRunner, sourceChannel, ok := configuredRunner(ctx, db, source.Route.Channel)
	if !ok || !cfg.Allows(sourceRunner, targetRunner) {
		return nil, nil
	}

	fresh := card
	if loaded, err := db.GetCard(ctx, card.ID); err != nil {
		return nil, retryReadErr(ctx, err)
	} else {
		fresh = loaded
	}
	note := func(reason string) (json.RawMessage, error) {
		if err := r.noteRetryHandoff(ctx, db, attempt.ID, retryHandoffSkippedEvent, map[string]string{"reason": reason}); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if reason, closed := retryCardClosed(fresh); closed {
		return note(reason)
	}
	if card.Kind == model.KindReview || fresh.Kind == model.KindReview || (stage != nil && stage.Review) {
		return note(retryInjectReview)
	}
	if !retryKind(card.Kind) || !retryKind(fresh.Kind) || fresh.Kind != card.Kind {
		return note(RetryReasonKindNotRetry)
	}
	if !retrySameCommands(fresh.Acceptance, card.Acceptance) {
		return note(retryInjectContract)
	}
	if card.StrictComparison() || attempt.StrictComparison() {
		return note(retryInjectStrict)
	}
	if reason, special := retrySpecialPath(targetChannel, attempt); special {
		return note(reason)
	}
	if reason, special := retrySpecialPath(sourceChannel, source); special {
		return note(reason)
	}
	if retryStageHeld(stage, stageFallback) {
		return note(retryInjectStage)
	}
	applied, skipped, err := retryHandoffState(ctx, db, attempt.ID)
	if err != nil {
		return nil, retryReadErr(ctx, err)
	}
	if skipped {
		return nil, nil
	}
	if !applied && retryPromptExists(r.Home, attempt) && !retryResumeSupported(targetRunner) {
		return note(retryInjectResume)
	}

	raw, reason, err := r.loadRetryHandoff(ctx, db, card, source, attempt)
	if err != nil {
		return nil, err
	}
	if reason == "" && (len(raw) == 0 || !json.Valid(raw)) {
		reason = RetryReasonEvidenceMissing
	}
	if applied {
		if reason != "" {
			return nil, nil
		}
		return raw, nil
	}
	if reason != "" {
		return note(reason)
	}
	payload := map[string]any{
		"source_attempt": source.ID,
		"target_attempt": attempt.ID,
		"bytes":          len(raw),
		"version":        RetryHandoffVersion,
	}
	if err := r.noteRetryHandoff(ctx, db, attempt.ID, retryHandoffAppliedEvent, payload); err != nil {
		return nil, err
	}
	appliedNow, _, err := retryHandoffState(ctx, db, attempt.ID)
	if err != nil {
		return nil, retryReadErr(ctx, err)
	}
	if !appliedNow {
		return nil, nil
	}
	return raw, nil
}

func retrySameCommands(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (r *Runner) loadRetryHandoff(ctx context.Context, db *store.Store, card model.Card, source, dest model.Attempt) (json.RawMessage, string, error) {
	sourceCard, sourceObjective := source.Card, card.Objective
	if objective, id, parsed := retryInjectBranch(source.Branch); parsed && (id != card.ID || objective != card.Objective) {
		sourceCard, sourceObjective = id, objective
	}
	disposition := ""
	var err error
	if sourceCard == card.ID && sourceObjective == card.Objective {
		disposition, err = retryInjectDisposition(ctx, db, source)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			return nil, RetryReasonEvidenceMissing, nil
		}
	}
	in := RetryHandoffInput{
		Target: retryInjectTarget(card, source, dest),
		Source: RetrySource{
			Attempt:     source.ID,
			Card:        sourceCard,
			Objective:   sourceObjective,
			Outcome:     source.Outcome,
			Base:        source.BaseCommit,
			Head:        source.HeadCommit,
			Disposition: disposition,
		},
	}
	if _, decision := BuildRetryHandoff(in); decision.Reason != RetryReasonEvidenceMissing || !retryInjectSameTarget(in) {
		return nil, decision.Reason, nil
	}
	dir, dirOK := retryInjectEvidenceDir(r.Home, source)
	if !dirOK {
		return nil, RetryReasonEvidenceMissing, nil
	}
	shortEvidence, err := readRetryBounded(dir, harvest.ShortEvidenceName, retryShortEvidenceMax)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, RetryReasonEvidenceMissing, nil
	}
	stageEvidence, err := readRetryBounded(dir, harvest.StageEvidenceName, retryStageEvidenceMax)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, RetryReasonEvidenceMissing, nil
	}
	locators, err := retryInjectLocators(ctx, db, source.ID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, RetryReasonEvidenceMissing, nil
	}
	in.ShortEvidence = shortEvidence
	in.StageEvidence = stageEvidence
	in.Locators = locators
	in.PathClaims = retryInjectClaims(card)
	fitted, decision := BuildRetryHandoff(in)
	if !decision.Eligible || decision.Handoff == nil {
		reason := decision.Reason
		if reason == "" {
			reason = RetryReasonEvidenceMissing
		}
		return nil, reason, nil
	}
	raw, err := json.Marshal(fitted)
	if err != nil || retryHandoffUnsafe(raw) || decision.Bytes != len(raw) || fitted.Version != RetryHandoffVersion {
		return nil, retryInjectSafety, nil
	}
	if reason := retryContractReason(fitted); reason != "" {
		return nil, reason, nil
	}
	return raw, "", nil
}

func (r *Runner) noteRetryHandoff(ctx context.Context, db *store.Store, attemptID, kind string, payload any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	applied, skipped, err := retryHandoffState(ctx, db, attemptID)
	if err != nil {
		return retryReadErr(ctx, err)
	}
	if applied || skipped {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attemptID, Type: kind, Data: body}); err != nil {
		return retryReadErr(ctx, err)
	}
	return nil
}

func retryReadErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func retryHandoffState(ctx context.Context, db *store.Store, attemptID string) (applied bool, skipped bool, err error) {
	events, err := db.ListEvents(ctx, "attempt:"+attemptID)
	if err != nil {
		return false, false, err
	}
	for _, event := range events {
		switch event.Type {
		case retryHandoffAppliedEvent:
			applied = true
		case retryHandoffSkippedEvent:
			skipped = true
		}
	}
	return applied, skipped, nil
}

func configuredRunner(ctx context.Context, db *store.Store, channelID string) (string, model.Channel, bool) {
	if strings.TrimSpace(channelID) == "" {
		return "", model.Channel{}, false
	}
	channel, err := db.GetChannel(ctx, channelID)
	if err != nil {
		return "", model.Channel{}, false
	}
	name := strings.TrimSpace(string(channel.Runner))
	if !retryRunnerToken(name) {
		return "", channel, false
	}
	return name, channel, true
}

func retryRunnerToken(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func latestRetrySource(attempts []model.Attempt, cardID, targetID string) (model.Attempt, bool) {
	var best model.Attempt
	found := false
	for _, attempt := range attempts {
		if attempt.Card != cardID || attempt.ID == targetID {
			continue
		}
		if !found || retrySourceLater(attempt, best) {
			best = attempt
			found = true
		}
	}
	return best, found
}

func retrySourceLater(a, b model.Attempt) bool {
	if a.Index != b.Index {
		return a.Index > b.Index
	}
	if !a.EndedAt.Equal(b.EndedAt) {
		return a.EndedAt.After(b.EndedAt)
	}
	return a.ID > b.ID
}

func retryCardClosed(card model.Card) (string, bool) {
	if card.Status == model.CardCanceled {
		return retryInjectCanceled, true
	}
	path := strings.TrimSpace(filepath.ToSlash(card.Legacy.SourcePath))
	if strings.HasPrefix(path, "archive/") {
		return retryInjectArchived, true
	}
	return "", false
}

func retrySpecialPath(channel model.Channel, attempt model.Attempt) (string, bool) {
	if attempt.StrictComparison() {
		return retryInjectStrict, true
	}
	if runner.IsCompatibleBinding(channel.EngineProfile) {
		return retryInjectAPI, true
	}
	if attempt.RouteReason.Dispatch != nil && attempt.RouteReason.Dispatch.CompatibleBindingID != "" {
		return retryInjectAPI, true
	}
	return "", false
}

func retryStageHeld(stage *prompt.StageContext, fallback bool) bool {
	return stage != nil && !fallback && len(bytes.TrimSpace(stage.Data)) > 0 && json.Valid(stage.Data)
}

func retryResumeSupported(runnerName string) bool {
	impl, ok := runner.Lookup(runnerName)
	if !ok {
		return false
	}
	caps := runner.DescribeRunnerCapabilities(impl, runner.LaunchModeNormal, runner.VerifiedRunnerCapabilityVersion)
	return caps.RetryHandoff == runner.CapabilitySupported
}

func retryPromptExists(home string, attempt model.Attempt) bool {
	dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	info, err := os.Lstat(filepath.Join(dir, "prompt.txt"))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func retryInjectTarget(card model.Card, source, dest model.Attempt) RetryTarget {
	target := RetryTarget{
		Card:       card.ID,
		Objective:  card.Objective,
		Kind:       card.Kind,
		Acceptance: append([]string(nil), card.Acceptance...),
		Base:       source.BaseCommit,
		Candidate:  dest.BaseCommit,
	}
	if harvest.IsCommitID(card.Base) && card.Base != source.BaseCommit && card.Base != source.HeadCommit {
		target.Base = card.Base
		target.Candidate = card.Base
	}
	return target
}

func retryInjectSameTarget(in RetryHandoffInput) bool {
	if in.Source.Card != in.Target.Card || in.Source.Objective != in.Target.Objective || in.Source.Disposition != "" {
		return false
	}
	if !retryID(in.Target.Card) || !retryID(in.Target.Objective) || !retryID(in.Source.Attempt) || !retryID(in.Source.Card) {
		return false
	}
	if !retryKind(in.Target.Kind) {
		return false
	}
	if !harvest.IsCommitID(in.Target.Base) || !harvest.IsCommitID(in.Target.Candidate) {
		return false
	}
	return in.Source.Base == in.Target.Base && in.Source.Head == in.Target.Candidate
}

func retryInjectDisposition(ctx context.Context, db *store.Store, attempt model.Attempt) (string, error) {
	if attempt.Outcome == "" || attempt.EndedAt.IsZero() {
		return RetryDispositionIncomplete, nil
	}
	events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
	if err != nil {
		return "", err
	}
	for _, event := range events {
		switch event.Type {
		case model.EventCompatibleAttemptHeld, model.EventCompatibleRefusedNoWire, model.EventLegacyClaudeBuildHeld:
			return RetryDispositionHeld, nil
		}
	}
	return "", nil
}

func retryInjectLocators(ctx context.Context, db *store.Store, attemptID string) (json.RawMessage, error) {
	events, err := db.ListEvents(ctx, "attempt:"+attemptID)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	for _, event := range events {
		if event.Type != "failure_locator" {
			continue
		}
		var rec struct {
			Locators json.RawMessage `json:"locators"`
		}
		if json.Unmarshal(event.Data, &rec) != nil || len(bytes.TrimSpace(rec.Locators)) == 0 || string(bytes.TrimSpace(rec.Locators)) == "null" {
			continue
		}
		raw = append(json.RawMessage(nil), rec.Locators...)
	}
	return raw, nil
}

func retryInjectClaims(card model.Card) map[string]struct{} {
	if len(card.Claims) == 0 {
		return nil
	}
	claims := make(map[string]struct{}, len(card.Claims))
	for _, claim := range card.Claims {
		if claim.Path != "" {
			claims[claim.Path] = struct{}{}
		}
	}
	return claims
}

func retryInjectBranch(branch string) (objective, cardID string, ok bool) {
	parts := strings.Split(branch, "/")
	if len(parts) != 4 || parts[0] != "cardex" || parts[2] != "c" {
		return "", "", false
	}
	if !retryID(parts[1]) || !retryID(parts[3]) {
		return "", "", false
	}
	return parts[1], parts[3], true
}

func retryInjectEvidenceDir(home string, attempt model.Attempt) (string, bool) {
	if !retryID(attempt.ID) {
		return "", false
	}
	dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	if filepath.Base(dir) != attempt.ID {
		return "", false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	return abs, true
}

func readRetryBounded(dir, name string, limit int) ([]byte, error) {
	if name == "" || name != filepath.Base(name) {
		return nil, nil
	}
	path := filepath.Join(dir, name)
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	if info.Size() > int64(limit) {
		return make([]byte, limit+1), nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, int64(limit)+1))
}

func retryContractReason(h RetryHandoff) string {
	for _, item := range h.Unverified {
		if item == retryInjectContract {
			return retryInjectContract
		}
	}
	for _, item := range h.Unverified {
		if item == retryInjectConflict {
			return retryInjectConflict
		}
	}
	return ""
}

func retryHandoffUnsafe(raw []byte) bool {
	if len(raw) == 0 || len(raw) > RetryHandoffMaxBytes || !json.Valid(raw) {
		return true
	}
	return bytes.Contains(raw, []byte("<!--")) || bytes.Contains(raw, []byte("-->")) || bytes.Contains(raw, []byte("\x00"))
}
