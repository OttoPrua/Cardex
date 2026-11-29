package quota

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// Cursor quota episodes are stored separately from channel-wide health and
// token accounting. A calendar date is evidence for the user, not a timestamp
// at which we can safely try a metered call.
const (
	ResetHoldEvent    = "quota_reset_hold"
	ResetRenewalEvent = "quota_reset_renewed"
)

// CursorQuotaUnresolvedDiagnostic represents unverified timing context without
// persisting raw provider text. It does not establish exhaustion on its own.
const CursorQuotaUnresolvedDiagnostic = "usage limit; reset evidence unresolved"

// Scope-only vetoes carry timing context, not affirmative pool exhaustion.
const (
	CursorQuotaIncludedTimingUnresolved = "Cursor Models reset evidence unresolved"
	CursorQuotaOtherTimingUnresolved    = "Other Models reset evidence unresolved"
)

// CursorQuotaUnscopedFailureDiagnostic is for an independently classified
// quota failure where the trusted capture needed for scope/time is missing.
const CursorQuotaUnscopedFailureDiagnostic = "quota exhausted\n" + CursorQuotaUnresolvedDiagnostic

const (
	cursorModels          = "cursor_models"
	otherModels           = "other_models"
	poolExhaustion        = `(?:pool|usage limit|quota)\s+(?:was\s+|is\s+)?(?:exhausted|reached|depleted)`
	providerLabel         = `(?:(?:ActionRequiredError|error):[ \t]*)?`
	monthlyExhaustionLead = `ActionRequiredError:[ \t]*you(?:'|’)ve hit your usage limit\.?[ \t]*(?:Switch to a different model or set a Spend Limit to continue with [A-Za-z0-9 ._-]{1,80}\.[ \t]*)?`
	cursorResetValueTail  = `resets?[ \t]+(at|on|after|not[ \t]+before|no[ \t]+earlier[ \t]+than)[ \t]+([^\s;]+)$`
	cursorQuotaAliasLabel = `(?:(?:error|ActionRequiredError)[:：][ \t]*)?`
	cursorQuotaAlias429   = `(?:http(?:/\d(?:\.\d)?)?[ \t]+)?429`
)

type ResetHold struct {
	Account    string    `json:"account"`
	Channel    string    `json:"channel"`
	Model      string    `json:"model,omitempty"`
	Pool       string    `json:"pool,omitempty"`
	Reset      time.Time `json:"reset,omitempty"`
	ResetDay   string    `json:"reset_day,omitempty"` // Local calendar day from the provider's explicit timestamp offset.
	Date       string    `json:"date,omitempty"`
	Observed   time.Time `json:"-"`
	Unresolved bool      `json:"unresolved,omitempty"`
	// Unresolved diagnostics retain only bounded constraints, never a
	// release authority or the provider text we derived them from.
	ConstraintReset string `json:"constraint_reset,omitempty"`
	ConstraintDay   string `json:"constraint_day,omitempty"`
	// EpisodeSeed is the durable identity of the first observation in the
	// notice episode, independent of later improvements in reset precision.
	EpisodeSeed string `json:"episode_seed,omitempty"`
	// Projection remembers a prior exact time only as a renewal lower bound.
	// A different or unknown later report must not inherit its expiry.
	knownReset time.Time
	// Keep a prior calendar constraint even after an incompatible later
	// report removes it from the display. It is never expiry authority.
	knownDay string
}

var (
	cursorMonthlyReset      = regexp.MustCompile(`(?i)your usage limits? will reset when your monthly cycle ends on\b[ \t]*`)
	cursorMonthlyLead       = regexp.MustCompile(`(?i)^(?:` + providerLabel + `|(?:Cursor|Other) Models ` + poolExhaustion + `[.;][ \t]*|` + monthlyExhaustionLead + `)$`)
	cursorMonthlyExhaustion = regexp.MustCompile(`(?i)^` + monthlyExhaustionLead + `$`)
	cursorResetTopic        = regexp.MustCompile(`(?i)\breset(?:s|ting)?\b`)
	cursorResetClauseStart  = regexp.MustCompile(`(?i)^(?:(?:no[ \t]+|will[ \t]+(?:not[ \t]+)?|(?:(?:your[ \t]+)?(?:usage limits?|quota|credits)|it)[ \t]+(?:will|may|might)[ \t]+(?:not[ \t]+)?)?reset(?:s|ting)?\b)`)
	cursorMonthValue        = regexp.MustCompile(`^([0-9]{1,2}/[0-9]{1,2}/[0-9]{4}|[0-9]{4}-[0-9]{2}-[0-9]{2})\.?$`)
	// An exact expiry is authorized only by a complete trusted diagnostic
	// field, not by a timestamp extracted from a sentence about resetting.
	cursorResetWithValue  = regexp.MustCompile(`(?i)^` + providerLabel + `(?:(?:quota (?:hit|exceeded|exhausted)|usage limit|(?:Cursor|Other) Models ` + poolExhaustion + `)[ \t]*;[ \t]*)?` + cursorResetValueTail)
	cursorNamedResetValue = regexp.MustCompile(`(?i)^` + providerLabel + `(?:Cursor|Other) Models(?:[ \t]+pool)?[ \t]+` + cursorResetValueTail)
	cursorResetRFC3339    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d{1,9})?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)
	cursorQuotaLine       = regexp.MustCompile(`(?i)usage limits?|quota (?:hit|exceeded|exhausted)|out of (?:usage |)credits`)
	cursorQuotaPrefix     = regexp.MustCompile(`(?i)^` + providerLabel + `(?:quota (?:hit|exceeded|exhausted)|usage limit)[ \t]*;[ \t]*`)
	cursorQuotaBare       = regexp.MustCompile(`(?i)^` + providerLabel + `(?:quota (?:hit|exceeded|exhausted)|usage limit)[.!]?$`)
	cursorQuotaAlias      = regexp.MustCompile(`(?i)^` + cursorQuotaAliasLabel + `(?:` + cursorQuotaAlias429 + `:[ \t]*)?(?:usage limit(?: reached)?|quota (?:hit|exceeded|exhausted)|insufficient (?:quota|credits)|out of (?:credits|usage(?: credits)?|extra usage)|you(?:(?:'|’)ve| have)? hit your (?:(?:daily|weekly|monthly|free|included) )?usage limit|额度(?:不足|已用完)|配额(?:不足|已用尽)|限额(?:不足|已用尽))[.!。！]?$`)
	cursorQuotaRetraction = regexp.MustCompile(`(?i)^(?:not[ \t]+actually[ \t]+exhausted|quota[ \t]+(?:is|was)[ \t]+not[ \t]+(?:actually[ \t]+)?exhausted|not[ \t]+a[ \t]+quota[ \t]+(?:error|exhaustion)|false)[.!]?$`)
	cursorQuotaExample    = regexp.MustCompile(`(?i)^(?:this|that|the[ \t]+(?:(?:previous|preceding)[ \t]+)?(?:claim|message|error|diagnostic))[ \t]+(?:is|was)[ \t]+(?:(?:only|just)[ \t]+)?(?:an?[ \t]+)?(?:example|sample|hypothetical|quotation|quoted)[.!]?$`)
	cursorQuotaSentence   = regexp.MustCompile(`[.!?][ \t]+`)
	cursorResetExample    = regexp.MustCompile(`(?i)\b(?:(?:in|as|for)[ \t]+(?:this|the|an?)[ \t]+(?:example|sample|quotation)|(?:is|was)[ \t]+(?:only[ \t]+)?(?:an?[ \t]+)?(?:example|hypothetical|quoted))\b`)
	cursorPoolAssertion   = regexp.MustCompile(`(?i)^` + providerLabel + `(Cursor|Other) Models ` + poolExhaustion + `[.!]?$`)
	cursorPoolTopic       = regexp.MustCompile(`(?i)\b(?:Cursor|Other) Models\b`)
	cursorPoolDivider     = regexp.MustCompile(`;|\.[ \t]+`)
	cursorNamedTiming     = regexp.MustCompile(`(?i)^` + providerLabel + `(Cursor|Other) Models(?:[ \t]+pool)?[ \t]+reset(?:s|ting)?\b`)
)

