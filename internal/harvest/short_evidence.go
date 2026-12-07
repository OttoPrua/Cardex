package harvest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
)

const (
	ShortEvidenceName    = "short-evidence.v1.json"
	ShortEvidenceVersion = 1
	// A short pack stays small enough to sit beside the stage handoff without
	// replacing it. Anything larger is left unwritten so a reader sees unknown.
	shortEvidenceLimit = 16 << 10
	VerdictBound       = "bound"
	VerdictUnknown     = "unknown"
)

// ShortEvidencePack is the review-facing projection of one frozen harvest.
// It binds the candidate by exact base and head SHAs. Unverified items stay
// in their own list. Transcripts, prompt text, result prose, acceptance
// output, and worktree paths are never stored.
type ShortEvidencePack struct {
	Version    int               `json:"version"`
	Attempt    string            `json:"attempt"`
	Card       string            `json:"card"`
	Kind       model.CardKind    `json:"kind"`
	Base       string            `json:"base"`
	Head       string            `json:"head"`
	Checks     []ShortCheck      `json:"checks"`
	Paths      []string          `json:"paths"`
	Unverified []UnverifiedItem  `json:"unverified"`
	Verdict    VerdictCoordinate `json:"verdict"`
}

// ShortCheck is an acceptance command and its exit code, without stdout.
type ShortCheck struct {
	Command string `json:"command"`
	Exit    int    `json:"exit"`
}

// UnverifiedItem names one fact the pack does not prove.
type UnverifiedItem struct {
	Item   string `json:"item"`
	Reason string `json:"reason"`
}

// VerdictCoordinate locates a verdict on an exact base/head pair.
// Status is unknown when that binding is missing or damaged. Points are
// file coordinates only; finding prose is not a coordinate.
type VerdictCoordinate struct {
	Status string         `json:"status"`
	Base   string         `json:"base,omitempty"`
	Head   string         `json:"head,omitempty"`
	Points []VerdictPoint `json:"points,omitempty"`
}

