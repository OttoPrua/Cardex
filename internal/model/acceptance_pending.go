package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

const (
	// AcceptancePendingVersion is the pending-acceptance record version.
	AcceptancePendingVersion = 1
	// AcceptancePendingPhase is the only phase this record describes.
	AcceptancePendingPhase = "acceptance"
	// AcceptancePendingState is pending. It is not a passed outcome.
	AcceptancePendingState = "pending"
	// AcceptancePendingReasonDeadline is the host acceptance deadline.
	// A process that exits on its own, including a Go test timeout, is not this reason.
	AcceptancePendingReasonDeadline = "deadline_exceeded"
)

// AcceptancePending is one frozen candidate waiting for acceptance to be
// run again. It is not stage evidence, a verify pass, or a usage receipt.
// CountsAsPassed is false for every value, including a forged state.
type AcceptancePending struct {
	Version          int    `json:"version"`
	AttemptID        string `json:"attempt_id"`
	CardID           string `json:"card_id"`
	Phase            string `json:"phase"`
	State            string `json:"state"`
	BaseCommit       string `json:"base_commit"`
	CandidateHead    string `json:"candidate_head"`
	AcceptanceDigest string `json:"acceptance_digest"`
	CheckIndex       int    `json:"check_index"`
	Reason           string `json:"reason"`
}

// CountsAsPassed reports that this record must not be treated as a pass
// by stage evidence, verify, or a usage receipt.
func (AcceptancePending) CountsAsPassed() bool { return false }

// Valid reports a complete pending record. A passed state, a short SHA,
// or a missing contract summary is not recoverable.
func (p AcceptancePending) Valid() bool {
	if p.Version != AcceptancePendingVersion || p.Phase != AcceptancePendingPhase || p.State != AcceptancePendingState {
		return false
	}
	if p.AttemptID == "" || p.CardID == "" || p.Reason != AcceptancePendingReasonDeadline || p.CheckIndex < 0 {
		return false
	}
	if !ValidFailureCommit(p.BaseCommit) || !ValidFailureCommit(p.CandidateHead) {
		return false
	}
	return validAcceptanceDigest(p.AcceptanceDigest)
}

// AcceptanceContractDigest is a summary of the acceptance commands that
// ran. Empty commands are skipped. The text of the commands is not a model
// name and is not usage.
func AcceptanceContractDigest(commands []string) string {
	h := sha256.New()
	n := 0
	for _, command := range commands {
		command = strings.TrimSpace(command)
		if command == "" {
			continue
		}
		fmt.Fprintf(h, "%d:%s\n", len(command), command)
		n++
	}
	if n == 0 {
		return ""
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func validAcceptanceDigest(s string) bool {
	rest, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(rest) != 64 {
		return false
	}
	for _, r := range rest {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