func cursorAccount(ch model.Channel) string {
	if ch.SourceGroup != "" {
		return "group:" + ch.SourceGroup
	}
	return "channel:" + ch.ID
}

// CursorQuotaPools recognizes explicit named-pool exhaustion on diagnostic
// text already accepted by the runner. Incidental mentions in a message do
// not acquire authority to pause an account pool.
func CursorQuotaPools(diagnostic string) (own, other bool) {
	cursorQuotaFields(diagnostic, func(part string) {
		if prefix := cursorQuotaPrefix.FindStringIndex(part); prefix != nil {
			part = part[prefix[1]:]
		}
		var fieldOwn, fieldOther bool
		for _, clause := range cursorPoolDivider.Split(part, -1) {
			clause = strings.TrimSpace(clause)
			match := cursorPoolAssertion.FindStringSubmatch(clause)
			if match == nil {
				// A separate, explicit reset topic adds timing evidence but
				// no pool claim. Other suffixes are not supported assertions.
				if (fieldOwn || fieldOther) && !cursorPoolTopic.MatchString(clause) && CursorQuotaResetDetail(clause) {
					continue
				}
				fieldOwn, fieldOther = false, false
				break
			}
			fieldOwn = fieldOwn || strings.EqualFold(match[1], "Cursor")
			fieldOther = fieldOther || strings.EqualFold(match[1], "Other")
		}
		own, other = own || fieldOwn, other || fieldOther
	})
	return own, other
}

// CursorQuotaDisowned rejects an entire quoted/retracted/example field
// before any contained clause can acquire exhaustion or timing authority.
func CursorQuotaDisowned(field string) bool {
	field = strings.TrimSpace(field)
	for _, pair := range [...][2]string{{"\"", "\""}, {"'", "'"}, {"`", "`"}, {"“", "”"}, {"‘", "’"}} {
		if len(field) > len(pair[0])+len(pair[1]) && strings.HasPrefix(field, pair[0]) && strings.HasSuffix(field, pair[1]) {
			return true
		}
	}
	for clause := range strings.SplitSeq(field, ";") {
		clause = strings.TrimSpace(clause)
		for _, sentence := range cursorQuotaSentence.Split(clause, -1) {
			sentence = strings.TrimSpace(sentence)
			if cursorQuotaRetraction.MatchString(sentence) || cursorQuotaExample.MatchString(sentence) {
				return true
			}
		}
		if cursorResetExample.MatchString(clause) {
			own, other := CursorQuotaNamedTimingField(clause)
			month := cursorMonthlyReset.FindStringIndex(clause)
			if own || other || CursorQuotaResetClause(clause) ||
				(month != nil && cursorMonthlyLead.MatchString(clause[:month[0]])) {
				return true
			}
		}
	}
	return false
}

type cursorQuotaAtomKind uint8

const (
	cursorQuotaPoolClaim cursorQuotaAtomKind = iota + 1
	cursorQuotaModelClaim
	cursorQuotaScopedClock
	cursorQuotaDirectClock
)

type cursorQuotaAtom struct {
	kind       cursorQuotaAtomKind
	text, pool string
}

func parseCursorQuotaAtom(text string) cursorQuotaAtom {
	text = strings.TrimSpace(text)
	if claim := cursorPoolAssertion.FindStringSubmatch(text); claim != nil {
		pool := cursorModels
		if strings.EqualFold(claim[1], "Other") {
			pool = otherModels
		}
		return cursorQuotaAtom{kind: cursorQuotaPoolClaim, text: text, pool: pool}
	}
	if CursorQuotaAffirmativeAlias(text) {
		return cursorQuotaAtom{kind: cursorQuotaModelClaim, text: "quota exhausted"}
	}
	if own, other := CursorQuotaNamedTimingField(text); own || other {
		pool := cursorModels
		if other {
			pool = otherModels
		}
		return cursorQuotaAtom{kind: cursorQuotaScopedClock, text: text, pool: pool}
	}
	if CursorQuotaResetClause(text) {
		return cursorQuotaAtom{kind: cursorQuotaDirectClock, text: text}
	}
	return cursorQuotaAtom{}
}

