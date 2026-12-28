package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
)

// Claude runs the claude CLI non-interactively, including an engines profile.
type Claude struct{}

func (Claude) Name() string { return string(model.RunnerClaude) }

// Capabilities is empty: v1 does not assign web or goal_mode to claude.
func (Claude) Capabilities() []string { return nil }

func (Claude) NeedsPTY() bool { return false }

func (Claude) Drive(context.Context, io.ReadWriter) error { return nil }

func (Claude) Classify(exit int, output []byte) model.ErrorClass {
	return ClassifyAttempt(exit, output)
}

func (Claude) ParseUsage(output []byte) model.Usage { return ParseOutputUsage(output) }

// WritablePaths declares the CLI home and cache, plus directories the current
// process already names in CLAUDE_CONFIG_DIR and CLAUDE_CODE_PLUGIN_CACHE_DIR.
func (Claude) WritablePaths() []string {
	return appendEnvDirs(
		nonempty(homePath(".claude"), cachePath("claude")),
		envDir("CLAUDE_CONFIG_DIR"),
		envDir("CLAUDE_CODE_PLUGIN_CACHE_DIR"),
	)
}

// Build returns the v1 non-interactive argv and, when spec.Script is an engines
// profile, the injected environment. LaunchSpec has no profile field; the host
// passes the profile JSON through Script.
func (Claude) Build(spec LaunchSpec) ([]string, []string, error) {
	args := []string{"claude", "-p", "--output-format", "json", "--dangerously-skip-permissions"}
	modelName := spec.Model
	var env []string
	script := bytes.TrimSpace(spec.Script)
	// Compatible engines never gain speed flags, including a configured override.
	if len(script) > 0 && IsCompatibleEngine(spec.Script) {
		if strings.TrimSpace(spec.Speed) != "" {
			return nil, nil, fmt.Errorf("compatible engine does not support speed %q", strings.TrimSpace(spec.Speed))
		}
		return buildCompatibleClaude(spec)
	}
	var builtin []string
	if len(script) == 0 {
		builtin = []string{"--settings", `{"fastMode":true}`}
	}
	extra, err := launchSpeedArgs(spec, builtin)
	if err != nil {
		return nil, nil, err
	}
	// An empty script means no profile was selected. A selected document that
	// is not usable must not fall through to the default channel.
	if len(script) > 0 {
		profile, ok := ParseEngineProfile(spec.Script)
		if !ok {
			return nil, nil, legacyClaudeBuildError{legacyProfileInvalid, errors.New("engines profile is not usable")}
		}
		// ApplyEngineEnv resolves AuthEnv before applying its overlay. A
		// legacy profile must not copy a configured API credential under a
		// different, generic name that the final env scrub cannot detect.
		if proc.CompatibleCredentialName(profile.AuthEnv, spec.DropEnv) {
			return nil, nil, legacyClaudeBuildError{legacyCredentialProtected, errors.New("legacy engine profile cannot reuse a compatible API credential reference")}
		}
		modelName = MapEngineModel(profile, spec.Model)
		var err error
		env, err = ApplyEngineEnv(os.Environ(), profile)
		if err != nil {
			return nil, nil, err
		}
	}
	if modelName != "" {
		args = append(args, "--model", modelName)
	}
	return append(args, extra...), env, nil
}
