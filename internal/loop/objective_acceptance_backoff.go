package loop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

const (
	objectiveAcceptanceBackoffEvent = "objective_acceptance_backoff"
	acceptanceFailureTest           = "test_failed"
)

// acceptanceBackoffKey is one deterministic acceptance failure.
// A new integration commit, acceptance contract, scratch root, or scope digest
// is a new key and is verified on the next tick.
type acceptanceBackoffKey struct {
	oid      string
	contract string
	env      string
	scope    string
}

func (k acceptanceBackoffKey) episode(streak string) string {
	sum := sha256.Sum256([]byte(k.oid + "\n" + k.contract + "\n" + k.env + "\n" + k.scope + "\n" + streak))
	return hex.EncodeToString(sum[:])
}

func (k acceptanceBackoffKey) matches(rec acceptanceBackoffRecord) bool {
	if rec.ScopeDigest != "" && k.scope != "" && rec.ScopeDigest != k.scope {
		return false
	}
	return rec.IntegrationOID == k.oid && rec.ContractDigest == k.contract && rec.EnvDigest == k.env
}

// acceptanceBackoffRecord is the persisted objective acceptance backoff.
// Cleared drops every earlier failure for this objective. An unparsable or
// incomplete record is ignored, so an old event with no candidate does not
// keep a new integration SHA from running.
type acceptanceBackoffRecord struct {
	IntegrationOID string `json:"integration_oid,omitempty"`
	ContractDigest string `json:"contract_digest,omitempty"`
	EnvDigest      string `json:"env_digest,omitempty"`
	ScopeDigest    string `json:"scope_digest,omitempty"`
	FailureClass   string `json:"failure_class,omitempty"`
	FailureCount   int    `json:"failure_count,omitempty"`
	RetryAfter     string `json:"retry_after,omitempty"`
	// Streak identifies one uninterrupted run of the same failure.
	// A success clears it, so the next failure can notify again.
	Streak  string `json:"streak,omitempty"`
	Cleared bool   `json:"cleared,omitempty"`
}

func (rec acceptanceBackoffRecord) usable() bool {
	if rec.Cleared {
		return true
	}
	if rec.IntegrationOID == "" || rec.ContractDigest == "" || rec.EnvDigest == "" || rec.RetryAfter == "" {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, rec.RetryAfter)
	return err == nil
}

// acceptanceBackoffWait grows the configured base. The first failure waits
// one base, the second waits three, and later failures wait six. The count
// lives on this event, not on transport retry_backoff.
func acceptanceBackoffWait(base time.Duration, count int) time.Duration {
	switch {
	case count <= 1:
		return base
	case count == 2:
		return 3 * base
	default:
		return 6 * base
	}
}