func cursorQuotaOwnedClock(pool, clock string, explicitPeer bool) string {
	timing, valid := parseCursorResetTiming(clock)
	if !valid && explicitPeer {
		// Unlike a validated direct clock, an unsupported clause beside
		// explicitly named timing has no reliable pool attribution.
		return clock
	}
	prefix, unresolved := "Cursor Models pool ", CursorQuotaIncludedTimingUnresolved
	if pool == otherModels {
		prefix, unresolved = "Other Models pool ", CursorQuotaOtherTimingUnresolved
	}
	if valid {
		if cursorResetWithValue.MatchString(clock) {
			return prefix + clock // preserve explicit zone and comparison operator
		}
		if timing.date != "" {
			return prefix + "reset on " + timing.date
		}
	}
	return unresolved
}

// CursorQuotaEvidenceFields splits only compounds of recognized quota
// claims and direct reset clauses. A leading pool claim can own following
// direct clocks only when every named atom agrees on its scope. Arbitrary
// prose, a competing scope, or a separate model claim cannot supply ownership.
func CursorQuotaEvidenceFields(field string) []string {
	field = strings.TrimSpace(field)
	if field == "" || CursorQuotaDisowned(field) {
		return nil
	}
	if CursorQuotaAffirmativeAlias(field) {
		return []string{"quota exhausted"}
	}
	whole := []string{field}
	if !strings.Contains(field, ";") {
		return whole
	}
	parts := strings.Split(field, ";")
	atoms := make([]cursorQuotaAtom, len(parts))
	var owner string
	namedTiming, namedClaim, claims, directClocks := false, false, 0, 0
	for i, part := range parts {
		atom := parseCursorQuotaAtom(part)
		atoms[i] = atom
		switch atom.kind {
		case cursorQuotaPoolClaim:
			namedClaim = true
			claims++
			if i == 0 {
				owner = atom.pool
			} else if atom.pool != owner {
				owner = ""
			}
		case cursorQuotaModelClaim:
			claims++
			owner = ""
		case cursorQuotaScopedClock:
			namedTiming = true
			if atom.pool != owner {
				owner = ""
			}
		case cursorQuotaDirectClock:
			directClocks++
			if cursorPoolTopic.MatchString(atom.text) {
				owner = "" // an unnamed clause with a pool mention is not attributable
			}
		default:
			return whole
		}
	}
	if !(namedTiming || claims > 1 || directClocks > 1 || (namedClaim && owner == "" && directClocks > 0)) {
		// Retain the existing one-claim/one-direct-clock wire grammar.
		return whole
	}
	for i, atom := range atoms {
		parts[i] = atom.text
		if owner != "" && atom.kind == cursorQuotaDirectClock {
			parts[i] = cursorQuotaOwnedClock(owner, atom.text, namedTiming)
		}
	}
	return parts
}

func cursorQuotaFields(diagnostic string, consume func(string)) {
	for line := range strings.SplitSeq(diagnostic, "\n") {
		for _, field := range CursorQuotaEvidenceFields(line) {
			consume(field)
		}
	}
}

// CursorQuotaPoolTerminal is stricter for an unstructured standalone line.
func CursorQuotaPoolTerminal(line string) bool { return cursorPoolAssertion.MatchString(line) }

// CursorQuotaNamedTimingField identifies timing context explicitly about
// one named pool. This context cannot affirm exhaustion on its own.
func CursorQuotaNamedTimingField(line string) (own, other bool) {
	line = strings.TrimSpace(line)
	match := cursorNamedTiming.FindStringSubmatchIndex(line)
	if match == nil || cursorPoolTopic.MatchString(line[match[1]:]) {
		return false, false // no explicit unique scope
	}
	name := line[match[2]:match[3]]
	return strings.EqualFold(name, "Cursor"), strings.EqualFold(name, "Other")
}

// CursorQuotaGenericField allows an independent generic exhaustion claim,
// but prevents a pool assertion or quotation from being misread by the
// legacy substring-based generic quota recognizer.
func CursorQuotaGenericField(line string) bool {
	return !cursorPoolTopic.MatchString(line) || cursorQuotaPrefix.MatchString(strings.TrimSpace(line))
}

// CursorQuotaIndependentClaim recognizes a standalone generic exhaustion
// assertion or the first complete assertion in a composite diagnostic.
func CursorQuotaIndependentClaim(line string) bool {
	line = strings.TrimSpace(line)
	return !CursorQuotaDisowned(line) && (cursorQuotaBare.MatchString(line) || cursorQuotaPrefix.MatchString(line))
}

// CursorQuotaBareClaim identifies a completely recognized generic field, not
// a complete first clause followed by unsupported context.
func CursorQuotaBareClaim(line string) bool {
	return cursorQuotaBare.MatchString(strings.TrimSpace(line))
}

// CursorQuotaAffirmativeAlias is the shared whole-field vocabulary for an
// attempted-model claim. It never proves a named pool or an expiry.
func CursorQuotaAffirmativeAlias(line string) bool {
	return cursorQuotaAlias.MatchString(strings.TrimSpace(line))
}

// CursorQuotaModelEvidenceField recognizes affirmative model exhaustion,
// independent of calendar information or a named pool. The active terminal
// format explicitly says the user hit the limit before announcing a date.
func CursorQuotaModelEvidenceField(field string) bool {
	field = strings.TrimSpace(field)
	if field == CursorQuotaUnresolvedDiagnostic {
		return false
	}
	if CursorQuotaIndependentClaim(field) {
		return true
	}
	month := cursorMonthlyReset.FindStringIndex(field)
	return month != nil && cursorMonthlyExhaustion.MatchString(field[:month[0]])
}

