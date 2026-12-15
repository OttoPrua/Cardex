package model

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
)

const (
	// FailureLocatorVersion is the coordinate document version.
	FailureLocatorVersion = 1
	// FailureLocatorMaxItems is the most locations one failure may carry.
	FailureLocatorMaxItems = 3
	// FailureLocatorMaxBytes is the hard cap for those locations together.
	// The design target is about 1–2 KiB, so a larger document is dropped
	// down to a shorter prefix rather than truncated mid-field.
	FailureLocatorMaxBytes = 2 << 10
)

const failureLocatorMaxLine = 1_000_000

// FailurePhase is where the failing command ran.
type FailurePhase string

const (
	// FailurePhaseAcceptance is a candidate checkout tested on its own.
	FailurePhaseAcceptance FailurePhase = "acceptance"
	// FailurePhaseIntegration is a merge result. It must not be read as the
	// candidate failing by itself.
	FailurePhaseIntegration FailurePhase = "integration"
)

// FailureKind is the checked class of failure. Free-form log labels are not a kind.
type FailureKind string

const (
	FailureKindGoTest    FailureKind = "go_test"
	FailureKindGoPackage FailureKind = "go_package"
)

// FailureConfidence says what was confirmed in the frozen tree.
// A location that cannot be confirmed is omitted, not given a lower guess.
type FailureConfidence string

const (
	FailureConfidenceLocation FailureConfidence = "validated_location"
	FailureConfidenceTest     FailureConfidence = "validated_test"
	FailureConfidencePackage  FailureConfidence = "validated_package"
)

// FailureBaseline is the comparison with the same command at the base.
type FailureBaseline string

const (
	FailureBaselineUnknown FailureBaseline = "unknown"
	FailureBaselineNew     FailureBaseline = "new"
	FailureBaselineStill   FailureBaseline = "still"
)

// FailureLocator is one verified failure coordinate.
// It has no stdout, stderr, assertion text, shell command, or author note.
// Repair prompts do not render it yet; callers that stay on the old summary
// are unchanged.
type FailureLocator struct {
	Version         int               `json:"version"`
	Phase           FailurePhase      `json:"phase"`
	Kind            FailureKind       `json:"kind"`
	SourceCard      string            `json:"source_card"`
	AttemptID       string            `json:"attempt_id"`
	CandidateHead   string            `json:"candidate_head"`
	IntegrationBase string            `json:"integration_base,omitempty"`
	TestedHead      string            `json:"tested_head"`
	CheckIndex      int               `json:"check_index"`
	Package         string            `json:"package,omitempty"`
	Test            string            `json:"test,omitempty"`
	Path            string            `json:"path,omitempty"`
	Line            int               `json:"line,omitempty"`
	Baseline        FailureBaseline   `json:"baseline"`
	Confidence      FailureConfidence `json:"confidence"`
}

// FailureLocateBound is the trusted identity a coordinate must match.
// Heads and the acceptance length come from the host record, not from the log.
type FailureLocateBound struct {
	Phase           FailurePhase
	SourceCard      string
	AttemptID       string
	CandidateHead   string
	IntegrationBase string
	TestedHead      string
	AcceptanceLen   int
}

// CandidateAlone reports an acceptance failure of the candidate tree itself.
// An integration coordinate keeps its own tested head and integration base.
func (l FailureLocator) CandidateAlone() bool {
	return l.Phase == FailurePhaseAcceptance && l.IntegrationBase == "" &&
		l.CandidateHead != "" && l.CandidateHead == l.TestedHead
}

// Valid reports whether this coordinate is well formed and bound to that record.
func (l FailureLocator) Valid(bound FailureLocateBound) bool {
	if !bound.Valid() || !l.wellFormed() {
		return false
	}
	if l.Phase != bound.Phase || l.SourceCard != bound.SourceCard || l.AttemptID != bound.AttemptID {
		return false
	}
	if l.CandidateHead != bound.CandidateHead || l.IntegrationBase != bound.IntegrationBase || l.TestedHead != bound.TestedHead {
		return false
	}
	return bound.AllowsIndex(l.CheckIndex)
}

// Valid reports whether the bound itself can own a coordinate.
func (b FailureLocateBound) Valid() bool {
	if b.AcceptanceLen < 0 || !validFailureID(b.SourceCard) || !validFailureID(b.AttemptID) {
		return false
	}
	if !ValidFailureCommit(b.CandidateHead) || !ValidFailureCommit(b.TestedHead) {
		return false
	}
	switch b.Phase {
	case FailurePhaseAcceptance:
		return b.IntegrationBase == "" && b.CandidateHead == b.TestedHead
	case FailurePhaseIntegration:
		return ValidFailureCommit(b.IntegrationBase)
	default:
		return false
	}
}

// AllowsIndex reports whether i is inside the original acceptance list.
func (b FailureLocateBound) AllowsIndex(i int) bool {
	return i >= 0 && i < b.AcceptanceLen
}

// BindFailureLocators keeps only coordinates that match the bound, at most
// three, and drops a tail until the JSON fits in FailureLocatorMaxBytes.
// Nothing valid means the caller must keep the existing failure summary.
func BindFailureLocators(items []FailureLocator, bound FailureLocateBound) []FailureLocator {
	if !bound.Valid() {
		return nil
	}
	kept := make([]FailureLocator, 0, FailureLocatorMaxItems)
	for _, item := range items {
		if len(kept) == FailureLocatorMaxItems {
			break
		}
		if item.Valid(bound) {
			kept = append(kept, item)
		}
	}
	for len(kept) > 0 {
		raw, err := json.Marshal(kept)
		if err == nil && len(raw) <= FailureLocatorMaxBytes {
			return kept
		}
		kept = kept[:len(kept)-1]
	}
	return nil
}

