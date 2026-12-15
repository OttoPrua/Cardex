package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	// These match the caps inside sched.BuildRetryHandoff. A larger file is
	// reported over the cap without reading the rest of it.
	retryPreviewShortLimit = 16 << 10
	retryPreviewStageLimit = 256 << 10
	retryLocatorEvent      = "failure_locator"
)

// isRetryHandoffPreview reports the read-only card show switch. An explicit
// false stays on the ordinary card show path.
func isRetryHandoffPreview(args []string) bool {
	if len(args) < 3 || args[0] != "card" || args[1] != "show" {
		return false
	}
	args = args[2:]
	for _, arg := range args {
		if arg == "--" {
			break
		}
		_, value, explicit := strings.Cut(arg, "=")
		if flagToken(arg) != "retry-handoff-preview" {
			continue
		}
		if !explicit {
			return true
		}
		enabled, err := strconv.ParseBool(value)
		return err != nil || enabled
	}
	return false
}

func showRetryHandoffPreview(home, id string, stdout, stderr io.Writer) int {
	dir, err := homePath(home)
	if err == nil {
		err = homeguard.Check(dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var decision sched.HandoffDecision
	var loadErr error
	err = store.Inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
		decision, loadErr = loadRetryHandoffPreview(context.Background(), db, dir, id)
	})
	if err == nil {
		err = loadErr
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeJSON(stdout, decision)
}

// loadRetryHandoffPreview builds one re-dispatch decision for cardID.
// It calls sched.BuildRetryHandoff and does not write the database, a task,
// or a prompt. Evidence files are opened only after the host records name
// this card and a commit that still matches. Another card's prompt and
// evidence stay unread, and an unconfirmed candidate cannot carry a pass.
func loadRetryHandoffPreview(ctx context.Context, db *store.Store, home, cardID string) (sched.HandoffDecision, error) {
	card, err := db.GetCard(ctx, cardID)
	if err != nil {
		return sched.HandoffDecision{}, err
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil {
		return sched.HandoffDecision{}, err
	}
	attempt, ok := latestRetryAttempt(attempts, card.ID)
	if !ok {
		_, decision := sched.BuildRetryHandoff(sched.RetryHandoffInput{Target: retryPreviewCard(card)})
		return decision, nil
	}
	sourceCard, sourceObjective := attempt.Card, card.Objective
	if objective, id, parsed := retryBranchCard(attempt.Branch); parsed && (id != card.ID || objective != card.Objective) {
		// The branch names a different card. Do not open its task files.
		sourceCard, sourceObjective = id, objective
	}
	disposition := ""
	if sourceCard == card.ID && sourceObjective == card.Objective {
		disposition, err = retryPreviewDisposition(ctx, db, attempt)
		if err != nil {
			return sched.HandoffDecision{}, err
		}
	}
	in := sched.RetryHandoffInput{
		Target: retryPreviewTarget(card, attempt),
		Source: sched.RetrySource{
			Attempt:     attempt.ID,
			Card:        sourceCard,
			Objective:   sourceObjective,
			Outcome:     attempt.Outcome,
			Base:        attempt.BaseCommit,
			Head:        attempt.HeadCommit,
			Disposition: disposition,
		},
	}
	_, decision := sched.BuildRetryHandoff(in)
	if decision.Reason != sched.RetryReasonEvidenceMissing || !retryPreviewSameTarget(in) {
		return decision, nil
	}
	dir, dirOK := retryEvidenceDir(home, attempt)
	if !dirOK {
		return decision, nil
	}
	shortEvidence, err := readBoundedFile(dir, harvest.ShortEvidenceName, retryPreviewShortLimit)
	if err != nil {
		return sched.HandoffDecision{}, err
	}
	stageEvidence, err := readBoundedFile(dir, harvest.StageEvidenceName, retryPreviewStageLimit)
	if err != nil {
		return sched.HandoffDecision{}, err
	}
	locators, err := retryLocatorPayload(ctx, db, attempt.ID)
	if err != nil {
		return sched.HandoffDecision{}, err
	}
	in.ShortEvidence = shortEvidence
	in.StageEvidence = stageEvidence
	in.Locators = locators
	in.PathClaims = retryPathClaims(card)
	_, decision = sched.BuildRetryHandoff(in)
	return decision, nil
}

func retryPreviewCard(card model.Card) sched.RetryTarget {
	return sched.RetryTarget{
		Card:       card.ID,
		Objective:  card.Objective,
		Kind:       card.Kind,
		Acceptance: append([]string(nil), card.Acceptance...),
	}
}

func retryPreviewTarget(card model.Card, attempt model.Attempt) sched.RetryTarget {
	target := retryPreviewCard(card)
	target.Base = attempt.BaseCommit
	target.Candidate = attempt.HeadCommit
	// A card start that is neither end of the attempt is a different commit.
	// Reporting the attempt head would be a historical pass for a candidate
	// the card no longer names.
	if harvest.IsCommitID(card.Base) && card.Base != attempt.BaseCommit && card.Base != attempt.HeadCommit {
		target.Base = card.Base
		target.Candidate = card.Base
	}
	return target
}

func retryPreviewSameTarget(in sched.RetryHandoffInput) bool {
	if in.Source.Card != in.Target.Card || in.Source.Objective != in.Target.Objective || in.Source.Disposition != "" {
		return false
	}
	if !previewRetryID(in.Target.Card) || !previewRetryID(in.Target.Objective) || !previewRetryID(in.Source.Attempt) || !previewRetryID(in.Source.Card) {
		return false
	}
	if in.Target.Kind != model.KindDev && in.Target.Kind != model.KindRepair {
		return false
	}
	if !harvest.IsCommitID(in.Target.Base) || !harvest.IsCommitID(in.Target.Candidate) {
		return false
	}
	return in.Source.Base == in.Target.Base && in.Source.Head == in.Target.Candidate
}

func latestRetryAttempt(attempts []model.Attempt, cardID string) (model.Attempt, bool) {
	var best model.Attempt
	found := false
	for _, attempt := range attempts {
		if attempt.Card != cardID {
			continue
		}
		if !found || retryAttemptLater(attempt, best) {
			best = attempt
			found = true
		}
	}
	return best, found
}

func retryAttemptLater(a, b model.Attempt) bool {
	if a.Index != b.Index {
		return a.Index > b.Index
	}
	if !a.EndedAt.Equal(b.EndedAt) {
		return a.EndedAt.After(b.EndedAt)
	}
	return a.ID > b.ID
}

func retryPreviewDisposition(ctx context.Context, db *store.Store, attempt model.Attempt) (string, error) {
	if attempt.Outcome == "" || attempt.EndedAt.IsZero() {
		return sched.RetryDispositionIncomplete, nil
	}
	events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
	if err != nil {
		return "", err
	}
	for _, event := range events {
		switch event.Type {
		case model.EventCompatibleAttemptHeld, model.EventCompatibleRefusedNoWire, model.EventLegacyClaudeBuildHeld:
			return sched.RetryDispositionHeld, nil
		}
	}
	return "", nil
}

func retryLocatorPayload(ctx context.Context, db *store.Store, attemptID string) (json.RawMessage, error) {
	events, err := db.ListEvents(ctx, "attempt:"+attemptID)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	for _, event := range events {
		if event.Type != retryLocatorEvent {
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

func retryPathClaims(card model.Card) map[string]struct{} {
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

func retryBranchCard(branch string) (objective, cardID string, ok bool) {
	parts := strings.Split(branch, "/")
	if len(parts) != 4 || parts[0] != "cardex" || parts[2] != "c" {
		return "", "", false
	}
	if !previewRetryID(parts[1]) || !previewRetryID(parts[3]) {
		return "", "", false
	}
	return parts[1], parts[3], true
}

func previewRetryID(id string) bool {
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

func retryEvidenceDir(home string, attempt model.Attempt) (string, bool) {
	if !previewRetryID(attempt.ID) {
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

// readBoundedFile reads one regular file inside dir. Symlinks are not
// followed, so a link cannot pull in another card's task text.
func readBoundedFile(dir, name string, limit int) ([]byte, error) {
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