func cursorQuotaLegacyModelEvidenceField(field string) bool {
	if strings.TrimSpace(field) == CursorQuotaUnresolvedDiagnostic {
		return false
	}
	if CursorQuotaModelEvidenceField(field) {
		return true
	}
	own, other := CursorQuotaPools(field)
	return !own && !other && CursorQuotaGenericField(field) &&
		(cursorQuotaLine.MatchString(field) || cursorMonthlyReset.MatchString(field))
}

// CursorQuotaResetDetail retains all reset-bearing fields from trusted
// diagnostics. The reset grammar accepts complete positive assertions only;
// all other reset context (including no, unknown, or canceled) vetoes timing.
// A reset topic alone never establishes quota exhaustion.
func CursorQuotaResetDetail(line string) bool {
	return cursorResetTopic.MatchString(line)
}

// CursorQuotaResetClause recognizes a direct reset-topic clause rather than
// a mention of resetting later in otherwise unrelated text.
func CursorQuotaResetClause(clause string) bool {
	return cursorResetClauseStart.MatchString(strings.TrimSpace(clause))
}

type cursorResetTiming struct {
	date, day string
	exact     time.Time
	lower     bool
}

func parseCursorResetTiming(field string) (cursorResetTiming, bool) {
	field = strings.TrimSpace(field)
	if month := cursorMonthlyReset.FindStringIndex(field); month != nil {
		date := cursorMonthValue.FindStringSubmatch(field[month[1]:])
		if date == nil || !cursorMonthlyLead.MatchString(field[:month[0]]) {
			return cursorResetTiming{}, false
		}
		d := parseCursorResetDate(date[1])
		return cursorResetTiming{date: d}, d != ""
	}
	value := cursorResetWithValue.FindStringSubmatch(field)
	if value == nil {
		value = cursorNamedResetValue.FindStringSubmatch(field)
	}
	if value == nil {
		return cursorResetTiming{}, false
	}
	token := strings.TrimSuffix(value[2], ".")
	at := strings.EqualFold(value[1], "at")
	lower := !at && !strings.EqualFold(value[1], "on")
	strict := strings.EqualFold(value[1], "after")
	if len(token) == len("2006-01-02") {
		date := parseCursorResetDate(token)
		if strict && date != "" {
			d, _ := time.Parse(time.DateOnly, date)
			next := d.AddDate(0, 0, 1)
			if next.Year() > 9999 {
				return cursorResetTiming{}, false
			}
			date = next.Format(time.DateOnly)
		}
		return cursorResetTiming{date: date, lower: lower}, date != ""
	}
	if (!at && !lower) || !cursorResetRFC3339.MatchString(token) {
		return cursorResetTiming{}, false
	}
	exact, err := time.Parse(time.RFC3339Nano, token)
	if err != nil {
		return cursorResetTiming{}, false
	}
	day := exact.Format("2006-01-02")
	if strings.HasSuffix(token, "-00:00") {
		// RFC3339 -00:00 identifies the instant, but not the provider's
		// local offset for matching a calendar date.
		day = ""
	}
	exact = exact.UTC()
	if strict {
		// Encode an exclusive lower bound as the earliest compatible
		// Go instant. The existing persisted/overflow field is inclusive.
		exact = exact.Add(time.Nanosecond)
	}
	if exact.Year() < 0 || exact.Year() > 9999 {
		return cursorResetTiming{}, false
	}
	return cursorResetTiming{day: day, exact: exact, lower: lower}, true
}

func CursorQuotaCompleteTiming(field string) bool {
	timing, ok := parseCursorResetTiming(field)
	return ok && !timing.lower
}

// CursorQuotaCompleteLowerBound recognizes numeric constraints that cannot
// authorize release, even when they are the only supported timing.
func CursorQuotaCompleteLowerBound(field string) bool {
	timing, ok := parseCursorResetTiming(field)
	return ok && timing.lower
}

// CursorQuotaTimingBounds retains at most one exact and one calendar bound
// per scope from complete trusted timing statements. It stores no raw fields.
type CursorQuotaTimingBounds struct{ scopes [3]cursorResetTiming }

func (b *CursorQuotaTimingBounds) Observe(field string, own, other bool) bool {
	timing, ok := parseCursorResetTiming(field)
	if !ok || (own && other) {
		return false
	}
	scope := 0
	if own {
		scope = 1
	} else if other {
		scope = 2
	}
	bound := &b.scopes[scope]
	if timing.exact.After(bound.exact) {
		bound.exact = timing.exact
	}
	bound.date = max(bound.date, timing.date)
	return true
}

// OverflowFacts reconstructs only bounded canonical times and their scopes,
// alongside a marker preventing any of them from being expiry authority.
func (b CursorQuotaTimingBounds) OverflowFacts() []string {
	out := []string{CursorQuotaUnresolvedDiagnostic}
	for i, prefix := range []string{"", "Cursor Models pool ", "Other Models pool "} {
		bound := b.scopes[i]
		if !bound.exact.IsZero() {
			out = append(out, prefix+"reset not before "+bound.exact.UTC().Format(time.RFC3339Nano))
		}
		if bound.date != "" {
			out = append(out, prefix+"reset not before "+bound.date)
		}
	}
	return out
}

// ObserveCursorReset returns the first proven hold, not necessarily a hold
// on the attempted route when only another scope is explicitly named.
func ObserveCursorReset(ch model.Channel, modelName, diagnostic string) (ResetHold, bool) {
	holds := ObserveCursorResets(ch, modelName, diagnostic)
	if len(holds) == 0 {
		return ResetHold{}, false
	}
	return holds[0], true
}

