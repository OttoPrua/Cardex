package model

import "strings"

const unavailableModelPrefix = "unavailable: model "

// UnavailableModel returns the model named by an automatic unavailable record.
// markUnavailable writes "unavailable: model <model>" and, when the CLI left
// an excerpt, ": <excerpt>". An empty result means the record does not name
// one model.
func UnavailableModel(lastError string) string {
	s := strings.TrimSpace(lastError)
	if !strings.HasPrefix(s, unavailableModelPrefix) {
		return ""
	}
	rest := strings.TrimSpace(s[len(unavailableModelPrefix):])
	if rest == "" {
		return ""
	}
	if i := strings.IndexAny(rest, ":\n"); i >= 0 {
		rest = rest[:i]
	}
	return strings.TrimSpace(rest)
}

// HealthBlocksModel reports whether this channel's health excludes modelName
// from routing.
//
// auth_failed, and a degraded channel whose last error does not name one
// model, still exclude every model. That keeps a manual
// "channel set -health degraded" as a way to take the whole channel out.
// A degraded channel whose last error is "unavailable: model <model>"
// excludes only that model, so the other models on the channel stay eligible.
// An empty modelName asks about the channel as a whole: it is blocked only
// when every listed model is blocked, or when the channel lists no models.
func (ch Channel) HealthBlocksModel(modelName string) bool {
	if ch.Health == "" || ch.Health == HealthOK {
		return false
	}
	if ch.Health != HealthDegraded {
		return true
	}
	failed := UnavailableModel(ch.LastError)
	if failed == "" {
		return true
	}
	if modelName != "" {
		return modelName == failed
	}
	if len(ch.Models) == 0 {
		return true
	}
	for _, name := range ch.Models {
		if name != failed {
			return false
		}
	}
	return true
}

// FirstUsableModel returns the first listed model that health does not exclude.
// When every listed model is excluded it returns the first listed model, so
// callers that already rejected the channel keep their previous choice.
func (ch Channel) FirstUsableModel() string {
	for _, name := range ch.Models {
		if !ch.HealthBlocksModel(name) {
			return name
		}
	}
	if len(ch.Models) > 0 {
		return ch.Models[0]
	}
	return ""
}
