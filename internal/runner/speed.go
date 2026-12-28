package runner

import (
	"fmt"
	"sort"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

// ChannelSpeedArgs maps a channel name to speed ("fast") to argv tokens.
type ChannelSpeedArgs map[string]map[string][]string

// speedBuiltin is implemented by runners that have a built-in fast argv.
// profile is the channel engine profile name; empty means the native runner.
type speedBuiltin interface {
	BuiltinSpeedArgs(profile, speed string) ([]string, bool)
}

// dangerousSpeedFlags are security-boundary overrides. channel_speed_args must not inject them.
var dangerousSpeedFlags = map[string]struct{}{
	"--dangerously-bypass-approvals-and-sandbox": {},
	"--dangerously-skip-permissions":             {},
	"--sandbox":                                  {},
	"--tools":                                    {},
	"--disallowedtools":                          {},
	"--allowedtools":                             {},
	"--permission-mode":                          {},
	"--mcp-config":                               {},
	"--strict-mcp-config":                        {},
	"--bare":                                     {},
	"--restricted":                               {},
	"--no-sandbox":                               {},
	"-s":                                         {},
	"--always-approve":                           {},
	"--yolo":                                     {},
	"--skip-permissions":                         {},
	"--auto-review":                              {},
	"--force":                                    {},
}

// SanitizeChannelSpeedArgs drops invalid speeds and any entry that carries a denylisted flag.
// Rejected entries are omitted and described in warnings. The input map is not modified.
func SanitizeChannelSpeedArgs(in ChannelSpeedArgs) (ChannelSpeedArgs, []string) {
	if len(in) == 0 {
		return nil, nil
	}
	out := ChannelSpeedArgs{}
	var warnings []string
	// Sorted keys keep trimmed-name collisions and warning order stable.
	// A later sorted key overwrites an earlier one that normalizes to the same name.
	channels := make([]string, 0, len(in))
	for channel := range in {
		channels = append(channels, channel)
	}
	sort.Strings(channels)
	for _, channelKey := range channels {
		speeds := in[channelKey]
		channel := strings.TrimSpace(channelKey)
		if channel == "" {
			warnings = append(warnings, "channel_speed_args: rejected empty channel name")
			continue
		}
		speedKeys := make([]string, 0, len(speeds))
		for rawSpeed := range speeds {
			speedKeys = append(speedKeys, rawSpeed)
		}
		sort.Strings(speedKeys)
		for _, rawSpeed := range speedKeys {
			tokens := speeds[rawSpeed]
			speed, err := model.NormalizeSpeed(rawSpeed)
			if err != nil || speed == "" {
				warnings = append(warnings, fmt.Sprintf("channel_speed_args %s %s: rejected speed", channel, strings.TrimSpace(rawSpeed)))
				continue
			}
			if len(tokens) == 0 || blankSpeedToken(tokens) {
				warnings = append(warnings, fmt.Sprintf("channel_speed_args %s %s: rejected empty argv", channel, speed))
				continue
			}
			if reason := dangerousSpeedArg(tokens); reason != "" {
				warnings = append(warnings, fmt.Sprintf("channel_speed_args %s %s: rejected %s", channel, speed, reason))
				continue
			}
			copied := append([]string(nil), tokens...)
			if out[channel] == nil {
				out[channel] = map[string][]string{}
			}
			out[channel][speed] = copied
		}
	}
	if len(out) == 0 {
		return nil, warnings
	}
	return out, warnings
}

func blankSpeedToken(tokens []string) bool {
	for _, token := range tokens {
		if strings.TrimSpace(token) == "" {
			return true
		}
	}
	return false
}

func dangerousSpeedArg(tokens []string) string {
	for _, token := range tokens {
		name := strings.TrimSpace(token)
		if name == "" || !strings.HasPrefix(name, "-") {
			continue
		}
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[:i]
		}
		if _, ok := dangerousSpeedFlags[strings.ToLower(name)]; ok {
			return token
		}
	}
	return ""
}

// SupportsSpeed reports whether the channel can dispatch speed without a silent downgrade.
func SupportsSpeed(ch model.Channel, speed string, custom ChannelSpeedArgs) bool {
	_, err := ResolveSpeedArgs(ch, speed, custom)
	return err == nil
}

// ResolveSpeedArgs returns the argv for a requested speed.
// Compatible bindings reject every non-empty speed and ignore custom args.
// A custom entry replaces the built-in argv. An unsupported channel returns an error.
func ResolveSpeedArgs(ch model.Channel, speed string, custom ChannelSpeedArgs) ([]string, error) {
	speed = strings.ToLower(strings.TrimSpace(speed))
	if speed == "" {
		return nil, nil
	}
	if _, err := model.NormalizeSpeed(speed); err != nil {
		return nil, err
	}
	if model.HasCompatibleEngineBinding(ch.EngineProfile) {
		return nil, fmt.Errorf("channel %s does not support speed %q", ch.ID, speed)
	}
	if args, ok := customSpeed(custom, ch.ID, speed); ok {
		return args, nil
	}
	if r, ok := Lookup(string(ch.Runner)); ok {
		if builtin, ok := r.(speedBuiltin); ok {
			if args, ok := builtin.BuiltinSpeedArgs(ch.EngineProfile, speed); ok {
				return append([]string(nil), args...), nil
			}
		}
	}
	return nil, fmt.Errorf("channel %s does not support speed %q", ch.ID, speed)
}

func customSpeed(custom ChannelSpeedArgs, channel, speed string) ([]string, bool) {
	if len(custom) == 0 {
		return nil, false
	}
	speeds, ok := custom[channel]
	if !ok {
		return nil, false
	}
	args, ok := speeds[speed]
	if !ok || len(args) == 0 {
		return nil, false
	}
	return append([]string(nil), args...), true
}

func (Codex) BuiltinSpeedArgs(profile, speed string) ([]string, bool) {
	if speed != model.SpeedFast {
		return nil, false
	}
	return []string{"-c", `service_tier="fast"`}, true
}

func (Claude) BuiltinSpeedArgs(profile, speed string) ([]string, bool) {
	if speed != model.SpeedFast || strings.TrimSpace(profile) != "" {
		return nil, false
	}
	return []string{"--settings", `{"fastMode":true}`}, true
}

func launchSpeedArgs(spec LaunchSpec, builtin []string) ([]string, error) {
	speed := strings.TrimSpace(spec.Speed)
	if speed == "" {
		return nil, nil
	}
	var args []string
	switch {
	case len(spec.SpeedArgs) > 0:
		args = append([]string(nil), spec.SpeedArgs...)
	case speed == model.SpeedFast && len(builtin) > 0:
		args = append([]string(nil), builtin...)
	default:
		return nil, fmt.Errorf("speed %q is not supported", speed)
	}
	if reason := dangerousSpeedArg(args); reason != "" {
		return nil, fmt.Errorf("speed args rejected %s", reason)
	}
	return args, nil
}

// applyLaunchSpeed inserts a non-empty speed argv. promptLast keeps a trailing
// positional prompt after the inserted tokens. Empty speed leaves args unchanged.
func applyLaunchSpeed(args []string, spec LaunchSpec, builtin []string, promptLast bool) ([]string, error) {
	extra, err := launchSpeedArgs(spec, builtin)
	if err != nil || len(extra) == 0 {
		return args, err
	}
	if promptLast && len(args) > 0 {
		out := make([]string, 0, len(args)+len(extra))
		out = append(out, args[:len(args)-1]...)
		out = append(out, extra...)
		return append(out, args[len(args)-1]), nil
	}
	return append(args, extra...), nil
}