// A model's exact time may coexist with a compatible lower bound on its
// pool. Pool evidence never supplies a model expiry or a model constraint.
func cursorModelClockConflicts(reset time.Time, poolContext []cursorResetTiming) bool {
	for _, timing := range poolContext {
		if reset.IsZero() {
			return true // pool timing never supplies a model clock
		}
		if !timing.lower {
			// A separate definite pool clock is compatible only at the
			// same instant. Neither its time nor its local day transfer.
			if !reset.Equal(timing.exact) {
				return true
			}
			continue
		}
		if timing.date != "" {
			// No offset is known for that date; only an instant after the
			// whole possible civil day is unambiguously compatible.
			end, ok := cursorCalendarUpperBound(timing.date)
			if !ok || reset.Before(end) {
				return true
			}
		} else if reset.Before(timing.exact) {
			return true
		}
	}
	return false
}

// A named pool needs its own authoritative exact clock. Mixed generic clocks
// can agree with it, but may not supply a clock to any scope or override a
// conflicting, lower-bound-only, or calendar-only observation.
func cursorExactClocksAgree(reset time.Time, unscoped []cursorResetTiming) bool {
	if reset.IsZero() {
		return false
	}
	for _, timing := range unscoped {
		if timing.lower || !timing.exact.Equal(reset) {
			return false
		}
	}
	return true
}

func foldCursorTimings(h ResetHold, facts, poolContext []cursorResetTiming, veto bool) ResetHold {
	dayConflict, sawExact := false, false
	var latest time.Time
	var latestDay string
	for _, timing := range facts {
		veto = veto || timing.lower
		if timing.date != "" {
			h.Unresolved = h.Unresolved || (h.Date != "" && h.Date != timing.date)
			h.Date = timing.date
			latestDay = max(latestDay, timing.date)
			continue
		}
		if timing.exact.After(latest) {
			latest = timing.exact
		}
		if !h.Reset.IsZero() && !h.Reset.Equal(timing.exact) {
			h.Unresolved = true
		}
		if sawExact && h.ResetDay != timing.day {
			dayConflict = true
		}
		h.Reset, h.ResetDay = timing.exact, timing.day
		sawExact = true
	}
	if dayConflict {
		// Equal instants can have different calendar dates in two offsets.
		// The expiry remains exact, but there is no reliable dedup date.
		h.ResetDay = ""
	}
	if veto || h.Unresolved || (h.Date != "" && !h.Reset.IsZero() && h.ResetDay != h.Date) ||
		cursorModelClockConflicts(h.Reset, poolContext) {
		h.markUnresolved()
		if !latest.IsZero() {
			h.ConstraintReset = latest.UTC().Format(time.RFC3339Nano)
		}
		h.ConstraintDay = latestDay
	}
	return h
}

// ObserveCursorResets keeps affirmative scopes separate. A clear timing fact
// in a named field applies only to that pool. Unknown context, or timing
// without scope in a named diagnostic, cannot authorize any measured expiry.
func ObserveCursorResets(ch model.Channel, modelName, diagnostic string) []ResetHold {
	if ch.Runner != model.RunnerCursor || ch.ID == "" || modelName == "" {
		return nil
	}
	return observeCursorResets(ch.ID, cursorAccount(ch), modelName, diagnostic)
}

func observeCursorResets(channel, account, modelName, diagnostic string) []ResetHold {
	named := map[string]bool{}
	poolVeto := map[string]bool{}
	times := map[string][]cursorResetTiming{}
	generic, legacyGeneric, veto := false, false, false
	cursorQuotaFields(diagnostic, func(field string) {
		if strings.TrimSpace(field) == CursorQuotaUnresolvedDiagnostic {
			veto = true
			return // never an affirmative generic/model claim
		}
		own, other := CursorQuotaPools(field)
		if own {
			named[cursorModels] = true
		}
		if other {
			named[otherModels] = true
		}
		genericField := CursorQuotaModelEvidenceField(field)
		generic = generic || genericField
		legacyGeneric = legacyGeneric || cursorQuotaLegacyModelEvidenceField(field)
		if !CursorQuotaResetDetail(field) {
			return
		}
		timing, ok := parseCursorResetTiming(field)
		ownTiming, otherTiming := CursorQuotaNamedTimingField(field)
		if !ok || (own && other) {
			if own || ownTiming {
				poolVeto[cursorModels] = true
			}
			if other || otherTiming {
				poolVeto[otherModels] = true
			}
			veto = veto || genericField || (!own && !other && !ownTiming && !otherTiming)
			return
		}
		scope := ""
		if own || ownTiming {
			scope = cursorModels
		} else if other || otherTiming {
			scope = otherModels
		}
		times[scope] = append(times[scope], timing)
	})
	unscopedWithNamed := len(named) != 0 && len(times[""]) != 0
	base := ResetHold{Account: account, Channel: channel}
	var out []ResetHold
	addPool := func(pool string) {
		h := base
		h.Pool = pool
		projected := foldCursorTimings(h, times[pool], nil, veto || poolVeto[pool])
		if unscopedWithNamed && !projected.Unresolved && !cursorExactClocksAgree(projected.Reset, times[""]) {
			projected = foldCursorTimings(h, times[pool], nil, true)
		}
		out = append(out, projected)
	}
	attemptedPool := cursorModelPool(modelName)
	if named[attemptedPool] {
		addPool(attemptedPool)
	} else if generic || (len(named) == 0 && legacyGeneric) {
		modelHold := base
		modelHold.Model = modelName
		var poolContext []cursorResetTiming
		if attemptedPool != "" {
			poolContext = times[attemptedPool]
		}
		out = append(out, foldCursorTimings(modelHold, times[""], poolContext, veto || unscopedWithNamed || poolVeto[attemptedPool]))
	}
	for _, pool := range []string{cursorModels, otherModels} {
		if named[pool] && pool != attemptedPool {
			addPool(pool)
		}
	}
	return out
}

