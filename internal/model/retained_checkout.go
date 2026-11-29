package model

import "encoding/json"

// RetainedCheckoutReceipt binds an ordinary prepared workspace to its local
// repository identity and starting ref. The repository value is a nonsecret
// filesystem fingerprint, not a path or a claim of executor ownership.
type RetainedCheckoutReceipt struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Tip        string `json:"tip"`
	Retry      bool   `json:"retry,omitempty"`
	Detached   bool   `json:"detached,omitempty"`
}

// PreparedRetainedCheckoutWait preserves the unclaimed attempt until its
// already-created checkout can be verified again without mutating Git.
const PreparedRetainedCheckoutWait = "retry paused: verify the original prepared worktree and branch tip"

type AttemptPreparationReceipt struct {
	Revision string                   `json:"revision"`
	Checkout *RetainedCheckoutReceipt `json:"retained_checkout,omitempty"`
}

// DecodeAttemptPreparation accepts both the original revision-only receipt
// and the receipt extended with ordinary retained-checkout evidence.
func DecodeAttemptPreparation(data []byte) (AttemptPreparationReceipt, error) {
	var receipt AttemptPreparationReceipt
	if err := json.Unmarshal(data, &receipt.Revision); err == nil {
		return receipt, nil
	}
	err := json.Unmarshal(data, &receipt)
	return receipt, err
}
