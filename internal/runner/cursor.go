package runner

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

// Cursor adapts the Cursor Agent CLI. v1's command name is cursor-agent.
type Cursor struct {
	// GoalMode launches the interactive TUI and drives its /goal command.
	GoalMode bool
	Prompt   string
	WorkDir  string
	// DataDir overrides CURSOR_DATA_DIR (tests).
	DataDir string
}

var _ Runner = Cursor{}

func (Cursor) Name() string           { return string(model.RunnerCursor) }
func (Cursor) Capabilities() []string { return []string{"goal_mode"} }
func (c Cursor) NeedsPTY() bool       { return c.GoalMode }
func (Cursor) WritablePaths() []string {
	return appendEnvDirs(
		userPath(".cursor"),
		envDir("CURSOR_CONFIG_DIR"),
		envDir("CURSOR_DATA_DIR"),
	)
}

// Build is a write-capable print run: --sandbox disabled plus --force, no
// --mode ask, --auto-review or --yolo. macOS refuses a second seatbelt inside
// Cardex's (sandbox_apply: Operation not permitted), and with cursor's sandbox
// off a headless run rejects every shell command unless --force is given. So
// Cardex's profile is the one boundary, the same as codex, claude and agy.
// The privilege guard checks the argv before Cardex adds its own --force.
func (c Cursor) Build(spec LaunchSpec) ([]string, []string, error) {
	if c.GoalMode {
		return c.buildGoal(spec)
	}
	body, err := promptArg(spec.PromptPath)
	if err != nil {
		return nil, nil, err
	}
	args := []string{
		"cursor-agent",
		"--print", "--trust", "--output-format", "stream-json",
		"--model", spec.Model, "--workspace", spec.WorkDir, "--sandbox", "disabled",
		body,
	}
	if cursorPrivilegeWidening(args) {
		return nil, nil, fmt.Errorf("cursor: privilege-widening flags")
	}
	return withCursorForce(args, true), nil, nil
}

// withCursorForce inserts --force after the binary name and, for print runs,
// keeps the prompt body last.
func withCursorForce(args []string, bodyLast bool) []string {
	out := make([]string, 0, len(args)+1)
	if bodyLast {
		out = append(out, args[:len(args)-1]...)
		out = append(out, "--force", args[len(args)-1])
		return out
	}
	out = append(out, args...)
	return append(out, "--force")
}

func cursorPrivilegeWidening(args []string) bool {
	return privilegeWidening(args, cursorPrivilegeFlag, true, false)
}

func cursorPrivilegeFlag(arg string) bool {
	switch arg {
	case "--auto-review", "--force", "--yolo":
		return true
	default:
		return false
	}
}

// A scoped, single-line Cursor CLI diagnostic, not a mention in assistant
// JSON, a tool result, or an arbitrary prose line about quota.
var cursorMonthlyQuotaError = regexp.MustCompile("(?i)^ActionRequiredError:[ \\t]*You(?:'|’)ve hit your usage limit\\b[^\\r\\n]{0,600}\\byour usage limits? will reset when your monthly cycle ends on\\b[^\\r\\n]{0,160}$")
var cursorDiagnosticLineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

const cursorDiagnosticLabel = `(?:(?:error|ActionRequiredError)[:：][ \t]*)?`
const cursorHTTP429 = `(?:http(?:/\d(?:\.\d)?)?[ \t]+)?429`

var cursorThrottle = regexp.MustCompile(`(?i)^` + cursorDiagnosticLabel + `(?:` + cursorHTTP429 + `(?::[ \t]*(?:too many requests|rate limit(?:ed)?))?|too many requests|rate limit(?:ed)?)[.!]?$`)

// A legacy quota alias can introduce the same complete reset grammar as
// "quota exhausted". A trusted reset clause with an unsupported value
// confirms only the independent exhaustion, never the timing.
func canonicalCursorQuotaAliasReset(line string) (fact string, unresolved bool) {
	lead, reset, joined := strings.Cut(line, ";")
	if !joined || !quota.CursorQuotaAffirmativeAlias(lead) {
		return "", false
	}
	reset = strings.TrimSpace(reset)
	if !quota.CursorQuotaResetClause(reset) {
		return "", false
	}
	canonical := "quota exhausted; " + reset
	if quota.CursorQuotaCompleteTiming(canonical) {
		return canonical, false
	}
	if quota.CursorQuotaCompleteLowerBound(canonical) {
		return canonical, true
	}
	return "quota exhausted", true
}

func (Cursor) Classify(_ int, output []byte) model.ErrorClass {
	parts := scanOutputPartsWith(output, "", cursorErrorFields)
	return classifyDiagnosticText(strings.Join(parts, "\n"), nil, func(text string) model.ErrorClass {
		if cursorPolicyRe.MatchString(text) {
			return model.ErrorPermissionDenied
		}
		if authClassRe.MatchString(text) {
			return model.ErrorAuthFailed
		}
		if cursorQuotaDiagnostic(output, parts) != "" {
			return model.ErrorQuotaHit
		}
		for _, field := range parts {
			if cursorThrottle.MatchString(strings.TrimSpace(field)) {
				return model.ErrorTransport
			}
		}
		return ""
	})
}

// CursorQuotaDiagnostic retains trusted quota diagnostics, not an arbitrary
// output tail. More than one trusted line can disagree on the reset.
func CursorQuotaDiagnostic(output []byte) string {
	return cursorQuotaDiagnostic(output, scanOutputPartsWith(output, "", cursorErrorFields))
}

