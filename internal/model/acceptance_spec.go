package model

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

const (
	// AcceptanceSpecVersion is the only frozen-spec document this review
	// path will read. Any other version falls back to the existing cold review.
	AcceptanceSpecVersion = 1
	// AcceptanceSpecMaxBytes is the canonical JSON ceiling, about 2 KiB.
	AcceptanceSpecMaxBytes = 2 << 10
	// AcceptanceSpecMaxRequirements is the closed list length for one purpose.
	AcceptanceSpecMaxRequirements = 8
	AcceptanceSpecMaxNonGoals     = 5

	// AcceptanceSpecEvent is the append-only freeze recorded on card:<id>
	// when a trusted creator supplies the spec. It is not a card-body field.
	AcceptanceSpecEvent = "acceptance_spec"
	// AcceptanceSpecBindingEvent is the later handoff binding. The first
	// event wins; a later event cannot retarget the candidate.
	AcceptanceSpecBindingEvent = "acceptance_spec_binding"
	// AcceptanceSpecSourceCardImport is the only source that may freeze a
	// spec. Planner output, author text, result files, and executor sessions
	// are not this source and cannot upgrade themselves into an approval.
	AcceptanceSpecSourceCardImport = "card_import"
)

var (
	ErrAcceptanceSpecVersion = errors.New("acceptance spec version mismatch")
	ErrAcceptanceSpecSize    = errors.New("acceptance spec exceeds 2048 bytes")
	ErrAcceptanceSpecInvalid = errors.New("acceptance spec is invalid")
)

// AcceptanceSpec is the task-creation acceptance freeze. It is independent
// of the card body, author session, and review opinions.
type AcceptanceSpec struct {
	Version      int      `json:"version"`
	Purpose      string   `json:"purpose"`
	Requirements []string `json:"requirements"`
	NonGoals     []string `json:"non_goals"`
}

// AcceptanceSpecRecord is the creation-time freeze bound to one subject card
// and the task version of that card. Attempt and candidate are not known yet.
type AcceptanceSpecRecord struct {
	SubjectCard string         `json:"subject_card"`
	TaskVersion string         `json:"task_version"`
	SpecDigest  string         `json:"spec_digest"`
	Source      string         `json:"source"`
	Spec        AcceptanceSpec `json:"acceptance_spec"`
}

// AcceptanceSpecBinding is the review-handoff binding. A different subject,
// task version, attempt, base, or candidate makes it unusable.
type AcceptanceSpecBinding struct {
	SubjectCard   string `json:"subject_card"`
	TaskVersion   string `json:"task_version"`
	SpecDigest    string `json:"spec_digest"`
	SourceAttempt string `json:"source_attempt"`
	Base          string `json:"base"`
	Candidate     string `json:"candidate"`
}

// FrozenAcceptanceSpec is the handoff view: the spec plus the bindings the
// reviewer must match against the frozen diff. It is data, not a verdict.
type FrozenAcceptanceSpec struct {
	AcceptanceSpec
	SubjectCard   string `json:"subject_card"`
	TaskVersion   string `json:"task_version"`
	SpecDigest    string `json:"spec_digest"`
	SourceAttempt string `json:"source_attempt"`
	Base          string `json:"base"`
	Candidate     string `json:"candidate"`
}

// AcceptanceTaskVersion identifies the task a spec was frozen for.
// Status, body, acceptance commands, and rework notes are excluded so
// author prose cannot enter the version and ordinary scheduling writes
// do not drop the freeze. A change of id, objective, kind, or title does.
func AcceptanceTaskVersion(card Card) string {
	raw, _ := json.Marshal(struct {
		ID        string `json:"id"`
		Objective string `json:"objective"`
		Kind      string `json:"kind"`
		Title     string `json:"title"`
	}{card.ID, card.Objective, string(card.Kind), card.Title})
	return labeledDigest("cardex-acceptance-task-v1\n", raw)
}

// ParseAcceptanceSpec accepts one explicitly supplied spec object.
// Illegal, oversized, and unknown-version documents are rejected so they
// are not stored as a freeze.
func ParseAcceptanceSpec(raw []byte) (AcceptanceSpec, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return AcceptanceSpec{}, ErrAcceptanceSpecInvalid
	}
	if len(raw) > AcceptanceSpecMaxBytes*2 {
		return AcceptanceSpec{}, ErrAcceptanceSpecSize
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var spec AcceptanceSpec
	if err := dec.Decode(&spec); err != nil {
		if errors.Is(err, ErrAcceptanceSpecVersion) || errors.Is(err, ErrAcceptanceSpecSize) || errors.Is(err, ErrAcceptanceSpecInvalid) {
			return AcceptanceSpec{}, err
		}
		return AcceptanceSpec{}, ErrAcceptanceSpecInvalid
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return AcceptanceSpec{}, ErrAcceptanceSpecInvalid
	}
	return spec.normalize()
}