// CoversModel reports whether this scope protects the specified attempted
// model on the already validated Cursor account.
func (h ResetHold) CoversModel(name string) bool {
	if h.Pool != "" {
		return cursorModelPool(name) == h.Pool
	}
	return h.Model != "" && h.Model == name
}

func (h *ResetHold) markUnresolved() {
	h.Unresolved, h.Date, h.Reset, h.ResetDay = true, "", time.Time{}, ""
}

func parseCursorResetDate(s string) string {
	format := "2006-01-02"
	if strings.Contains(s, "/") {
		// The observed message has an unambiguous month/day because its day
		// exceeds 12. Do not infer day/month for another localized rendering.
		fields := strings.Split(s, "/")
		day, _ := strconv.Atoi(fields[1])
		if day <= 12 && fields[0] != fields[1] {
			return ""
		}
		format = "1/2/2006"
	}
	if d, err := time.Parse(format, s); err == nil {
		return d.Format("2006-01-02")
	}
	return ""
}

func cursorModelPool(name string) string {
	name = strings.TrimPrefix(strings.ToLower(name), "cursor-")
	for _, own := range []string{"grok-4.5", "grok-4.6", "grok-4.7", "composer-2.5"} {
		if name == own || strings.HasPrefix(name, own+"-") {
			return cursorModels
		}
	}
	for _, thirdParty := range []string{"gemini-", "claude-", "gpt-", "muse-"} {
		if strings.HasPrefix(name, thirdParty) {
			return otherModels
		}
	}
	return ""
}

func (h ResetHold) scope() string {
	if h.Pool != "" {
		return h.Account + "\x00pool\x00" + h.Pool
	}
	return h.Account + "\x00model\x00" + h.Model
}

func (h ResetHold) eventValid() bool {
	return h.Account != "" && h.Channel != "" &&
		((h.Model != "" && h.Pool == "") || (h.Model == "" && (h.Pool == cursorModels || h.Pool == otherModels)))
}

// SameEpisode suppresses a repeat report or a finer reset time for an
// already announced window. Unknown time is never itself enough to release it.
func (h ResetHold) SameEpisode(prior ResetHold, observed time.Time) bool {
	if prior.scope() != h.scope() {
		return false
	}
	if !prior.Observed.IsZero() && observed.Equal(prior.Observed) {
		return true
	}
	if !prior.Reset.IsZero() {
		// A conflicting report before a proven expiry is not a new cycle.
		// After real expiry, another exhaustion is a new episode even when
		// the provider repeats the old (now stale) timestamp or date.
		return observed.Before(prior.Reset)
	}
	// Inexact evidence (even two different calendar values) cannot prove
	// rollover. A verified imported renewal removes the old hold separately.
	return true
}

func (h ResetHold) EventID() string {
	episode := h.Date
	if episode == "" && !h.Reset.IsZero() {
		episode = h.Reset.Format(time.RFC3339Nano)
	}
	digest := sha256.Sum256([]byte(h.scope() + "\x00" + episode))
	return "quota-" + hex.EncodeToString(digest[:])
}

// NoticeID binds a local claim to its durable first observation, not to a
// reset date which may be absent in several distinct episodes.
func (h ResetHold) NoticeID() string {
	digest := sha256.Sum256([]byte(h.scope() + "\x00notice\x00" + h.EpisodeSeed))
	return "quota-" + hex.EncodeToString(digest[:])
}

// ObservationID makes one harvested attempt idempotent independently for
// each proven scope, including concurrent pool facts in the same error.
func (h ResetHold) ObservationID(attemptID string) string {
	digest := sha256.Sum256([]byte(h.scope() + "\x00observation\x00" + attemptID))
	return "quota-observation-" + hex.EncodeToString(digest[:])
}

// NoticeText is generated from normalized evidence; never echo provider
// diagnostics, which may contain private data.
func (h ResetHold) NoticeText() string {
	text := h.WaitText()
	if h.Unresolved {
		return text + "; reset unverified (conflicting or incomplete evidence)"
	}
	if !h.Reset.IsZero() {
		return text + "; reset at " + h.Reset.Format(time.RFC3339Nano)
	}
	if h.Date != "" {
		return text + "; reported reset date " + h.Date + "; exact reset time unverified"
	}
	return text + "; reset unverified"
}

// WaitText stays true when the card's cached reason outlives a reset claim.
// Current timing is rendered from the shared hold for active notices only.
func (h ResetHold) WaitText() string {
	target := h.Model
	if h.Pool != "" {
		target = h.Pool
	}
	return "Cursor quota paused: " + h.Channel + "/" + target
}

// ResetHolds projects the newest evidence per scope. The event list may have
// several scopes for one account (for example, a pool and an unrelated bucket).
type ResetHolds map[string]ResetHold

func CursorResetHolds(events []model.Event, now time.Time) ResetHolds {
	out := cursorResetObservations(events)
	cursorResetApplyRenewals(out, events, now)
	return out
}

type cursorResetObservation struct {
	id   string
	time time.Time
	hold ResetHold
}

// mergeCursorResetObservations keeps each dimension of a simultaneous batch
// until corroboration is known. No ordering can erase a supplied date.
func mergeCursorResetObservations(batch []cursorResetObservation) ResetHold {
	h := batch[0].hold
	h.Date, h.Reset, h.ResetDay = "", time.Time{}, ""
	h.Observed = batch[0].time
	mixedLocalDay := false
	for _, row := range batch {
		r := row.hold
		h.Unresolved = h.Unresolved || r.Unresolved
		if r.Unresolved {
			if bound, err := time.Parse(time.RFC3339Nano, r.ConstraintReset); err == nil && bound.After(h.knownReset) {
				h.knownReset = bound
			}
			if _, ok := cursorCalendarUpperBound(r.ConstraintDay); ok {
				h.knownDay = max(h.knownDay, r.ConstraintDay)
			}
		}
		if r.Date != "" {
			h.Unresolved = h.Unresolved || (h.Date != "" && h.Date != r.Date)
			h.Date = r.Date
			h.knownDay = max(h.knownDay, r.Date)
		}
		if r.Reset.IsZero() {
			continue
		}
		if r.Reset.After(h.knownReset) {
			h.knownReset = r.Reset
		}
		if h.Reset.IsZero() {
			h.Reset, h.ResetDay = r.Reset, r.ResetDay
		} else {
			h.Unresolved = h.Unresolved || !h.Reset.Equal(r.Reset)
			mixedLocalDay = mixedLocalDay || h.ResetDay != r.ResetDay
		}
	}
	if !h.Reset.IsZero() && h.Date != "" && (mixedLocalDay || h.ResetDay != h.Date) {
		h.Unresolved = true
	}
	if h.Unresolved {
		h.markUnresolved()
	} else if mixedLocalDay {
		h.ResetDay = "" // exact instant only; no common calendar day
	}
	return h
}