// VerdictPoint is one review finding's location, without its sentence.
type VerdictPoint struct {
	Priority string `json:"priority"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
}

// UnknownVerdict is the only coordinate a missing or damaged pack may produce.
func UnknownVerdict() VerdictCoordinate {
	return VerdictCoordinate{Status: VerdictUnknown}
}

// UnknownShortEvidenceJSON is a versioned pack with no candidate and no conclusion.
func UnknownShortEvidenceJSON() json.RawMessage {
	return json.RawMessage(`{"version":1,"unverified":[{"item":"short_evidence","reason":"unbound"}],"verdict":{"status":"unknown"}}`)
}

// ShortEvidenceForHandoff reuses a pack that is bound to the stage candidate.
// Any other state is the unknown document, which carries no earlier conclusion.
func ShortEvidenceForHandoff(home string, attempt model.Attempt, base, head string) json.RawMessage {
	pack, err := LoadShortEvidence(home, attempt)
	if err != nil || pack.Base != base || pack.Head != head || !pack.boundTo(base, head) {
		return UnknownShortEvidenceJSON()
	}
	body, err := json.Marshal(pack)
	if err != nil {
		return UnknownShortEvidenceJSON()
	}
	return body
}

// ProjectShortEvidence accepts only a pack bound to wantBase and wantHead.
// Extra fields, prose, and a mismatched SHA fail closed so callers can emit
// unknown without echoing the rejected bytes.
func ProjectShortEvidence(raw []byte, wantBase, wantHead string) (ShortEvidencePack, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var pack ShortEvidencePack
	if err := dec.Decode(&pack); err != nil {
		return ShortEvidencePack{}, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ShortEvidencePack{}, false
	}
	if !pack.boundTo(wantBase, wantHead) {
		return ShortEvidencePack{}, false
	}
	return pack, true
}

func (p ShortEvidencePack) boundTo(wantBase, wantHead string) bool {
	if p.Version != ShortEvidenceVersion || p.Attempt == "" || p.Card == "" || !stageEvidenceKind(p.Kind) {
		return false
	}
	if !IsCommitID(p.Base) || !IsCommitID(p.Head) || p.Base != wantBase || p.Head != wantHead {
		return false
	}
	if !IsCommitID(wantBase) || !IsCommitID(wantHead) {
		return false
	}
	if p.Checks == nil || p.Paths == nil || p.Unverified == nil {
		return false
	}
	for _, check := range p.Checks {
		if !shortCommand(check.Command) {
			return false
		}
	}
	for _, path := range p.Paths {
		if !shortPath(path) {
			return false
		}
	}
	for _, item := range p.Unverified {
		if !shortToken(item.Item) || !shortToken(item.Reason) {
			return false
		}
	}
	if p.Verdict.Status != VerdictBound || p.Verdict.Base != p.Base || p.Verdict.Head != p.Head {
		return false
	}
	for _, point := range p.Verdict.Points {
		switch point.Priority {
		case "P0", "P1", "P2":
		default:
			return false
		}
		if point.Line <= 0 || !shortPath(point.Path) {
			return false
		}
	}
	return true
}

func shortToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func shortCommand(s string) bool {
	return s != "" && len(s) <= 1024 && !strings.ContainsAny(s, "\r\n\x00")
}

func shortPath(s string) bool {
	return s != "" && len(s) <= 512 && !strings.ContainsAny(s, "\r\n\x00")
}

func saveShortEvidence(ctx context.Context, in Input, dir, frozenCandidate string, outcome model.Outcome, runs []commandRun, sum Summary) error {
	if in.Card.UsesStrictReviewObjects(in.Attempt) {
		ctx = proc.WithExactGitObjects(ctx)
	}
	switch outcome {
	case model.OutcomePassed, model.OutcomeTestsFailed:
	default:
		return nil
	}
	if frozenCandidate == "" || stageCandidate(ctx, in, dir) != frozenCandidate || !IsCommitID(in.Attempt.BaseCommit) {
		return nil
	}
	paths, err := FrozenStagePaths(ctx, dir, in.Attempt.BaseCommit, frozenCandidate)
	if err != nil {
		return nil
	}
	pack := ShortEvidencePack{
		Version: ShortEvidenceVersion, Attempt: in.Attempt.ID, Card: in.Card.ID, Kind: in.Card.Kind,
		Base: in.Attempt.BaseCommit, Head: frozenCandidate,
		Checks: []ShortCheck{}, Paths: paths, Unverified: []UnverifiedItem{},
		Verdict: VerdictCoordinate{Status: VerdictBound, Base: in.Attempt.BaseCommit, Head: frozenCandidate},
	}
	if pack.Paths == nil {
		pack.Paths = []string{}
	}
	for _, path := range pack.Paths {
		if !shortPath(path) {
			return nil
		}
	}
	for _, run := range runs {
		if !shortCommand(run.Command) {
			return nil
		}
		pack.Checks = append(pack.Checks, ShortCheck{Command: run.Command, Exit: run.Exit})
	}
	// These rows are the absence list. They are not conclusions and they do
	// not quote the author session, the result body, or command output.
	pack.Unverified = append(pack.Unverified, UnverifiedItem{Item: "author_session", Reason: "not_copied"})
	if len(runs) == 0 {
		pack.Unverified = append(pack.Unverified, UnverifiedItem{Item: "acceptance", Reason: "not_run"})
	} else {
		pack.Unverified = append(pack.Unverified, UnverifiedItem{Item: "acceptance_output", Reason: "exit_only"})
	}
	pack.Unverified = append(pack.Unverified, UnverifiedItem{Item: "result_body", Reason: "not_copied"})
	if sum.Review != nil {
		for i, group := range [][]ReviewIssue{sum.Review.P0, sum.Review.P1, sum.Review.P2} {
			for _, issue := range group {
				if issue.File == "" || issue.Line <= 0 || !shortPath(issue.File) {
					pack.Unverified = append(pack.Unverified, UnverifiedItem{Item: "review_finding", Reason: "no_coordinate"})
					continue
				}
				pack.Verdict.Points = append(pack.Verdict.Points, VerdictPoint{
					Priority: fmt.Sprintf("P%d", i), Path: issue.File, Line: issue.Line,
				})
			}
		}
	}
	if !pack.boundTo(pack.Base, pack.Head) {
		return nil
	}
	body, err := json.Marshal(pack)
	if err != nil || len(body) > shortEvidenceLimit {
		return nil
	}
	outDir := roots.AttemptDir(in.Home, in.Attempt.ID, in.Attempt.PromptPath)
	return WriteStageJSON(outDir, ShortEvidenceName, append(body, '\n'))
}

// LoadShortEvidence returns the pack only when it is bound to this attempt's
// recorded base and head. A missing, damaged, or mismatched file is an error;
// callers must use UnknownVerdict instead of any previous conclusion.
func LoadShortEvidence(home string, attempt model.Attempt) (ShortEvidencePack, error) {
	if !safeAttemptID(attempt.ID) {
		return ShortEvidencePack{}, fmt.Errorf("invalid short evidence attempt")
	}
	filePath := filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), ShortEvidenceName)
	st, err := os.Lstat(filePath)
	if err != nil {
		return ShortEvidencePack{}, err
	}
	if !st.Mode().IsRegular() || st.Size() > shortEvidenceLimit+1 {
		return ShortEvidencePack{}, fmt.Errorf("invalid short evidence file")
	}
	file, err := os.Open(filePath)
	if err != nil {
		return ShortEvidencePack{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, shortEvidenceLimit+2))
	if err != nil {
		return ShortEvidencePack{}, err
	}
	if len(data) > shortEvidenceLimit+1 {
		return ShortEvidencePack{}, fmt.Errorf("short evidence is too large")
	}
	wantHead := attempt.HeadCommit
	if wantHead == "" {
		wantHead = attempt.BaseCommit
	}
	pack, ok := ProjectShortEvidence(data, attempt.BaseCommit, wantHead)
	if !ok || pack.Attempt != attempt.ID || pack.Card != attempt.Card {
		return ShortEvidencePack{}, errors.New("short evidence is not bound to this attempt")
	}
	return pack, nil
}
