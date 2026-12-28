package model

import (
	"fmt"
	"strings"
)

const (
	// SpeedFast is the only stored non-standard speed. Clear is a CLI action, not a stored value.
	SpeedFast = "fast"
	// SpeedSourceCard means the card's own speed won over the workflow profile.
	SpeedSourceCard = "card"
	// SpeedSourceProfile means an active workflow kind supplied the speed.
	SpeedSourceProfile = "profile"
)

// NormalizeSpeed trims and lowercases a stored speed. Only empty and fast are valid.
// The CLI clear action is not a stored speed and is rejected here.
func NormalizeSpeed(raw string) (string, error) {
	speed := strings.ToLower(strings.TrimSpace(raw))
	switch speed {
	case "", SpeedFast:
		return speed, nil
	default:
		return "", fmt.Errorf("speed must be empty or %q", SpeedFast)
	}
}
