package loop

import (
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
)

// BindSpeed stamps the requested speed and a provider-neutral support predicate.
// custom may be nil. The predicate is always set so a non-empty speed fails closed.
func BindSpeed(req route.Request, custom runner.ChannelSpeedArgs) route.Request {
	speed, source := route.ResolveRequestedSpeed(req.Card, req.Profile, req.Now)
	req.RequestedSpeed = speed
	req.SpeedSource = source
	req.SpeedSupported = func(ch model.Channel, speed string) bool {
		return runner.SupportsSpeed(ch, speed, custom)
	}
	return req
}