// ParseAcceptanceSpecRecord accepts one stored freeze. A corrupt document,
// a mismatched digest, or any source other than card import is unusable.
func ParseAcceptanceSpecRecord(raw []byte) (AcceptanceSpecRecord, bool) {
	if len(raw) == 0 || len(raw) > AcceptanceSpecMaxBytes*4 {
		return AcceptanceSpecRecord{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rec AcceptanceSpecRecord
	if err := dec.Decode(&rec); err != nil {
		return AcceptanceSpecRecord{}, false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return AcceptanceSpecRecord{}, false
	}
	if rec.Source != AcceptanceSpecSourceCardImport || !validID(rec.SubjectCard) || !validDigest(rec.TaskVersion) || !validDigest(rec.SpecDigest) {
		return AcceptanceSpecRecord{}, false
	}
	canonical, err := rec.Spec.normalize()
	if err != nil {
		return AcceptanceSpecRecord{}, false
	}
	digest, ok := canonical.Digest()
	if !ok || digest != rec.SpecDigest {
		return AcceptanceSpecRecord{}, false
	}
	rec.Spec = canonical
	return rec, true
}

// ParseAcceptanceSpecBinding accepts one handoff binding. Incomplete or
// non-SHA coordinates are unusable.
func ParseAcceptanceSpecBinding(raw []byte) (AcceptanceSpecBinding, bool) {
	if len(raw) == 0 || len(raw) > 1024 {
		return AcceptanceSpecBinding{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var binding AcceptanceSpecBinding
	if err := dec.Decode(&binding); err != nil {
		return AcceptanceSpecBinding{}, false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return AcceptanceSpecBinding{}, false
	}
	if !binding.Complete() {
		return AcceptanceSpecBinding{}, false
	}
	return binding, true
}

// Digest is the canonical SHA-256 of a valid spec. Invalid specs have no digest.
func (s AcceptanceSpec) Digest() (string, bool) {
	canonical, err := s.normalize()
	if err != nil {
		return "", false
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", false
	}
	return labeledDigest("", raw), true
}

func (s AcceptanceSpec) normalize() (AcceptanceSpec, error) {
	if s.Version != AcceptanceSpecVersion {
		return AcceptanceSpec{}, ErrAcceptanceSpecVersion
	}
	if err := acceptanceSpecText(s.Purpose); err != nil {
		return AcceptanceSpec{}, err
	}
	if len(s.Requirements) > AcceptanceSpecMaxRequirements || len(s.NonGoals) > AcceptanceSpecMaxNonGoals {
		return AcceptanceSpec{}, ErrAcceptanceSpecInvalid
	}
	reqs, err := acceptanceSpecList(s.Requirements)
	if err != nil {
		return AcceptanceSpec{}, err
	}
	goals, err := acceptanceSpecList(s.NonGoals)
	if err != nil {
		return AcceptanceSpec{}, err
	}
	out := AcceptanceSpec{Version: AcceptanceSpecVersion, Purpose: s.Purpose, Requirements: reqs, NonGoals: goals}
	raw, err := json.Marshal(out)
	if err != nil {
		return AcceptanceSpec{}, ErrAcceptanceSpecInvalid
	}
	if len(raw) > AcceptanceSpecMaxBytes {
		return AcceptanceSpec{}, ErrAcceptanceSpecSize
	}
	return out, nil
}

func acceptanceSpecList(items []string) ([]string, error) {
	if len(items) == 0 {
		return []string{}, nil
	}
	out := make([]string, len(items))
	for i, item := range items {
		if err := acceptanceSpecText(item); err != nil {
			return nil, err
		}
		out[i] = item
	}
	return out, nil
}

func acceptanceSpecText(s string) error {
	if s == "" || strings.TrimSpace(s) != s || strings.Contains(s, "<!--") {
		return ErrAcceptanceSpecInvalid
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return ErrAcceptanceSpecInvalid
		}
	}
	return nil
}

// Complete reports whether a handoff binding has a subject, digests, and
// full lowercase commit SHAs.
func (b AcceptanceSpecBinding) Complete() bool {
	return validID(b.SubjectCard) && validID(b.SourceAttempt) && validDigest(b.TaskVersion) && validDigest(b.SpecDigest) && commitID(b.Base) && commitID(b.Candidate)
}

// Same reports whether two bindings name the same freeze and candidate.
func (b AcceptanceSpecBinding) Same(other AcceptanceSpecBinding) bool {
	return b == other
}

// Frozen attaches the creation record to one handoff binding.
func (r AcceptanceSpecRecord) Frozen(b AcceptanceSpecBinding) FrozenAcceptanceSpec {
	return FrozenAcceptanceSpec{
		AcceptanceSpec: r.Spec,
		SubjectCard:    b.SubjectCard,
		TaskVersion:    b.TaskVersion,
		SpecDigest:     b.SpecDigest,
		SourceAttempt:  b.SourceAttempt,
		Base:           b.Base,
		Candidate:      b.Candidate,
	}
}

// Bound reports whether this handoff view still matches its own spec digest
// and names complete commit coordinates. It does not compare those
// coordinates to a diff; the caller does that.
func (s FrozenAcceptanceSpec) Bound() bool {
	digest, ok := s.AcceptanceSpec.Digest()
	if !ok || digest != s.SpecDigest {
		return false
	}
	return AcceptanceSpecBinding{
		SubjectCard: s.SubjectCard, TaskVersion: s.TaskVersion, SpecDigest: s.SpecDigest,
		SourceAttempt: s.SourceAttempt, Base: s.Base, Candidate: s.Candidate,
	}.Complete()
}

func labeledDigest(label string, raw []byte) string {
	sum := sha256.Sum256(append([]byte(label), raw...))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func validDigest(s string) bool {
	const prefix = "sha256:"
	if len(s) != len(prefix)+64 || !strings.HasPrefix(s, prefix) {
		return false
	}
	return commitID(s[len(prefix):])
}

func validID(s string) bool {
	if s == "" || len(s) > 128 || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == ' ' {
			return false
		}
	}
	return true
}

func commitID(id string) bool {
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
