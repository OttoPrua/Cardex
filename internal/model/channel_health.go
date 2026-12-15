package model

import (
	"encoding/json"
	"strings"
)

const unavailableModelPrefix = "unavailable: model "

const (
	healthScopePrefix = "[health-scope:"
	healthScopeManual = "manual"
	healthScopeModels = "models="
)

// SplitHealthScope separates a persisted routing scope from the diagnostic
// last error. The scope survives later diagnostic writes such as quota blocks.
// scope is "manual", "models", or empty. models lists quarantined model names.
func SplitHealthScope(lastError string) (scope string, models []string, diagnostic string) {
	s := strings.TrimSpace(lastError)
	if !strings.HasPrefix(s, healthScopePrefix) {
		return "", nil, s
	}
	rest := s[len(healthScopePrefix):]
	if strings.HasPrefix(rest, healthScopeManual+"]") {
		diagnostic = strings.TrimSpace(rest[len(healthScopeManual)+1:])
		return healthScopeManual, nil, diagnostic
	}
	if strings.HasPrefix(rest, healthScopeModels) {
		payload := rest[len(healthScopeModels):]
		if strings.HasPrefix(payload, "[") {
			var decoded []string
			dec := json.NewDecoder(strings.NewReader(payload))
			if err := dec.Decode(&decoded); err != nil {
				return "", nil, s
			}
			after := payload[dec.InputOffset():]
			if !strings.HasPrefix(after, "]") {
				return "", nil, s
			}
			for _, name := range decoded {
				if name != "" && !containsModel(models, name) {
					models = append(models, name)
				}
			}
			if len(models) == 0 {
				return "", nil, strings.TrimSpace(after[1:])
			}
			return "models", models, strings.TrimSpace(after[1:])
		}
		end := strings.Index(payload, "]")
		if end < 0 {
			return "", nil, s
		}
		for _, part := range strings.Split(payload[:end], ",") {
			name := strings.TrimSpace(part)
			if name != "" && !containsModel(models, name) {
				models = append(models, name)
			}
		}
		diagnostic = strings.TrimSpace(payload[end+1:])
		if len(models) == 0 {
			return "", nil, diagnostic
		}
		return "models", models, diagnostic
	}
	return "", nil, s
}

// JoinHealthScope stores scope in front of diagnostic. An empty scope returns diagnostic.
func JoinHealthScope(scope string, models []string, diagnostic string) string {
	diagnostic = strings.TrimSpace(diagnostic)
	var prefix string
	switch scope {
	case healthScopeManual:
		prefix = healthScopePrefix + healthScopeManual + "]"
	case "models":
		clean := make([]string, 0, len(models))
		for _, name := range models {
			name = strings.TrimSpace(name)
			if name != "" && !containsModel(clean, name) {
				clean = append(clean, name)
			}
		}
		if len(clean) == 0 {
			return diagnostic
		}
		encoded, err := json.Marshal(clean)
		if err != nil {
			return diagnostic
		}
		prefix = healthScopePrefix + healthScopeModels + string(encoded) + "]"
	default:
		return diagnostic
	}
	if diagnostic == "" {
		return prefix
	}
	return prefix + " " + diagnostic
}

// MarkManualDegraded records that an operator took the whole channel out.
func MarkManualDegraded(lastError string) string {
	_, _, diagnostic := SplitHealthScope(lastError)
	return JoinHealthScope(healthScopeManual, nil, diagnostic)
}

// ClearHealthScope drops a persisted routing scope and keeps the diagnostic.
func ClearHealthScope(lastError string) string {
	_, _, diagnostic := SplitHealthScope(lastError)
	return diagnostic
}

// PreserveHealthScope copies the routing scope from previous onto a new diagnostic.
func PreserveHealthScope(previous, diagnostic string) string {
	scope, models, _ := SplitHealthScope(previous)
	return JoinHealthScope(scope, models, diagnostic)
}

// MarkModelQuarantine records models excluded by automatic unavailable strikes.
func MarkModelQuarantine(previous string, models []string, diagnostic string) string {
	scope, _, _ := SplitHealthScope(previous)
	if scope == healthScopeManual {
		_, _, oldDiagnostic := SplitHealthScope(previous)
		if diagnostic == "" {
			diagnostic = oldDiagnostic
		}
		return JoinHealthScope(healthScopeManual, nil, diagnostic)
	}
	return JoinHealthScope("models", models, diagnostic)
}

// UnavailableModel returns the first model named by an automatic unavailable record.
// markUnavailable writes "unavailable: model <model>" and, when the CLI left
// an excerpt, ": <excerpt>". Several models that each reached the strike
// limit are stored as "unavailable: model <a>, <b>". An empty result means
// the record does not name a model.
func UnavailableModel(lastError string) string {
	models := UnavailableModels(lastError)
	if len(models) == 0 {
		return ""
	}
	return models[0]
}

// UnavailableModels returns every model named by an automatic unavailable record.
func UnavailableModels(lastError string) []string {
	_, _, lastError = SplitHealthScope(lastError)
	s := strings.TrimSpace(lastError)
	if !strings.HasPrefix(s, unavailableModelPrefix) {
		return nil
	}
	rest := strings.TrimSpace(s[len(unavailableModelPrefix):])
	if rest == "" {
		return nil
	}
	if i := strings.IndexAny(rest, ":\n"); i >= 0 {
		rest = rest[:i]
	}
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(rest, ",") {
		name := strings.TrimSpace(part)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// RecordUnavailableModels writes the last-error text for models excluded by
// automatic unavailable strikes. One model keeps the existing single-model form.
func RecordUnavailableModels(models []string, excerpt string) string {
	clean := make([]string, 0, len(models))
	seen := map[string]bool{}
	for _, name := range models {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		clean = append(clean, name)
	}
	text := unavailableModelPrefix + strings.Join(clean, ", ")
	excerpt = strings.TrimSpace(excerpt)
	if excerpt != "" {
		text += ": " + excerpt
	}
	return text
}

func containsModel(names []string, modelName string) bool {
	for _, name := range names {
		if name == modelName {
			return true
		}
	}
	return false
}

// HealthBlocksModel reports whether this channel's health excludes modelName
// from routing.
//
// auth_failed, and a degraded channel whose last error does not name a
// model, still exclude every model. That keeps a manual
// "channel set -health degraded" as a way to take the whole channel out.
// A degraded channel whose last error is "unavailable: model <model>"
// excludes only the named models, so the other models on the channel stay
// eligible. An empty modelName asks about the channel as a whole: it is
// blocked only when every listed model is blocked, or when the channel
// lists no models.
func (ch Channel) HealthBlocksModel(modelName string) bool {
	if ch.Health == "" || ch.Health == HealthOK {
		return false
	}
	if ch.Health != HealthDegraded {
		return true
	}
	scope, scoped, diagnostic := SplitHealthScope(ch.LastError)
	if scope == healthScopeManual {
		return true
	}
	failed := scoped
	if len(failed) == 0 {
		failed = UnavailableModels(diagnostic)
	}
	if len(failed) == 0 {
		return true
	}
	if modelName != "" {
		return containsModel(failed, modelName)
	}
	if len(ch.Models) == 0 {
		return true
	}
	for _, name := range ch.Models {
		if !containsModel(failed, name) {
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