func cursorErrorFields(obj map[string]any) []string {
	for _, key := range []string{"type", "role"} {
		value, _ := stringValue(obj[key])
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "assistant", "tool", "user", "system":
			return nil // content records do not have diagnostic authority
		}
	}
	parts := errorFields(obj)
	selected := errorValueText(obj["error"])
	nested, _ := obj["error"].(map[string]any)
	for _, key := range []string{"message", "msg", "text"} {
		value, _ := stringValue(nested[key])
		value = strings.TrimSpace(value)
		if value != "" && (len(selected) == 0 || value != selected[0]) {
			// Alternative textual fields cannot assert facts that the
			// selected provider error did not. They can qualify timing.
			for _, line := range quota.CursorQuotaEvidenceFields(cursorDiagnosticLineBreaks.Replace(value)) {
				own, other := quota.CursorQuotaPools(line)
				ownTiming, otherTiming := quota.CursorQuotaNamedTimingField(line)
				if own || ownTiming {
					parts = append(parts, quota.CursorQuotaIncludedTimingUnresolved)
				}
				if other || otherTiming {
					parts = append(parts, quota.CursorQuotaOtherTimingUnresolved)
				}
				if (!own && !other && !ownTiming && !otherTiming) || quota.CursorQuotaModelEvidenceField(line) {
					parts = append(parts, quota.CursorQuotaUnresolvedDiagnostic)
				}
			}
		}
	}
	return parts
}

func cursorQuotaDiagnostic(output []byte, trusted []string) string {
	// Harvest's persisted excerpt has a 2000-byte bound. Never leave an
	// apparently precise value by truncating a set of trusted evidence.
	const maxDiagnostic = 1900
	facts := make([]string, 0, 4)
	seen := map[string]bool{}
	size := 0
	confirmedQuota := false
	genericConfirmed, genericRetained := false, false
	unknown := false
	ownPool, otherPool := false, false
	var bounds quota.CursorQuotaTimingBounds
	add := func(line string) {
		o, u := quota.CursorQuotaPools(line)
		ownPool, otherPool = ownPool || o, otherPool || u
		if size > maxDiagnostic || seen[line] {
			return
		}
		size += len(line) + 1
		if size <= maxDiagnostic {
			facts = append(facts, line)
			seen[line] = true
		}
	}
	inspect := func(line string) {
		if line == quota.CursorQuotaUnresolvedDiagnostic {
			unknown = true
			return
		}
		if quota.CursorQuotaAffirmativeAlias(line) {
			// Normalize to affirmative attempted-model evidence; this wording
			// alone proves neither the shared pool nor a reset time.
			add("quota exhausted")
			confirmedQuota, genericConfirmed, genericRetained = true, true, true
			return
		}
		if canonical, unresolved := canonicalCursorQuotaAliasReset(line); canonical != "" {
			bounds.Observe(canonical, false, false)
			add(canonical)
			unknown = unknown || unresolved
			confirmedQuota, genericConfirmed, genericRetained = true, true, true
			return
		}
		if cursorThrottle.MatchString(line) {
			return // a transient throttle is not quota timing context either
		}
		o, u := quota.CursorQuotaPools(line)
		ownTiming, otherTiming := quota.CursorQuotaNamedTimingField(line)
		bare := quota.CursorQuotaBareClaim(line)
		generic := bare || quota.CursorQuotaIndependentClaim(line) || cursorMonthlyQuotaError.MatchString(line)
		genericConfirmed = genericConfirmed || generic
		confirmedQuota = confirmedQuota || generic || o || u
		if bare || quota.CursorQuotaPoolTerminal(line) || bounds.Observe(line, o || ownTiming, u || otherTiming) {
			add(line)
			genericRetained = genericRetained || (generic && quota.CursorQuotaModelEvidenceField(line))
			return
		}
		// Preserve exact, positively identified scope without persisting
		// unsupported content; it can only veto a clock-based release.
		if o {
			add("Cursor Models pool exhausted")
		}
		if u {
			add("Other Models pool exhausted")
		}
		hasTiming := quota.CursorQuotaResetDetail(line)
		if ownTiming || (o && hasTiming) {
			add(quota.CursorQuotaIncludedTimingUnresolved)
		}
		if otherTiming || (u && hasTiming) {
			add(quota.CursorQuotaOtherTimingUnresolved)
		}
		// An unsupported named statement only qualifies its own scope. A
		// field with no attribution, or with independent generic timing in
		// the same unsupported context, cannot be assigned to a single pool.
		unknown = unknown || (!o && !u && !ownTiming && !otherTiming) || (generic && hasTiming)
	}
	for _, field := range trusted {
		for _, line := range quota.CursorQuotaEvidenceFields(cursorDiagnosticLineBreaks.Replace(field)) {
			inspect(line)
		}
	}
	walkNonEchoLines(output, "", func(line string) {
		if (quota.CursorQuotaAffirmativeAlias(line) || cursorMonthlyQuotaError.MatchString(line) || quota.CursorQuotaPoolTerminal(line)) &&
			!quota.CursorQuotaDisowned(line) {
			inspect(line)
		}
	})
	if !confirmedQuota {
		return ""
	}
	if size > maxDiagnostic {
		genericRetained = false
		facts = bounds.OverflowFacts()
		if ownPool {
			facts = append(facts, "Cursor Models pool exhausted")
		}
		if otherPool {
			facts = append(facts, "Other Models pool exhausted")
		}
	} else if unknown {
		facts = append(facts, quota.CursorQuotaUnresolvedDiagnostic)
	}
	if genericConfirmed && !genericRetained && (unknown || size > maxDiagnostic || ownPool || otherPool) {
		// When an independently affirmative generic clause was redacted,
		// preserve its scope without giving the timing marker authority.
		facts = append(facts, "quota exhausted")
	}
	return strings.Join(facts, "\n")
}

func (Cursor) ParseUsage(output []byte) model.Usage {
	return parseUsageAliases(output, usageSourceCursorResult, cursorUsageAliases)
}