// MarshalFailureLocators is the only byte sequence a later prompt may attach.
// It is nil when the batch is empty, too large, or not well formed.
// It never contains a log line because the struct has nowhere to put one.
func MarshalFailureLocators(items []FailureLocator) []byte {
	if len(items) == 0 || len(items) > FailureLocatorMaxItems {
		return nil
	}
	for _, item := range items {
		if !item.wellFormed() {
			return nil
		}
	}
	raw, err := json.Marshal(items)
	if err != nil || len(raw) > FailureLocatorMaxBytes {
		return nil
	}
	return raw
}

// ProjectFailureLocators reads a coordinate document back.
// Extra fields, a mismatched head, or an unsafe path fail closed so the
// caller falls back to the existing summary instead of echoing the bytes.
func ProjectFailureLocators(raw []byte, bound FailureLocateBound) ([]FailureLocator, bool) {
	if len(raw) == 0 || len(raw) > FailureLocatorMaxBytes || !bound.Valid() {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var items []FailureLocator
	if err := dec.Decode(&items); err != nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	if len(items) == 0 || len(items) > FailureLocatorMaxItems {
		return nil, false
	}
	for _, item := range items {
		if !item.Valid(bound) {
			return nil, false
		}
	}
	again, err := json.Marshal(items)
	if err != nil || len(again) > FailureLocatorMaxBytes {
		return nil, false
	}
	return items, true
}

func (l FailureLocator) wellFormed() bool {
	if l.Version != FailureLocatorVersion || !validFailureID(l.SourceCard) || !validFailureID(l.AttemptID) {
		return false
	}
	if !ValidFailureCommit(l.CandidateHead) || !ValidFailureCommit(l.TestedHead) {
		return false
	}
	switch l.Phase {
	case FailurePhaseAcceptance:
		if l.IntegrationBase != "" || l.CandidateHead != l.TestedHead {
			return false
		}
	case FailurePhaseIntegration:
		if !ValidFailureCommit(l.IntegrationBase) {
			return false
		}
	default:
		return false
	}
	if !ValidFailurePackage(l.Package) {
		return false
	}
	switch l.Baseline {
	case FailureBaselineUnknown, FailureBaselineNew, FailureBaselineStill:
	default:
		return false
	}
	switch l.Kind {
	case FailureKindGoTest:
		if !ValidFailureTest(l.Test) || !ValidFailurePath(l.Path) {
			return false
		}
		switch l.Confidence {
		case FailureConfidenceLocation:
			return l.Line > 0 && l.Line <= failureLocatorMaxLine
		case FailureConfidenceTest:
			return l.Line == 0
		default:
			return false
		}
	case FailureKindGoPackage:
		return l.Test == "" && l.Path == "" && l.Line == 0 && l.Confidence == FailureConfidencePackage
	default:
		return false
	}
}

// ValidFailureCommit accepts a full lowercase SHA-1 or SHA-256 only.
func ValidFailureCommit(id string) bool {
	if len(id) != 40 && len(id) != 64 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// ValidFailurePath accepts a repository-relative slash path.
// Absolute paths, traversal, backslashes, and control characters are rejected.
func ValidFailurePath(path string) bool {
	if path == "" || len(path) > 160 || strings.HasPrefix(path, "/") || strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
		return false
	}
	if strings.Contains(path, `\`) || strings.Contains(path, ":") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || part != cleanSegment(part) {
			return false
		}
	}
	return path == filepath.ToSlash(filepath.Clean(path))
}

// ValidFailurePackage accepts "." or a "./" repository-relative package directory.
func ValidFailurePackage(pkg string) bool {
	if pkg == "." {
		return true
	}
	if !strings.HasPrefix(pkg, "./") || strings.Contains(pkg, `\`) {
		return false
	}
	return ValidFailurePath(strings.TrimPrefix(pkg, "./"))
}

// ValidFailureTest accepts one Go test, benchmark, fuzz, or example function.
// Subtest suffixes and free text are not part of the name.
func ValidFailureTest(name string) bool {
	if len(name) < 5 || len(name) > 80 {
		return false
	}
	var prefix string
	switch {
	case strings.HasPrefix(name, "Test"):
		prefix = "Test"
	case strings.HasPrefix(name, "Benchmark"):
		prefix = "Benchmark"
	case strings.HasPrefix(name, "Fuzz"):
		prefix = "Fuzz"
	case strings.HasPrefix(name, "Example"):
		prefix = "Example"
	default:
		return false
	}
	rest := strings.TrimPrefix(name, prefix)
	if prefix == "Example" && rest == "" {
		return true
	}
	if rest == "" {
		return false
	}
	r0 := rune(rest[0])
	if (r0 < 'A' || r0 > 'Z') && (r0 < '0' || r0 > '9') && r0 != '_' {
		return false
	}
	for _, r := range rest {
		if !failureIdent(r) {
			return false
		}
	}
	return true
}

func validFailureID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !failureIdent(r) && r != '-' {
			return false
		}
	}
	return true
}

func cleanSegment(part string) string {
	for _, r := range part {
		if !failureIdent(r) && r != '.' && r != '+' && r != '-' {
			return ""
		}
	}
	return part
}

func failureIdent(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}
