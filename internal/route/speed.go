package route

import (
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// ResolveRequestedSpeed applies card speed over an active profile kind speed.
// An explicit non-empty card speed wins even when it is not a valid stored value,
// so selection fails closed instead of dropping it. Strict cards are not special-cased.
func ResolveRequestedSpeed(card model.Card, profile *DispatchProfile, now time.Time) (string, string) {
	if speed := strings.TrimSpace(card.Speed); speed != "" {
		normalized, err := model.NormalizeSpeed(speed)
		if err != nil || normalized == "" {
			return speed, model.SpeedSourceCard
		}
		return normalized, model.SpeedSourceCard
	}
	if profile == nil || profile.Status(now) != "active" {
		return "", ""
	}
	preferred := profile.Kinds[card.Kind].Speed
	if strings.TrimSpace(preferred) == "" {
		return "", ""
	}
	normalized, err := model.NormalizeSpeed(preferred)
	if err != nil || normalized == "" {
		return strings.TrimSpace(preferred), model.SpeedSourceProfile
	}
	return normalized, model.SpeedSourceProfile
}
