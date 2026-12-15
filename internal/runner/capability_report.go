package runner

import "github.com/OttoPrua/Cardex/internal/model"

// RunnerCapabilitySchema is the document shape of RunnerCapabilities.
// It is not an executor build and it does not enable session resume.
const RunnerCapabilitySchema = 1

// VerifiedRunnerCapabilityVersion is the only evidence generation that may
// report a non-unknown launch fact. It names this adapter review, not a
// model and not a vendor CLI build. An empty version, an older generation,
// or any other string keeps the default unknown report.
const VerifiedRunnerCapabilityVersion = "1"

const (
	CapabilityUnknown     = "unknown"
	CapabilityCold        = "cold"
	CapabilityPartial     = "partial"
	CapabilitySupported   = "supported"
	CapabilityUnsupported = "unsupported"
)

// LaunchMode is the execution mode being described. Asking for a mode does
// not change Build, argv, or the runner's GoalMode flag.
type LaunchMode string

const (
	LaunchModeNormal LaunchMode = "normal"
	LaunchModeGoal   LaunchMode = "goal"
)

// RunnerCapabilities is a read-only description of what this tree has
// verified. Unproven fields stay unknown. session_resume is never reported
// as verified: no production runner gains a resume capability from this
// description. The value is not evidence of a provider cache hit or of a
// restored vendor session.
type RunnerCapabilities struct {
	Version         int    `json:"version"`
	SessionResume   string `json:"session_resume"`
	LaunchContext   string `json:"launch_context"`
	StructuredUsage string `json:"structured_usage"`
	StructuredTools string `json:"structured_tools"`
	RetryHandoff    string `json:"retry_handoff"`
	Runner          string `json:"runner,omitempty"`
	Mode            string `json:"mode,omitempty"`
	ExecutionMode   string `json:"execution_mode,omitempty"`
}

type capabilityFacts struct {
	name        string
	goal        bool
	normalUsage string
}

// DescribeRunnerCapabilities reports verified launch facts for a runner type,
// execution mode, and evidence version. It does not call Build and does not
// read or write launch parameters. Facts are chosen from the adapter type,
// not from a model name.
func DescribeRunnerCapabilities(r Runner, mode LaunchMode, version string) RunnerCapabilities {
	facts, known := capabilityFactsFor(r)
	out := unknownRunnerCapabilities(facts.name, mode)
	if !known || version != VerifiedRunnerCapabilityVersion {
		if !known {
			out.Runner = "unknown"
		}
		return out
	}
	if !capabilityModeSupported(facts, mode) {
		out.ExecutionMode = CapabilityUnsupported
		return out
	}
	out.ExecutionMode = CapabilitySupported
	// Current adapters start a new process and do not pass a previous
	// attempt's session. That is a cold launch, not a verified resume.
	out.LaunchContext = CapabilityCold
	if mode == LaunchModeNormal && facts.normalUsage == CapabilityPartial {
		out.StructuredUsage = CapabilityPartial
	}
	return out
}

func unknownRunnerCapabilities(name string, mode LaunchMode) RunnerCapabilities {
	if name == "" {
		name = "unknown"
	}
	return RunnerCapabilities{
		Version:         RunnerCapabilitySchema,
		SessionResume:   CapabilityUnknown,
		LaunchContext:   CapabilityUnknown,
		StructuredUsage: CapabilityUnknown,
		StructuredTools: CapabilityUnknown,
		RetryHandoff:    CapabilityUnknown,
		Runner:          name,
		Mode:            string(mode),
		ExecutionMode:   CapabilityUnknown,
	}
}

func capabilityModeSupported(f capabilityFacts, mode LaunchMode) bool {
	switch mode {
	case LaunchModeNormal:
		return true
	case LaunchModeGoal:
		return f.goal
	default:
		return false
	}
}

func capabilityFactsFor(r Runner) (capabilityFacts, bool) {
	if r == nil {
		return capabilityFacts{name: "unknown"}, false
	}
	switch v := r.(type) {
	case Claude:
		return claudeCapabilityFacts(), true
	case *Claude:
		if v == nil {
			return capabilityFacts{name: "unknown"}, false
		}
		return claudeCapabilityFacts(), true
	case Codex:
		return codexCapabilityFacts(), true
	case *Codex:
		if v == nil {
			return capabilityFacts{name: "unknown"}, false
		}
		return codexCapabilityFacts(), true
	case OpenCode:
		return openCodeCapabilityFacts(), true
	case *OpenCode:
		if v == nil {
			return capabilityFacts{name: "unknown"}, false
		}
		return openCodeCapabilityFacts(), true
	case Grok:
		return grokCapabilityFacts(), true
	case *Grok:
		if v == nil {
			return capabilityFacts{name: "unknown"}, false
		}
		return grokCapabilityFacts(), true
	case Cursor:
		return cursorCapabilityFacts(), true
	case *Cursor:
		if v == nil {
			return capabilityFacts{name: "unknown"}, false
		}
		return cursorCapabilityFacts(), true
	case Kimi:
		return kimiCapabilityFacts(), true
	case *Kimi:
		if v == nil {
			return capabilityFacts{name: "unknown"}, false
		}
		return kimiCapabilityFacts(), true
	case AGY:
		return agyCapabilityFacts(), true
	case *AGY:
		if v == nil {
			return capabilityFacts{name: "unknown"}, false
		}
		return agyCapabilityFacts(), true
	case Fake:
		return fakeCapabilityFacts(), true
	case *Fake:
		if v == nil {
			return capabilityFacts{name: "unknown"}, false
		}
		return fakeCapabilityFacts(), true
	default:
		return capabilityFacts{name: "unknown"}, false
	}
}

func claudeCapabilityFacts() capabilityFacts {
	return capabilityFacts{name: string(model.RunnerClaude), normalUsage: CapabilityPartial}
}

func codexCapabilityFacts() capabilityFacts {
	return capabilityFacts{name: string(model.RunnerCodex), normalUsage: CapabilityPartial}
}

func openCodeCapabilityFacts() capabilityFacts {
	return capabilityFacts{name: string(model.RunnerOpenCode), normalUsage: CapabilityPartial}
}

func grokCapabilityFacts() capabilityFacts {
	return capabilityFacts{name: string(model.RunnerGrok), goal: true, normalUsage: CapabilityPartial}
}

func cursorCapabilityFacts() capabilityFacts {
	return capabilityFacts{name: string(model.RunnerCursor), goal: true, normalUsage: CapabilityPartial}
}

func kimiCapabilityFacts() capabilityFacts {
	// Kimi ParseUsage returns an empty usage document. A total is not verified.
	return capabilityFacts{name: string(model.RunnerKimi), goal: true, normalUsage: CapabilityUnknown}
}

func agyCapabilityFacts() capabilityFacts {
	return capabilityFacts{name: string(model.RunnerAGY), normalUsage: CapabilityPartial}
}

func fakeCapabilityFacts() capabilityFacts {
	return capabilityFacts{name: string(model.RunnerFake), normalUsage: CapabilityPartial}
}
