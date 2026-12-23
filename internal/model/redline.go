package model

import (
	"errors"
	"math"
)

// ValidateRedline reports whether v is a finite channel redline in [0, 1).
func ValidateRedline(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v >= 1 {
		return errors.New("redline must be finite and in [0, 1)")
	}
	return nil
}