func acceptanceContractDigest(a model.Acceptance) string {
	body := struct {
		Commands  []string `json:"commands"`
		Checklist []string `json:"checklist"`
	}{
		Commands:  append([]string{}, a.Commands...),
		Checklist: append([]string{}, a.Checklist...),
	}
	if body.Commands == nil {
		body.Commands = []string{}
	}
	if body.Checklist == nil {
		body.Checklist = []string{}
	}
	raw, _ := json.Marshal(body)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func acceptanceEnvDigest(scratch string) string {
	sum := sha256.Sum256([]byte("scratch:" + scratch))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func objectiveAcceptanceNoticeID(objectiveID string) string {
	return "objective-acceptance-" + objectiveID
}

// finishOrdinaryAcceptance runs the non-comparison completion check.
// Comparison candidates return before this. With backoff unset, a failure
// still returns without a status change, and a pass still waits for the owner.
func (st *step) finishOrdinaryAcceptance(obj model.Objective) error {
	if st.objectiveAcceptanceHeld(obj) {
		return nil
	}
	scratch := st.acceptanceScratch()
	ok, err := st.runObjectiveAcceptance(st.snap.project.RepoPath, obj.IntegrationBranch, obj.Acceptance.Commands, scratch)
	if err != nil {
		return err
	}
	if !ok {
		return st.noteObjectiveAcceptanceFailure(obj)
	}
	if err := st.clearObjectiveAcceptanceBackoff(); err != nil {
		return err
	}
	return st.openDoneCandidate(obj)
}

func (st *step) openDoneCandidate(obj model.Objective) error {
	st.snap.obj.Status = model.ObjectiveDoneCandidate
	if err := st.saveObjective(); err != nil {
		return err
	}
	text := "objective is a done candidate; approve to merge the integration branch locally"
	if obj.Mode == model.ModeAuto {
		text += st.doneReport()
	}
	_, err := st.openQuestion(model.QuestionDone, obj.ID, "objective", text, true)
	return err
}

func (st *step) runObjectiveAcceptance(repo, branch string, commands []string, scratch string) (bool, error) {
	if fn, ok := st.ctx.Value(objectiveAcceptanceKey{}).(objectiveAcceptanceFunc); ok && fn != nil {
		return fn(st.ctx, repo, branch, commands, scratch)
	}
	return acceptancePasses(st.ctx, repo, branch, commands, scratch)
}

// objectiveAcceptanceHeldWithKey is true only inside a configured window for the
// same objective, fixed integration SHA, acceptance contract, scratch root, and scope.
func (st *step) objectiveAcceptanceHeldWithKey(obj model.Objective, key acceptanceBackoffKey) bool {
	if st.cfg.ObjectiveAcceptanceBackoff <= 0 || len(obj.Acceptance.Commands) == 0 || key.oid == "" {
		return false
	}
	prev, found := st.latestAcceptanceBackoff()
	if !found || prev.Cleared || !key.matches(prev) {
		return false
	}
	until, err := time.Parse(time.RFC3339Nano, prev.RetryAfter)
	if err != nil {
		return false
	}
	return until.After(st.now)
}

func (st *step) noteObjectiveAcceptanceFailureWithKey(obj model.Objective, key acceptanceBackoffKey, endedAt time.Time) error {
	if st.cfg.ObjectiveAcceptanceBackoff <= 0 || key.oid == "" {
		return nil
	}
	count := 1
	streak := ""
	if prev, found := st.latestAcceptanceBackoff(); found && !prev.Cleared && key.matches(prev) && prev.FailureCount > 0 {
		count = prev.FailureCount + 1
		streak = prev.Streak
	}
	ts := st.nextAcceptanceEventTime()
	if streak == "" {
		streak = ts.Format(time.RFC3339Nano)
	}
	// Count the delay from the end of the failed check, not from the step start.
	if endedAt.IsZero() {
		endedAt = clockFrom(st.ctx).UTC()
	}
	until := endedAt.UTC().Add(acceptanceBackoffWait(st.cfg.ObjectiveAcceptanceBackoff, count))
	rec := acceptanceBackoffRecord{
		IntegrationOID: key.oid,
		ContractDigest: key.contract,
		EnvDigest:      key.env,
		ScopeDigest:    key.scope,
		FailureClass:   acceptanceFailureTest,
		FailureCount:   count,
		RetryAfter:     until.Format(time.RFC3339Nano),
		Streak:         streak,
	}
	if err := st.eventAt("objective:"+st.snap.obj.ID, objectiveAcceptanceBackoffEvent, rec, ts); err != nil {
		return err
	}
	if count != 1 {
		return nil
	}
	text := fmt.Sprintf("objective acceptance failed for %s; next retry at %s", key.oid, rec.RetryAfter)
	return st.noticeEpisode(objectiveAcceptanceNoticeID(st.snap.obj.ID), objectiveAcceptanceBackoffEvent, text, key.episode(streak))
}

func (st *step) objectiveAcceptanceHeld(obj model.Objective) bool {
	key, ok := st.currentAcceptanceBackoffKey(obj)
	if !ok {
		return false
	}
	return st.objectiveAcceptanceHeldWithKey(obj, key)
}

func (st *step) noteObjectiveAcceptanceFailure(obj model.Objective) error {
	key, ok := st.currentAcceptanceBackoffKey(obj)
	if !ok {
		return nil
	}
	return st.noteObjectiveAcceptanceFailureWithKey(obj, key, clockFrom(st.ctx).UTC())
}

func (st *step) clearObjectiveAcceptanceBackoff() error {
	if st.cfg.ObjectiveAcceptanceBackoff <= 0 {
		return nil
	}
	prev, found := st.latestAcceptanceBackoff()
	if !found || prev.Cleared {
		return nil
	}
	return st.eventAt("objective:"+st.snap.obj.ID, objectiveAcceptanceBackoffEvent, acceptanceBackoffRecord{Cleared: true}, st.nextAcceptanceEventTime())
}

// nextAcceptanceEventTime keeps backoff records ordered when two writes share
// one clock. The retry instant itself stays on st.now.
func (st *step) nextAcceptanceEventTime() time.Time {
	ts := st.now.UTC()
	if ts.IsZero() {
		ts = time.Unix(0, 0).UTC()
	}
	entity := "objective:" + st.snap.obj.ID
	for _, event := range st.snap.events {
		if event.Entity == entity && event.Type == objectiveAcceptanceBackoffEvent && !event.TS.Before(ts) {
			ts = event.TS.Add(time.Nanosecond)
		}
	}
	return ts
}

func (st *step) acceptanceScratch() string {
	return roots.Load(st.home).EffectiveScratch(st.snap.project.ScratchDir)
}

func (st *step) currentAcceptanceBackoffKey(obj model.Objective) (acceptanceBackoffKey, bool) {
	oid, ok := st.integrationOID(obj.IntegrationBranch)
	if !ok {
		return acceptanceBackoffKey{}, false
	}
	return acceptanceBackoffKey{
		oid:      oid,
		contract: acceptanceContractDigest(obj.Acceptance),
		env:      acceptanceEnvDigest(st.acceptanceScratch()),
	}, true
}

func (st *step) integrationOID(branch string) (string, bool) {
	repo := strings.TrimSpace(st.snap.project.RepoPath)
	branch = strings.TrimSpace(branch)
	if repo == "" || branch == "" {
		return "", false
	}
	out, err := acceptGit(st.ctx, repo, "rev-parse", "--verify", "--quiet", branch)
	if err != nil {
		return "", false
	}
	oid := strings.TrimSpace(out)
	if oid == "" {
		return "", false
	}
	return oid, true
}

func (st *step) latestAcceptanceBackoff() (acceptanceBackoffRecord, bool) {
	entity := "objective:" + st.snap.obj.ID
	var found acceptanceBackoffRecord
	var foundTS time.Time
	ok := false
	for _, event := range st.snap.events {
		if event.Entity != entity || event.Type != objectiveAcceptanceBackoffEvent {
			continue
		}
		var rec acceptanceBackoffRecord
		if json.Unmarshal(event.Data, &rec) != nil || !rec.usable() {
			continue
		}
		if ok && event.TS.Before(foundTS) {
			continue
		}
		found = rec
		foundTS = event.TS
		ok = true
	}
	return found, ok
}