func cursorResetObservations(events []model.Event) ResetHolds {
	rows := map[string][]cursorResetObservation{}
	for _, e := range events {
		var h ResetHold
		if e.Type != ResetHoldEvent || json.Unmarshal(e.Data, &h) != nil || !h.eventValid() {
			continue
		}
		key := h.scope()
		rows[key] = append(rows[key], cursorResetObservation{id: e.ID, time: e.TS, hold: h})
	}
	out := ResetHolds{}
	for key, observations := range rows {
		sort.SliceStable(observations, func(i, j int) bool {
			a, b := observations[i], observations[j]
			if a.time.Equal(b.time) {
				return a.id < b.id // display metadata only; batch proof is order independent
			}
			return a.time.Before(b.time)
		})
		var previous ResetHold
		for first := 0; first < len(observations); {
			end := first + 1
			for end < len(observations) && observations[first].time.Equal(observations[end].time) {
				end++
			}
			h := mergeCursorResetObservations(observations[first:end])
			first = end
			previous = advanceCursorResetObservation(previous, h)
		}
		out[key] = previous
	}
	return out
}

func advanceCursorResetObservation(previous, h ResetHold) ResetHold {
	if bound := previous.knownReset; h.Observed.Before(bound) {
		if previous.EpisodeSeed != "" {
			h.EpisodeSeed = previous.EpisodeSeed
		}
		if !h.Reset.IsZero() && h.Reset.Before(bound) {
			// Continue holding rather than trust a shorter time asserted
			// while the previous exact observation was still in force.
			h.markUnresolved()
		}
	}
	if previous.knownReset.After(h.knownReset) {
		h.knownReset = previous.knownReset
	}
	livePrevious := previous.Reset.IsZero() || h.Observed.Before(previous.Reset)
	if livePrevious && previous.knownDay != "" {
		h.knownDay = max(h.knownDay, previous.knownDay)
		if h.Date != "" && h.Date < previous.knownDay {
			h.markUnresolved()
		}
		if previous.Reset.IsZero() && !h.Reset.IsZero() && h.ResetDay != previous.knownDay {
			// A new exact value must either corroborate the local date or
			// not release before every possible instant of the known date.
			// This comparison bound is not itself a reset or a new episode.
			if boundary, ok := cursorCalendarUpperBound(previous.knownDay); !ok || h.Reset.Before(boundary) {
				h.markUnresolved()
			}
		}
	}
	if previous.Unresolved && !h.Reset.After(h.Observed) {
		// Only newer coherent, future exact evidence resolves a conflict.
		h.markUnresolved()
	}
	explicitReset := !h.Reset.IsZero()
	if explicitReset && !h.Reset.After(h.Observed) {
		// Exhaustion reported at or after a reset is not proof of availability.
		h.Reset = time.Time{}
	}
	if !explicitReset && h.Date != "" && h.Date == previous.ResetDay && h.Observed.Before(previous.Reset) {
		h.Reset, h.ResetDay = previous.Reset, previous.ResetDay
	} else if h.Date == "" && !h.Reset.IsZero() && h.ResetDay == previous.Date {
		h.Date = previous.Date
	} else if livePrevious && h.Date == "" && !h.Reset.IsZero() && h.ResetDay == previous.knownDay {
		h.Date = previous.knownDay
	}
	return h
}

func cursorResetApplyRenewals(out ResetHolds, events []model.Event, now time.Time) {
	for _, e := range events {
		var r resetRenewal
		if e.Type != ResetRenewalEvent || json.Unmarshal(e.Data, &r) != nil {
			continue
		}
		if now.IsZero() || e.TS.IsZero() || e.TS.After(now) || r.CapturedAt.After(e.TS) {
			continue
		}
		h, ok := out[r.Scope]
		if ok && r.Episode == h.EventID() && h.renewalFits(r.CapturedAt, r.NextReset) {
			delete(out, r.Scope)
		}
	}
}

func (s ResetHolds) For(ch model.Channel, modelName string, now time.Time) (ResetHold, bool) {
	if ch.Runner != model.RunnerCursor || modelName == "" {
		return ResetHold{}, false
	}
	account := cursorAccount(ch)
	keys := []string{(ResetHold{Account: account, Model: modelName}).scope()}
	if pool := cursorModelPool(modelName); pool != "" {
		keys = append(keys, (ResetHold{Account: account, Pool: pool}).scope())
	}
	for _, key := range keys {
		if h, found := s[key]; found && (h.Reset.IsZero() || now.Before(h.Reset)) {
			return h, true
		}
	}
	return ResetHold{}, false
}

type ResetNoticeAction string

const (
	ResetNoticeUnproven   ResetNoticeAction = ""
	ResetNoticeDeliver    ResetNoticeAction = "deliver"
	ResetNoticeExpired    ResetNoticeAction = "expired"
	ResetNoticeSuperseded ResetNoticeAction = "superseded"
	ResetNoticeRenewed    ResetNoticeAction = "renewed"
)

// ResetNoticeView distinguishes an absent or unverifiable record from a
// verified terminal state. Only the latter can retire a pending notice.
type ResetNoticeView struct {
	latest ResetHolds
	active ResetHolds
}

func CursorResetNoticeView(events []model.Event, now time.Time) ResetNoticeView {
	latest := cursorResetObservations(events)
	active := maps.Clone(latest)
	cursorResetApplyRenewals(active, events, now)
	return ResetNoticeView{latest: latest, active: active}
}

func (s ResetNoticeView) Assess(h ResetHold, now time.Time) (ResetHold, ResetNoticeAction) {
	if !h.eventValid() || h.Observed.IsZero() {
		return ResetHold{}, ResetNoticeUnproven
	}
	key := h.scope()
	current, ok := s.latest[key]
	if !ok || current.Observed.Before(h.Observed) || current.Observed.After(now) {
		return ResetHold{}, ResetNoticeUnproven
	}
	if current.EpisodeSeed != "" && h.EpisodeSeed != "" {
		if current.EpisodeSeed != h.EpisodeSeed {
			if current.Observed.After(h.Observed) {
				return current, ResetNoticeSuperseded
			}
			return ResetHold{}, ResetNoticeUnproven
		}
	} else if !current.SameEpisode(h, current.Observed) {
		return ResetHold{}, ResetNoticeUnproven
	}
	if _, active := s.active[key]; !active {
		return current, ResetNoticeRenewed
	}
	if !current.Reset.IsZero() && !now.Before(current.Reset) {
		return current, ResetNoticeExpired
	}
	return current, ResetNoticeDeliver
}

type RemainingView interface {
	Remaining(context.Context, string) (Estimate, error)
}

// ScopedView preserves channel estimates and exposes independent quota holds to
// routing. No endpoint is queried to construct or use the view.
type ScopedView struct {
	RemainingView
	Holds ResetHolds
}

func (v ScopedView) ModelQuotaHold(ch model.Channel, name string, now time.Time) (ResetHold, bool) {
	return v.Holds.For(ch, name, now)
}

type resetRenewal struct {
	Scope      string    `json:"scope"`
	Episode    string    `json:"episode"`
	CapturedAt time.Time `json:"captured_at"`
	NextReset  time.Time `json:"next_reset"`
}

func cursorCalendarUpperBound(date string) (time.Time, bool) {
	day, err := time.Parse("2006-01-02", date)
	return day.Add(48 * time.Hour), err == nil
}

func (h ResetHold) renewalFits(captured, nextReset time.Time) bool {
	if h.Unresolved || !captured.After(h.Observed) || !nextReset.After(captured) {
		return false
	}
	bound := h.Reset
	if bound.IsZero() {
		day, err := time.Parse("2006-01-02", h.Date)
		if err != nil {
			// No date or exact timing means we cannot identify the old
			// window. A positive balance alone is never rollover evidence.
			return false
		}
		if h.Observed.After(day.Add(-24 * time.Hour)) {
			// With no known offset, the claimed calendar reset might already
			// have happened when exhaustion was observed. The old date and a
			// later positive snapshot cannot establish which cycle exhausted.
			return false
		}
		// The time zone of a reported calendar date is unknown. Its whole
		// civil day must have ended even for the most negative possible
		// RFC3339 offset (strictly less than 24 hours). Use a comparison
		// bound, not a guessed expiry or either snapshot's presentation zone.
		bound, _ = cursorCalendarUpperBound(h.Date)
	}
	if h.knownReset.After(bound) {
		bound = h.knownReset
	}
	return !captured.Before(bound)
}

// CursorResetRenewals consumes an explicitly imported offline snapshot. A
// generic total, authentication health, the third-party pool balance, or a
// window that has not demonstrably rolled over cannot clear a hold. Model
// scope requires the exact model label, not an account-wide remaining amount.
func CursorResetRenewals(ch model.Channel, s Subscription, events []model.Event, now time.Time) []model.Event {
	if ch.Runner != model.RunnerCursor || s.Provider != "cursor" || s.Source != "web" || s.State != "known" ||
		s.CapturedAt.After(now) || !subscriptionFresh(s.CapturedAt, now) {
		return nil
	}
	// Dispatch can conservatively see a recorded future hold while the
	// clock is rolled back; an offline import must not treat it as proof
	// already observed at the moment of import.
	known := make([]model.Event, 0, len(events))
	for _, event := range events {
		if !event.TS.IsZero() && !event.TS.After(now) {
			known = append(known, event)
		}
	}
	var out []model.Event
	for _, h := range CursorResetHolds(known, now) {
		if h.Account != cursorAccount(ch) {
			continue
		}
		label := h.Model
		switch h.Pool {
		case cursorModels:
			label = "Cursor Models"
		case otherModels:
			// No operator's included-pool import is evidence for the separately billed pool.
			continue
		}
		var window *SubscriptionWindow
		for i := range s.Windows {
			w := &s.Windows[i]
			if w.Name != label {
				continue
			}
			if window != nil {
				window = nil
				break
			}
			window = w
		}
		if window == nil || window.Remaining == nil || *window.Remaining <= 0 ||
			!finite(*window.Remaining) || *window.Remaining > 1 || !window.ResetAt.After(now) ||
			!h.renewalFits(s.CapturedAt, window.ResetAt) {
			continue
		}
		// Never release a named third-party model from an imported balance.
		if h.Pool == "" && cursorModelPool(h.Model) != cursorModels {
			continue
		}
		raw, err := json.Marshal(resetRenewal{
			Scope: h.scope(), Episode: h.EventID(), CapturedAt: s.CapturedAt.UTC(), NextReset: window.ResetAt.UTC(),
		})
		if err != nil {
			continue
		}
		digest := sha256.Sum256(raw)
		out = append(out, model.Event{ID: "quota-renewal-" + hex.EncodeToString(digest[:]), TS: now.UTC(),
			Entity: "channel:" + ch.ID, Type: ResetRenewalEvent, Data: raw})
	}
	return out
}
