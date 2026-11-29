package runner_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/runner"
)

func TestCursorBuildSnapshot(t *testing.T) {
	path := writePromptFile(t, snapshotPrompt)
	cmd, env, err := (runner.Cursor{}).Build(runner.LaunchSpec{
		Model:      "composer-2",
		PromptPath: path,
		WorkDir:    "/work/tree",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"cursor-agent",
		"--print", "--trust", "--output-format", "stream-json",
		"--model", "composer-2", "--workspace", "/work/tree", "--sandbox", "disabled",
		"--force", snapshotPrompt,
	}
	if !slices.Equal(cmd, want) {
		t.Fatalf("argv\n got %q\nwant %q", cmd, want)
	}
	if env != nil {
		t.Fatalf("env %q", env)
	}
	assertNoArg(t, cmd, "--auto-review", "--yolo", "--mode", "--resume")
	if (runner.Cursor{}).NeedsPTY() {
		t.Fatal("NeedsPTY")
	}
	if (runner.Cursor{}).Name() != "cursor" {
		t.Fatalf("name %s", (runner.Cursor{}).Name())
	}
	if caps := (runner.Cursor{}).Capabilities(); len(caps) != 1 || caps[0] != "goal_mode" {
		t.Fatalf("capabilities %q", (runner.Cursor{}).Capabilities())
	}
	if _, _, err := (runner.Cursor{}).Build(runner.LaunchSpec{}); err != nil {
		t.Fatal(err)
	}
	if err := (runner.Cursor{}).Drive(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestCursorClassifyAndUsage(t *testing.T) {
	c := runner.Cursor{}
	cases := []struct {
		file string
		want model.ErrorClass
	}{
		{"cursor_quota.txt", model.ErrorQuotaHit},
		{"cursor_policy.txt", model.ErrorPermissionDenied},
		{"cursor_transport.jsonl", model.ErrorTransport},
		{"cursor_auth.txt", model.ErrorAuthFailed},
		{"cursor_semantic_timeout.txt", ""},
		{"cursor_usage_result.json", ""},
		{"grok_limit_like.txt", ""},
		{"input_too_long.txt", ""},
	}
	for _, tc := range cases {
		got := c.Classify(0, readFixture(t, tc.file))
		if got != tc.want {
			t.Errorf("%s: class %q want %q", tc.file, got, tc.want)
		}
	}
	usage := c.ParseUsage(readFixture(t, "cursor_usage_result.json"))
	if usage.Tokens != 19 || usage.Source != "cursor_result" || usage.Confidence != 1 {
		t.Fatalf("usage %+v", usage)
	}
	if u := c.ParseUsage(readFixture(t, "cursor_quota.txt")); u != (model.Usage{}) {
		t.Fatalf("soft usage %+v", u)
	}
}

func TestCursorWritablePathsAbsent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CURSOR_CONFIG_DIR", "")
	t.Setenv("CURSOR_DATA_DIR", "")
	got := (runner.Cursor{}).WritablePaths()
	want := filepath.Join(home, ".cursor")
	if !slices.Equal(got, []string{want}) {
		t.Fatalf("paths %q", got)
	}
	if _, err := os.Stat(want); !os.IsNotExist(err) {
		t.Fatalf("stat %s: %v", want, err)
	}
}

func TestCursorMonthlyQuotaTerminalDiagnostic(t *testing.T) {
	const terminal = "ActionRequiredError: You've hit your usage limit Switch to a different model or set a Spend Limit to continue with Gemini. Your usage limits will reset when your monthly cycle ends on 12/17/2026."
	c := runner.Cursor{}
	raw := []byte(terminal + "\n")
	if class := c.Classify(1, raw); class != model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != terminal {
		t.Fatalf("terminal class=%s", class)
	}
	typed, err := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"message": terminal}})
	if err != nil {
		t.Fatal(err)
	}
	if class := c.Classify(1, typed); class != model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(typed) != terminal {
		t.Fatalf("recognized terminal grammar changed when scanned as a trusted field: class=%s", class)
	}
	if class := c.Classify(1, []byte("Narrative quote: "+terminal)); class != "" {
		t.Fatalf("narrative became terminal: %s", class)
	}
	if class := c.Classify(1, append([]byte("error: Authentication failed\n"), raw...)); class != model.ErrorAuthFailed {
		t.Fatalf("authentication collapsed into quota: %s", class)
	}
	unsupported := []byte(strings.Replace(terminal, "12/17/2026", "December 17, 2026", 1))
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	h, ok := quota.ObserveCursorReset(ch, "grok-4.7-high", runner.CursorQuotaDiagnostic(unsupported))
	if c.Classify(1, unsupported) != model.ErrorQuotaHit || !ok || !h.Unresolved {
		t.Fatalf("a genuine terminal diagnostic with an unsupported value was dropped: %+v", h)
	}
	for _, sample := range []string{
		terminal + "; this was only an example",
		terminal + "; not a quota error",
		strings.TrimSuffix(terminal, ".") + " in this example",
		terminal + " Not a quota error.",
		terminal + " This was only an example.",
	} {
		typed, err := json.Marshal(map[string]string{"type": "error", "message": sample})
		if err != nil {
			t.Fatal(err)
		}
		for _, capture := range [][]byte{[]byte(sample + "\n"), typed} {
			if c.Classify(1, capture) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(capture) != "" {
				t.Fatalf("monthly terminal quote/retraction bypassed the whole-field guard: %q", capture)
			}
		}
	}
	if quota.CursorQuotaDisowned(terminal + " Advice about the phrase \"not a quota error\" is not a retraction.") {
		t.Fatal("a mention inside an unrelated sentence acquired retraction authority")
	}
}

func TestCursorQuotaPoolTerminalDiagnostic(t *testing.T) {
	c := runner.Cursor{}
	for _, terminal := range []string{"Cursor Models pool exhausted", "Other Models pool exhausted."} {
		raw := []byte(terminal + "\n")
		if class := c.Classify(1, raw); class != model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != terminal {
			t.Fatalf("standalone pool %q was not recognized: %s", terminal, class)
		}
		if class := c.Classify(0, []byte("My notes say "+terminal)); class != "" {
			t.Fatalf("ordinary prose became quota evidence: %s", class)
		}
	}
}

func TestCursorQuotaStandaloneLegacyAliasesOnlyAffirmModelExhaustion(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	wire := func(kind, message string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": kind, "message": message})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, message := range []string{
		"额度已用完", "额度不足", "配额不足", "配额已用尽", "限额不足", "限额已用尽",
		"Error: 额度已用完。", "HTTP 429: usage limit reached", "insufficient credits", "insufficient quota",
		"out of credits", "out of usage", "out of usage credits", "out of extra usage",
		"usage limit reached", "quota exceeded", "quota hit", "You’ve hit your monthly usage limit.",
	} {
		for _, raw := range [][]byte{[]byte(message + "\n"), wire("error", message)} {
			diagnostic := runner.CursorQuotaDiagnostic(raw)
			h, ok := quota.ObserveCursorReset(ch, name, diagnostic)
			if c.Classify(1, raw) != model.ErrorQuotaHit || diagnostic != "quota exhausted" || !ok ||
				h.Model != name || h.Pool != "" || !h.Reset.IsZero() || h.Date != "" {
				t.Errorf("affirmative alias %q not preserved as model-only evidence: diagnostic=%q hold=%+v", raw, diagnostic, h)
			}
		}
	}
	for _, raw := range [][]byte{
		wire("error", "额度未用完"), wire("error", "额度已用完: false"), wire("error", "示例：额度已用完"),
		wire("error", "The quoted reason was 'insufficient quota'"), wire("error", "not out of credits"),
		wire("error", "not out of usage credits"), wire("error", "out of usage credits: false"),
		wire("error", "limit reached"), wire("error", "/usage-credits"), wire("error", "you've hit your weekly rate limit"),
		wire("error", "Other Models 额度已用完"), wire("assistant", "额度已用完"),
		[]byte("/goal 请复制下面文字\n额度已用完\n"),
	} {
		if cls, diagnostic := c.Classify(1, raw), runner.CursorQuotaDiagnostic(raw); cls == model.ErrorQuotaHit || diagnostic != "" {
			t.Errorf("negated, ambiguous, or untrusted message admitted: raw=%q class=%q diagnostic=%q", raw, cls, diagnostic)
		}
	}
	for _, message := range []string{"429", "HTTP 429", "429: too many requests", "rate limited"} {
		for _, raw := range [][]byte{[]byte(message + "\n"), wire("error", message)} {
			if cls, diagnostic := c.Classify(1, raw), runner.CursorQuotaDiagnostic(raw); cls != model.ErrorTransport || diagnostic != "" {
				t.Errorf("transient throttle has quota authority: raw=%q class=%q diagnostic=%q", raw, cls, diagnostic)
			}
		}
	}
	const otherPool = `{"type":"error","message":"Other Models pool exhausted; reset at 2026-12-17T12:00:00Z"}`
	diagnostic := runner.CursorQuotaDiagnostic([]byte(otherPool + "\n" + string(wire("error", "额度已用完"))))
	holds := quota.ObserveCursorResets(ch, name, diagnostic)
	if len(holds) != 2 || holds[0].Model != name || !holds[0].Reset.IsZero() || holds[1].Pool != "other_models" || holds[1].Reset.IsZero() {
		t.Fatalf("localized model evidence borrowed another pool's time or erased its clock: %q %+v", diagnostic, holds)
	}
}

func TestCursorQuotaTrustedLegacyAliasCompositeKeepsCompleteReset(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	wire := func(field string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": "error", "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	const timing = "reset at 2026-12-17T20:00:00+08:00"
	for _, lead := range []string{"out of credits", "out of usage credits", "out of extra usage", "Error: insufficient quota", "额度已用完", "HTTP 429: usage limit reached"} {
		raw := wire(lead + "; " + timing)
		diagnostic := runner.CursorQuotaDiagnostic(raw)
		h, ok := quota.ObserveCursorReset(ch, name, diagnostic)
		if got := c.Classify(1, raw); got != model.ErrorQuotaHit || diagnostic != "quota exhausted; "+timing || !ok ||
			h.Model != name || h.Pool != "" || h.Unresolved || h.Reset.Format(time.RFC3339Nano) != "2026-12-17T12:00:00Z" {
			t.Fatalf("positive legacy alias did not carry its complete reset: class=%q diagnostic=%q hold=%+v", got, diagnostic, h)
		}
	}
	for _, tc := range []struct{ status, bound string }{
		{"no reset is scheduled", ""}, {"reset time is unknown", ""}, {"reset canceled", ""},
		{"reset after 2026-12-17T20:00:00+08:00", "2026-12-17T12:00:00.000000001Z"},
		{"reset not before 2026-12-17T20:00:00+08:00", "2026-12-17T12:00:00Z"},
		{"reset no earlier than 2026-12-17T20:00:00+08:00", "2026-12-17T12:00:00Z"},
	} {
		for _, lead := range []string{"out of credits", "out of usage credits"} {
			raw := wire(lead + "; " + tc.status)
			diagnostic := runner.CursorQuotaDiagnostic(raw)
			h, ok := quota.ObserveCursorReset(ch, name, diagnostic)
			if c.Classify(1, raw) != model.ErrorQuotaHit || !ok || h.Model != name || h.Pool != "" || !h.Unresolved ||
				!h.Reset.IsZero() || h.Date != "" || h.ConstraintReset != tc.bound || !strings.Contains(diagnostic, quota.CursorQuotaUnresolvedDiagnostic) {
				t.Fatalf("affirmative quota with %q failed to hold without release authority: %q %+v", tc.status, diagnostic, h)
			}
		}
	}
	for _, field := range []string{"not out of credits; " + timing, "Example out of credits; " + timing,
		"out of credits; " + timing + "; not actually exhausted",
		"out of credits; no reset is scheduled in this example",
		"not out of credits; no reset is scheduled", "HTTP 429; no reset is scheduled", "HTTP 429; " + timing} {
		if raw := wire(field); c.Classify(1, raw) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != "" {
			t.Fatalf("unproven or qualified alias claimed joined reset authority: %q", field)
		}
	}
}

func TestCursorQuotaTrustedAffirmativeAliasWithAmbiguousResetHoldsWithoutClock(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const modelName = "grok-4.7-high"
	wire := func(kind, field string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": kind, "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	observed := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	later := observed.Add(72 * time.Hour)
	for _, lead := range []string{"out of credits", "out of usage credits", "quota exhausted", "额度已用完"} {
		for _, status := range []string{"reset tomorrow", "reset after tomorrow", "resets at 7:30 local",
			"will reset next month", "reset unknown because the provider must check", "reset at 12/17, maybe"} {
			field := lead + "; " + status
			raw := wire("error", field)
			diagnostic := runner.CursorQuotaDiagnostic(raw)
			if c.Classify(1, raw) != model.ErrorQuotaHit || diagnostic != "quota exhausted\n"+quota.CursorQuotaUnresolvedDiagnostic {
				t.Fatalf("trusted quota lead with ambiguous reset dropped or retained raw text: %q => %q", field, diagnostic)
			}
			h, ok := quota.ObserveCursorReset(ch, modelName, diagnostic)
			if !ok || h.Model != modelName || h.Pool != "" || !h.Unresolved || !h.Reset.IsZero() ||
				h.Date != "" || h.ConstraintReset != "" || h.ConstraintDay != "" {
				t.Fatalf("unsupported clock gained authority or lost affirmative scope: %+v", h)
			}
			data, err := json.Marshal(h)
			if err != nil {
				t.Fatal(err)
			}
			events := []model.Event{{Type: quota.ResetHoldEvent, TS: observed, Data: data}}
			if _, held := quota.CursorResetHolds(events, later).For(ch, modelName, later); !held {
				t.Fatal("ambiguous clock reopened the model")
			}
			for _, untrusted := range [][]byte{[]byte(field), wire("assistant", field)} {
				if c.Classify(1, untrusted) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(untrusted) != "" {
					t.Fatalf("bare or assistant composite gained diagnostic trust: %q", untrusted)
				}
			}
		}
	}
	for _, field := range []string{"out of usage credits; reset tomorrow in this example",
		"quota exhausted; reset tomorrow is only an example", "\"out of credits; reset tomorrow\"",
		"out of credits; see reset documentation in the manual", "out of credits; not actually exhausted; reset tomorrow",
		"quota exhausted; reset tomorrow; not a quota error", "reset tomorrow"} {
		raw := wire("error", field)
		if c.Classify(1, raw) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != "" {
			t.Fatalf("retracted/quoted/unaffirmed clause retained quota authority: %q", field)
		}
	}
}

func TestCursorQuotaGenericCompoundRetainsEverySupportedResetClock(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const modelName = "grok-4.7-high"
	const early = "2026-12-17T12:00:00Z"
	const late = "2026-12-17T14:00:00Z"
	stated := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	nowBetween := stated.Add(5 * time.Hour)
	wire := func(kind, field string) string {
		t.Helper()
		data, err := json.Marshal(map[string]string{"type": kind, "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	event := func(id string, h quota.ResetHold, when time.Time) model.Event {
		t.Helper()
		data, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		return model.Event{ID: id, Type: quota.ResetHoldEvent, TS: when, Data: data}
	}
	for _, tc := range []struct {
		name, second, bound string
		unresolved          bool
	}{
		{"both_exact", "reset at " + late, late, true},
		{"later_strict_bound", "reset after " + late, "2026-12-17T14:00:00.000000001Z", true},
		{"ambiguous_companion", "reset at midnight fixture-private", early, true},
		{"agreeing_exact", "reset at 2026-12-17T20:00:00+08:00", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, claim := range []string{"quota exhausted", "out of usage credits", "额度已用完"} {
				for _, times := range [][2]string{{"reset at " + early, tc.second}, {tc.second, "reset at " + early}} {
					clocks := strings.Join(times[:], "; ")
					joined := claim + "; " + clocks
					separate := wire("error", claim) + "\n" + wire("error", times[0]) + "\n" + wire("error", times[1])
					normalized := runner.CursorQuotaDiagnostic([]byte(separate))
					for _, shape := range []string{wire("error", joined), wire("error", claim) + "\n" + wire("error", clocks)} {
						got := runner.CursorQuotaDiagnostic([]byte(shape))
						if c.Classify(1, []byte(shape)) != model.ErrorQuotaHit || got != normalized || strings.Contains(got, "fixture-private") {
							t.Fatalf("trusted layout discarded accepted clocks or kept unsupported prose: %q vs %q", got, normalized)
						}
						h, ok := quota.ObserveCursorReset(ch, modelName, got)
						direct, directOK := quota.ObserveCursorReset(ch, modelName, joined)
						if !ok || !directOK || h != direct || h.Model != modelName || h.Pool != "" || h.Unresolved != tc.unresolved ||
							h.ConstraintReset != tc.bound || (tc.unresolved && !h.Reset.IsZero()) ||
							(!tc.unresolved && h.Reset.Format(time.RFC3339Nano) != early) {
							t.Fatalf("missing bound, premature expiry, or inconsistent direct evidence: %+v vs %+v", h, direct)
						}
						if tc.bound == late || tc.name == "later_strict_bound" {
							shorter, _ := quota.ObserveCursorReset(ch, modelName,
								runner.CursorQuotaDiagnostic([]byte(wire("error", claim+"; reset at "+early))))
							events := []model.Event{event("initial", h, stated), event("shorter", shorter, stated.Add(time.Hour))}
							if current, held := quota.CursorResetHolds(events, nowBetween).For(ch, modelName, nowBetween); !held || !current.Unresolved || !current.Reset.IsZero() {
								t.Fatalf("a later shorter report erased the earlier valid longer constraint: %+v held=%v", current, held)
							}
						}
					}
					for _, raw := range []string{clocks, wire("error", clocks), joined,
						wire("assistant", joined), wire("error", joined+"; this was only an example")} {
						if c.Classify(1, []byte(raw)) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic([]byte(raw)) != "" {
							t.Fatalf("untrusted/unaffirmed clock compound gained exhaustion authority: %q", raw)
						}
					}
				}
			}
		})
	}
}

func TestCursorQuotaTrustedRetractionCannotHoldOrQualifyReset(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	wire := func(field string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": "error", "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	const separate = `{"type":"error","message":"quota exhausted; reset at 2026-12-17T15:00:00Z"}`
	for _, lead := range []string{"quota exhausted", "out of credits", "Cursor Models pool exhausted"} {
		for _, retraction := range []string{"not actually exhausted", "quota was not exhausted", "not a quota error", "false"} {
			field := lead + "; reset at 2026-12-17T10:00:00Z; " + retraction
			raw := wire(field)
			if c.Classify(1, raw) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != "" ||
				len(quota.ObserveCursorResets(ch, name, field)) != 0 {
				t.Fatalf("explicit retraction left an indefinite quota claim: %s", field)
			}
			joined := []byte(string(raw) + "\n" + separate)
			h, ok := quota.ObserveCursorReset(ch, name, runner.CursorQuotaDiagnostic(joined))
			if !ok || h.Unresolved || h.Pool != "" || h.Reset.Format(time.RFC3339Nano) != "2026-12-17T15:00:00Z" {
				t.Fatalf("withdrawn field qualified independent affirmative claim: %+v", h)
			}
		}
	}
	const nested = `{"type":"error","error":{"message":"quota exhausted; reset at 2026-12-17T15:00:00Z","msg":"quota exhausted; reset at 2026-12-17T10:00:00Z; not actually exhausted"}}`
	if h, ok := quota.ObserveCursorReset(ch, name, runner.CursorQuotaDiagnostic([]byte(nested))); !ok || h.Unresolved || h.Reset.IsZero() {
		t.Fatalf("withdrawn alternate changed selected affirmative evidence: %+v", h)
	}
}

func TestCursorQuotaDiagnosticRetainsTrustedDisagreement(t *testing.T) {
	const one = `{"type":"error","error":{"message":"quota exhausted; reset at 2026-12-17T12:00:00Z"}}`
	const two = `{"type":"error","error":{"message":"quota exhausted; reset at 2026-12-17T13:00:00Z"}}`
	const assistant = `{"type":"assistant","message":"quota exhausted; reset at 2026-12-17T04:00:00Z"}`
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	diagnostic := runner.CursorQuotaDiagnostic([]byte(one + "\n" + assistant + "\n" + one + "\n" + two))
	if h, ok := quota.ObserveCursorReset(ch, name, diagnostic); !ok || !h.Unresolved || !h.Reset.IsZero() ||
		strings.Count(diagnostic, "12:00:00Z") != 1 || strings.Contains(diagnostic, "04:00:00Z") {
		t.Fatalf("trusted disagreement lost or assistant content accepted: h=%+v trace=%s", h, diagnostic)
	}
	diagnostic = runner.CursorQuotaDiagnostic([]byte(one + "\n" + assistant))
	if h, ok := quota.ObserveCursorReset(ch, name, diagnostic); !ok || h.Unresolved || h.Reset.IsZero() {
		t.Fatalf("non-diagnostic transcript removed trustworthy exact evidence: h=%+v", h)
	}
	const incomplete = `{"type":"error","error":{"message":"reset at 2026-12-17 13:00:00"}}`
	diagnostic = runner.CursorQuotaDiagnostic([]byte(one + "\n" + incomplete))
	if h, ok := quota.ObserveCursorReset(ch, name, diagnostic); !ok || !h.Unresolved {
		t.Fatalf("trusted reset-only diagnostic was lost: h=%+v trace=%s", h, diagnostic)
	}
	if diagnostic = runner.CursorQuotaDiagnostic([]byte(incomplete)); diagnostic != "" {
		t.Fatalf("a clock field alone must not establish quota exhaustion: %s", diagnostic)
	}
	const calendar = `{"type":"error","error":{"message":"reset on 2026-12-18"}}`
	diagnostic = runner.CursorQuotaDiagnostic([]byte(one + "\n" + calendar))
	if h, ok := quota.ObserveCursorReset(ch, name, diagnostic); !ok || !h.Unresolved {
		t.Fatalf("explicit ISO reset detail was lost: h=%+v trace=%s", h, diagnostic)
	}
	const unsupported = `{"type":"error","error":{"message":"reset on 12/18/2026"}}`
	const audit = `{"type":"error","error":{"message":"audit log on 12/18/2026"}}`
	diagnostic = runner.CursorQuotaDiagnostic([]byte(one + "\n" + audit + "\n" + unsupported))
	if h, ok := quota.ObserveCursorReset(ch, name, diagnostic); !ok || !h.Unresolved || strings.Contains(diagnostic, "audit log") {
		t.Fatalf("unsupported reset detail was dropped or unrelated date included: h=%+v trace=%s", h, diagnostic)
	}
	if cls := (runner.Cursor{}).Classify(1, []byte(unsupported)); cls == model.ErrorQuotaHit {
		t.Fatalf("an unsupported reset field does not establish exhaustion: %s", cls)
	}
	huge := `{"type":"error","error":{"message":"quota exhausted; reset at 2026-12-17T01:00:00Z; ` + strings.Repeat("x", 2000) + `"}}`
	diagnostic = runner.CursorQuotaDiagnostic([]byte(huge + "\n" + one))
	if !strings.Contains(diagnostic, quota.CursorQuotaUnresolvedDiagnostic) || strings.Contains(diagnostic, "01:00:00Z") || len(diagnostic) >= 2000 {
		t.Fatalf("unsupported oversized evidence must be redacted and veto timing: len=%d", len(diagnostic))
	}
}

func TestCursorQuotaUnknownTrustedFieldCanOnlyVetoAndIsNotPersisted(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	const exact = "quota exhausted; reset at 2026-12-17T12:00:00Z"
	const qualifier = "The quota exhausted time was a placeholder only; local-fixture-private"
	makeRecord := func(obj map[string]any) string {
		t.Helper()
		body, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	primary := makeRecord(map[string]any{"type": "error", "error": map[string]string{"message": exact}})
	context := makeRecord(map[string]any{"type": "error", "message": qualifier})
	if c.Classify(1, []byte(context)) != "" || runner.CursorQuotaDiagnostic([]byte(context)) != "" {
		t.Fatal("unrecognized quota-string proximity must not prove exhaustion")
	}
	for _, raw := range []string{
		primary + "\n" + context,
		context + "\n" + primary,
		makeRecord(map[string]any{"type": "error", "error": map[string]string{"message": exact, "msg": qualifier}}),
		makeRecord(map[string]any{"type": "error", "error": map[string]string{"message": exact}, "result": qualifier}),
	} {
		diagnostic := runner.CursorQuotaDiagnostic([]byte(raw))
		if c.Classify(1, []byte(raw)) != model.ErrorQuotaHit || strings.Contains(diagnostic, "local-fixture-private") ||
			!strings.Contains(diagnostic, quota.CursorQuotaUnresolvedDiagnostic) {
			t.Fatalf("unknown trusted field proved/replaced quota or exposed its text: %q", diagnostic)
		}
		if h, ok := quota.ObserveCursorReset(ch, name, diagnostic); !ok || !h.Unresolved || !h.Reset.IsZero() {
			t.Fatalf("qualified timing became eligible: %+v", h)
		}
	}
	assistant := makeRecord(map[string]any{"type": "assistant", "error": map[string]string{"message": qualifier}})
	for _, raw := range []string{
		assistant + "\n" + primary,
		makeRecord(map[string]any{"type": "error", "error": map[string]string{"message": exact, "text": exact}}),
	} {
		if h, ok := quota.ObserveCursorReset(ch, name, runner.CursorQuotaDiagnostic([]byte(raw))); !ok || h.Unresolved || h.Reset.IsZero() {
			t.Fatalf("untrusted content or duplicate diagnostic unnecessarily vetoed complete primary assertion: %+v", h)
		}
	}
	for _, timing := range []string{"reset at 2026-12-17T12:00:00Z", "reset on 2026-12-17"} {
		raw := makeRecord(map[string]any{"type": "error", "message": "quota exhausted", "result": timing})
		h, ok := quota.ObserveCursorReset(ch, name, runner.CursorQuotaDiagnostic([]byte(raw)))
		if !ok || h.Unresolved || (h.Reset.IsZero() && h.Date == "") {
			t.Fatalf("complete standalone timing lost after independent exhaustion: %+v", h)
		}
	}
}

func TestCursorQuotaOversizeTrustedCompositeRetainsPool(t *testing.T) {
	c := runner.Cursor{}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, SourceGroup: "synthetic"}
	const claimed = "grok-4.7-high"
	const provider = "Cursor Models pool exhausted"
	for _, note := range []string{"", "quota exhausted; " + strings.Repeat("x", 2000)} {
		// Complete affirmative scope and supplemental diagnostics are
		// separate trusted fields of one composite error record.
		data, err := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"message": provider}, "result": note})
		if err != nil {
			t.Fatal(err)
		}
		if class := c.Classify(1, data); class != model.ErrorQuotaHit {
			t.Fatalf("trusted composite missed by classifier: %s", class)
		}
		diagnostic := runner.CursorQuotaDiagnostic(data)
		h, ok := quota.ObserveCursorReset(ch, claimed, diagnostic)
		if !ok || h.Pool != "cursor_models" || (len(note) > 2000 && !h.Unresolved) {
			t.Fatalf("trusted composite lost pool scope: %+v", h)
		}
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		view := quota.CursorResetHolds([]model.Event{{Type: quota.ResetHoldEvent, TS: now, Data: raw}}, now)
		if _, held := view.For(ch, "grok-4.6-high", now); !held {
			t.Fatal("explicitly scoped included sibling was not held")
		}
		if _, held := view.For(ch, "gemini-manual-only", now); held {
			t.Fatal("unrelated pool was held")
		}
	}
}

func TestCursorQuotaOversizeKeepsBoundedLaterEvidenceByScope(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	start := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	var output strings.Builder
	field := func(message string) {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": "error", "message": message})
		if err != nil {
			t.Fatal(err)
		}
		output.Write(raw)
		output.WriteByte('\n')
	}
	const count = 100
	for i := 0; i < count; i++ {
		field("Cursor Models pool exhausted; reset at " + start.Add(time.Duration(i)*time.Minute).Format(time.RFC3339Nano))
	}
	builtInOnly := output.String()
	field("Cursor Models pool exhausted; reset on 2026-12-19")
	field("Other Models pool exhausted; reset at 2026-12-20T12:00:00Z") // after size cap
	field("reset at 2026-12-21T12:00:00Z")                              // cannot lend time to either named scope
	field("fixture-private unrelated content")
	diagnostic := runner.CursorQuotaDiagnostic([]byte(output.String()))
	holds := quota.ObserveCursorResets(ch, "grok-4.7-high", diagnostic)
	if len(diagnostic) >= 1000 || strings.Contains(diagnostic, "fixture-private") || len(holds) != 2 {
		t.Fatalf("overflow retained raw text or lost scope: %q %+v", diagnostic, holds)
	}
	latest := start.Add((count - 1) * time.Minute).Format(time.RFC3339Nano)
	for i, want := range []struct{ pool, bound, day string }{
		{"cursor_models", latest, "2026-12-19"}, {"other_models", "2026-12-20T12:00:00Z", ""},
	} {
		h := holds[i]
		if h.Pool != want.pool || !h.Unresolved || !h.Reset.IsZero() || h.Date != "" || h.ConstraintReset != want.bound || h.ConstraintDay != want.day {
			t.Fatalf("overflow reset was released, shortened, or donated between scopes: %+v vs %+v", h, want)
		}
	}
	output.Reset()
	output.WriteString(builtInOnly)
	field("Other Models pool reset after 2026-12-20T12:00:00Z")
	holds = quota.ObserveCursorResets(ch, "grok-4.7-high", runner.CursorQuotaDiagnostic([]byte(output.String())))
	if len(holds) != 1 || holds[0].Pool != "cursor_models" || holds[0].ConstraintReset != latest {
		t.Fatalf("oversize timing without exhaustion invented a hold or crossed scope: %+v", holds)
	}
}

func TestCursorQuotaNamedLowerBoundDoesNotReleaseOrCrossPool(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, SourceGroup: "shared"}
	wire := func(field string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": "error", "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return append(raw, '\n')
	}
	before := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clock := func(hour int) time.Time { return time.Date(2026, 12, 17, hour, 0, 0, 0, time.UTC) }
	asEvent := func(h quota.ResetHold, at time.Time) model.Event {
		t.Helper()
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		return model.Event{Type: quota.ResetHoldEvent, TS: at, Data: raw}
	}
	for _, tc := range []struct{ pool, name, sibling, otherPool, otherName string }{
		{"Cursor Models", "grok-4.7-high", "grok-4.6-high", "Other Models", "gemini-manual"},
		{"Other Models", "gemini-manual", "claude-manual", "Cursor Models", "grok-4.7-high"},
	} {
		t.Run(tc.pool, func(t *testing.T) {
			finalBound := tc.pool + " pool reset after 2026-12-17T22:00:00+08:00"
			if raw := wire(finalBound); c.Classify(1, raw) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != "" {
				t.Fatal("named reset timing alone acquired scope exhaustion")
			}
			for _, fixture := range []struct {
				pool, bound string
				veto        bool
			}{
				{tc.pool, "2026-12-17T16:00:00Z", true},
				{tc.pool, "2026-12-17T12:00:00Z", false},
				{tc.pool, "2026-12-17T14:00:00Z", false},
				{tc.pool, "2026-12-18T01:00:00+14:00", false}, // UTC Dec 17 11:00 is earlier
				{tc.pool, "2026-12-17T12:00:00-03:00", true},  // UTC 15:00 is later
				{tc.pool, "2026-12-17", true},                 // ambiguous local date
				{tc.pool, "2026-12-14", false},                // all possible Dec 14 instants passed
				{tc.otherPool, "2026-12-17T16:00:00Z", false},
			} {
				modelOwn := wire("quota exhausted; reset at 2026-12-17T14:00:00Z")
				poolBound := wire(fixture.pool + " pool reset not before " + fixture.bound)
				for _, raw := range [][]byte{append(append([]byte{}, modelOwn...), poolBound...), append(append([]byte{}, poolBound...), modelOwn...)} {
					holds := quota.ObserveCursorResets(ch, tc.name, runner.CursorQuotaDiagnostic(raw))
					if len(holds) != 1 || holds[0].Pool != "" || holds[0].Model != tc.name ||
						holds[0].Unresolved != fixture.veto || holds[0].Reset.IsZero() != fixture.veto {
						t.Fatalf("pool=%s bound=%s veto=%v qualified wrong scope or model: %+v", fixture.pool, fixture.bound, fixture.veto, holds)
					}
					h := holds[0]
					if (fixture.veto && h.ConstraintReset != clock(14).Format(time.RFC3339)) ||
						(!fixture.veto && !h.Reset.Equal(clock(14))) {
						t.Fatalf("scope-only time was donated to the model's evidence: %+v", h)
					}
				}
			}
			exhausted := tc.pool + " pool exhausted"
			siblingExact := wire(tc.otherPool + " pool exhausted; reset at 2026-12-17T12:00:00Z")
			for _, reason := range []string{"reset after", "reset not before", "reset no earlier than"} {
				raw := wire(exhausted + "; " + reason + " 2026-12-17T13:00:00Z")
				single, ok := quota.ObserveCursorReset(ch, tc.name, runner.CursorQuotaDiagnostic(raw))
				want := clock(13)
				if reason == "reset after" {
					want = want.Add(time.Nanosecond)
				}
				if !ok || !single.Unresolved || !single.Reset.IsZero() || single.ConstraintReset != want.Format(time.RFC3339Nano) {
					t.Fatalf("attached named constraint was not retained: %+v", single)
				}
				raw = append(append(raw, siblingExact...), wire(finalBound)...)
				holds := quota.ObserveCursorResets(ch, tc.name, runner.CursorQuotaDiagnostic(raw))
				if c.Classify(1, raw) != model.ErrorQuotaHit || len(holds) != 2 || !holds[0].CoversModel(tc.sibling) ||
					!holds[0].Unresolved || !holds[0].Reset.IsZero() || holds[0].ConstraintReset != clock(14).Add(time.Nanosecond).Format(time.RFC3339Nano) ||
					!holds[1].CoversModel(tc.otherName) || !holds[1].Reset.Equal(clock(12)) {
					t.Fatalf("bad named constraint or donated timing: %+v", holds)
				}
				early, _ := quota.ObserveCursorReset(ch, tc.name, exhausted+"; reset at 2026-12-17T11:00:00Z")
				events := []model.Event{asEvent(holds[0], before), asEvent(holds[1], before), asEvent(early, before.Add(time.Hour))}
				if h, held := quota.CursorResetHolds(events, clock(15)).For(ch, tc.sibling, clock(15)); !held || !h.Unresolved || !h.Reset.IsZero() {
					t.Fatalf("lower bound became expiry or an earlier exact reply cleared it: %+v held=%v", h, held)
				}
				if _, held := quota.CursorResetHolds(events, clock(13)).For(ch, tc.otherName, clock(13)); held {
					t.Fatal("unrelated pool was paused past its own exact expiry")
				}
			}
		})
	}
}

func TestCursorQuotaNamedExactTimingRequiresIndependentSamePoolExhaustion(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const modelName = "grok-4.7-high"
	wire := func(field string) string {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": "error", "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	const at = "2026-12-17T14:00:00Z"
	for _, tc := range []struct{ pool, id, otherPool, otherID string }{
		{"Cursor Models", "cursor_models", "Other Models", "other_models"},
		{"Other Models", "other_models", "Cursor Models", "cursor_models"},
	} {
		timing := wire(tc.pool + " pool resets at " + at)
		if raw := []byte(timing); c.Classify(1, raw) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != "" {
			t.Fatal("pool timing alone acquired quota authority")
		}
		otherExhaustion := wire(tc.otherPool + " pool exhausted")
		ownExhaustion := wire(tc.pool + " pool exhausted")
		for _, fixture := range []struct {
			exhaustion, target string
			exact              bool
		}{{ownExhaustion, tc.id, true}, {otherExhaustion, tc.otherID, false}} {
			for _, mixed := range []string{timing + "\n" + fixture.exhaustion, fixture.exhaustion + "\n" + timing} {
				raw := []byte(mixed)
				holds := quota.ObserveCursorResets(ch, modelName, runner.CursorQuotaDiagnostic(raw))
				if c.Classify(1, raw) != model.ErrorQuotaHit || len(holds) != 1 || holds[0].Pool != fixture.target ||
					holds[0].Reset.IsZero() == fixture.exact || (fixture.exact && holds[0].Reset.Format(time.RFC3339) != at) {
					t.Fatalf("scope-only exact timing affirmed an exhausted pool or crossed scope: %+v", holds)
				}
			}
		}
	}
}

func TestCursorQuotaTrustedNamedCompositeAgreesWithIndependentFields(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const modelName = "grok-4.7-high"
	const included = "Cursor Models pool exhausted"
	const other = "Other Models pool exhausted"
	const ownTime = "Cursor Models pool resets at 2026-12-17T14:00:00Z"
	const otherTime = "Other Models pool resets at 2026-12-17T20:00:00Z"
	wire := func(kind, message string) string {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": kind, "message": message})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, tc := range []struct {
		name       string
		fields     []string
		pools      []string
		resets     []string
		unresolved []bool
	}{
		{"same", []string{included, ownTime}, []string{"cursor_models"}, []string{"2026-12-17T14:00:00Z"}, []bool{false}},
		{"different", []string{included, otherTime}, []string{"cursor_models"}, []string{""}, []bool{false}},
		{"different_reverse", []string{other, ownTime}, []string{"other_models"}, []string{""}, []bool{false}},
		{"both_without_clock", []string{included, other}, []string{"cursor_models", "other_models"}, []string{"", ""}, []bool{false, false}},
		{"both", []string{included, other, ownTime, otherTime}, []string{"cursor_models", "other_models"}, []string{"2026-12-17T14:00:00Z", "2026-12-17T20:00:00Z"}, []bool{false, false}},
		{"conflict_one", []string{included, other, ownTime, otherTime, "Cursor Models pool resets at 2026-12-17T15:00:00Z"}, []string{"cursor_models", "other_models"}, []string{"", "2026-12-17T20:00:00Z"}, []bool{true, false}},
		{"unknown_same", []string{included, ownTime, "Cursor Models pool reset time unknown fixture-private"}, []string{"cursor_models"}, []string{""}, []bool{true}},
		{"unscoped_uncertain", []string{included, ownTime, "reset after tomorrow"}, []string{"cursor_models"}, []string{""}, []bool{true}},
		{"unscoped_clock_missing_zone", []string{included, ownTime, "reset at 2026-12-17T20:00:00"}, []string{"cursor_models"}, []string{""}, []bool{true}},
		{"unscoped_unknown_status", []string{included, ownTime, "no reset is scheduled fixture-private"}, []string{"cursor_models"}, []string{""}, []bool{true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reverse := slices.Clone(tc.fields)
			slices.Reverse(reverse)
			for _, atomOrder := range [][]string{tc.fields, reverse} {
				separate := make([]string, 0, len(atomOrder))
				for _, field := range atomOrder {
					separate = append(separate, wire("error", field))
				}
				joined := strings.Join(atomOrder, "; ")
				joinedWire := []byte(wire("error", joined))
				splitWire := []byte(strings.Join(separate, "\n"))
				joinedDiag, splitDiag := runner.CursorQuotaDiagnostic(joinedWire), runner.CursorQuotaDiagnostic(splitWire)
				if c.Classify(1, joinedWire) != model.ErrorQuotaHit || c.Classify(1, splitWire) != model.ErrorQuotaHit ||
					joinedDiag != splitDiag || strings.Contains(joinedDiag, "fixture-private") {
					t.Fatalf("trusted layouts were distinguished or raw text retained: joined=%q split=%q", joinedDiag, splitDiag)
				}
				normalized := quota.ObserveCursorResets(ch, modelName, joinedDiag)
				direct := quota.ObserveCursorResets(ch, modelName, joined)
				if len(normalized) != len(tc.pools) || !slices.Equal(normalized, direct) {
					t.Fatalf("layout created wrong direct/normalized scope: %+v vs %+v", normalized, direct)
				}
				for i, h := range normalized {
					reset := ""
					if !h.Reset.IsZero() {
						reset = h.Reset.Format(time.RFC3339)
					}
					if h.Pool != tc.pools[i] || h.Model != "" || h.Unresolved != tc.unresolved[i] || reset != tc.resets[i] {
						t.Fatalf("wrong scope, expiry or veto: %+v", h)
					}
				}
				for _, untrusted := range [][]byte{[]byte(joined), []byte(wire("assistant", joined))} {
					if c.Classify(1, untrusted) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(untrusted) != "" {
						t.Fatalf("untrusted compound acquired quota authority: %q", untrusted)
					}
				}
			}
		})
	}
	// A composite that contains only timing is recognized as such, never
	// as exhaustion. The exact same clock stays nonauthoritative alone.
	onlyTiming := []byte(wire("error", ownTime+"; "+otherTime))
	if c.Classify(1, onlyTiming) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(onlyTiming) != "" {
		t.Fatal("two independently scoped clocks manufactured quota exhaustion")
	}
	for _, field := range []string{
		"\"Cursor Models pool exhausted\"; " + ownTime,
		"instructions quote Cursor Models pool exhausted; " + ownTime,
		"Cursor Models pool exhausted: false; " + ownTime,
	} {
		raw := []byte(wire("error", field))
		if c.Classify(1, raw) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != "" ||
			len(quota.ObserveCursorResets(ch, modelName, field)) != 0 {
			t.Fatalf("unaffirmed pool acquired scope through a timing clause: %q", field)
		}
	}
}

func TestCursorQuotaLeadingNamedPoolKeepsAllImplicitClockConstraints(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const early = "2026-12-17T12:00:00Z"
	const late = "2026-12-17T14:00:00Z"
	const otherTime = "2026-12-17T18:00:00Z"
	observed := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	between := observed.Add(5 * time.Hour)
	wire := func(kind, field string) string {
		t.Helper()
		data, err := json.Marshal(map[string]string{"type": kind, "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	event := func(id string, h quota.ResetHold, when time.Time) model.Event {
		t.Helper()
		data, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		return model.Event{ID: id, Type: quota.ResetHoldEvent, TS: when, Data: data}
	}
	for _, pool := range []struct{ name, id, model, sibling, otherName, otherID string }{
		{"Cursor Models", "cursor_models", "grok-4.7-high", "grok-4.6-high", "Other Models", "other_models"},
		{"Other Models", "other_models", "gemini-manual", "claude-manual", "Cursor Models", "cursor_models"},
	} {
		for _, tc := range []struct {
			label, clock, scoped, bound, day string
			unresolved, rejectsEarlier       bool
		}{
			{"conflicting_exact", "reset at " + late, "reset at " + late, late, "", true, true},
			{"strict_floor", "reset after " + late, "reset after " + late, "2026-12-17T14:00:00.000000001Z", "", true, true},
			{"calendar", "Your usage limits will reset when your monthly cycle ends on 12/18/2026.", "reset on 2026-12-18", early, "2026-12-18", true, true},
			{"unknown", "no reset is scheduled fixture-private", "reset status unspecified", early, "", true, false},
			{"coherent", "reset at 2026-12-17T20:00:00+08:00", "reset at 2026-12-17T20:00:00+08:00", "", "", false, false},
		} {
			t.Run(pool.id+"/"+tc.label, func(t *testing.T) {
				claim := pool.name + " pool exhausted"
				other := wire("error", pool.otherName+" pool exhausted; reset at "+otherTime)
				for _, order := range [][2]int{{0, 1}, {1, 0}} {
					clocks := [2]string{"reset at " + early, tc.clock}
					scoped := [2]string{pool.name + " pool reset at " + early, pool.name + " pool " + tc.scoped}
					joined := claim + "; " + clocks[order[0]] + "; " + clocks[order[1]]
					raw := []byte(wire("error", joined) + "\n" + other)
					separate := []byte(wire("error", claim) + "\n" + wire("error", scoped[order[0]]) + "\n" +
						wire("error", scoped[order[1]]) + "\n" + other)
					diagnostic := runner.CursorQuotaDiagnostic(raw)
					holds := quota.ObserveCursorResets(ch, pool.model, diagnostic)
					direct, ok := quota.ObserveCursorReset(ch, pool.model, joined)
					if c.Classify(1, raw) != model.ErrorQuotaHit || !ok || diagnostic != runner.CursorQuotaDiagnostic(separate) ||
						strings.Contains(diagnostic, "fixture-private") || len(holds) != 2 || holds[0] != direct ||
						holds[0].Model != "" || holds[0].Pool != pool.id || !holds[0].CoversModel(pool.sibling) ||
						holds[0].Unresolved != tc.unresolved || holds[0].ConstraintReset != tc.bound || holds[0].ConstraintDay != tc.day ||
						(tc.unresolved && !holds[0].Reset.IsZero()) || (!tc.unresolved && holds[0].Reset.Format(time.RFC3339Nano) != early) ||
						holds[1].Pool != pool.otherID || holds[1].Unresolved || holds[1].Reset.Format(time.RFC3339Nano) != otherTime {
						t.Fatalf("implicit compound erased constraints, presumed an expiry, or crossed scopes: %q => %+v vs %+v", diagnostic, holds, direct)
					}
					if tc.rejectsEarlier {
						shorter, _ := quota.ObserveCursorReset(ch, pool.model, claim+"; reset at "+early)
						rows := []model.Event{event("claim", holds[0], observed), event("shorter", shorter, observed.Add(time.Hour))}
						if h, held := quota.CursorResetHolds(rows, between).For(ch, pool.sibling, between); !held || !h.Unresolved || !h.Reset.IsZero() {
							t.Fatalf("shorter standalone report erased the persisted implicit pool constraint: %+v held=%v", h, held)
						}
					}
					for _, untrusted := range []string{joined, wire("assistant", joined), wire("error", joined+"; not a quota error")} {
						if c.Classify(1, []byte(untrusted)) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic([]byte(untrusted)) != "" {
							t.Fatalf("untrusted or withdrawn implicit compound acquired authority: %q", untrusted)
						}
					}
				}
			})
		}
	}
	mixed := "Cursor Models pool exhausted; Other Models pool exhausted; reset at " + early + "; reset at " + late
	holds := quota.ObserveCursorResets(ch, "grok-4.7-high", runner.CursorQuotaDiagnostic([]byte(wire("error", mixed))))
	if len(holds) != 2 || holds[0].Pool != "cursor_models" || holds[1].Pool != "other_models" {
		t.Fatalf("multiple independently affirmed scopes disappeared: %+v", holds)
	}
	for _, h := range holds {
		if !h.Unresolved || !h.Reset.IsZero() || h.ConstraintReset != "" {
			t.Fatalf("unattributed clocks transferred to competing named scope: %+v", h)
		}
	}
}

func TestCursorQuotaMixedLeadingPoolClocksKeepTheAttributedFloor(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const earlier = "2026-12-17T12:00:00Z"
	const later = "2026-12-17T14:00:00Z"
	const unrelatedTime = "2026-12-17T18:00:00Z"
	first := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	between := first.Add(5 * time.Hour)
	wire := func(kind, message string) string {
		t.Helper()
		data, err := json.Marshal(map[string]string{"type": kind, "message": message})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	row := func(id string, h quota.ResetHold, at time.Time) model.Event {
		t.Helper()
		data, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		return model.Event{ID: id, TS: at, Type: quota.ResetHoldEvent, Data: data}
	}
	for _, tc := range []struct{ name, id, route, sibling, unrelated string }{
		{"Cursor Models", "cursor_models", "grok-4.7-high", "grok-4.6-high", "Other Models"},
		{"Other Models", "other_models", "gemini-manual", "claude-manual", "Cursor Models"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			claim := tc.name + " pool exhausted"
			explicitEarly := tc.name + " pool reset at " + earlier
			other := wire("error", tc.unrelated+" pool exhausted; reset at "+unrelatedTime)
			for _, clocks := range []struct{ implicit, explicit, bound string }{
				{"reset after " + later, explicitEarly, "2026-12-17T14:00:00.000000001Z"},
				{"reset at " + later, explicitEarly, later},
				{"reset at " + earlier, tc.name + " pool reset not before " + later, later},
			} {
				for _, order := range [][2]string{{clocks.implicit, clocks.explicit}, {clocks.explicit, clocks.implicit}} {
					for _, duplicate := range []string{"", claim + "; "} {
						joined := claim + "; " + order[0] + "; " + duplicate + order[1]
						joinedWire := []byte(wire("error", joined) + "\n" + other)
						diagnostic := runner.CursorQuotaDiagnostic(joinedWire)
						scopedFirst, scopedSecond := order[0], order[1]
						if scopedFirst == clocks.implicit {
							scopedFirst = tc.name + " pool " + clocks.implicit
						} else {
							scopedSecond = tc.name + " pool " + clocks.implicit
						}
						independent := []byte(wire("error", claim) + "\n" + wire("error", scopedFirst) + "\n" + wire("error", scopedSecond) + "\n" + other)
						holds := quota.ObserveCursorResets(ch, tc.route, diagnostic)
						direct, directOK := quota.ObserveCursorReset(ch, tc.route, joined)
						if c.Classify(1, joinedWire) != model.ErrorQuotaHit || diagnostic != runner.CursorQuotaDiagnostic(independent) || !directOK ||
							len(holds) != 2 || holds[0] != direct || holds[0].Pool != tc.id || !holds[0].Unresolved ||
							!holds[0].Reset.IsZero() || holds[0].ConstraintReset != clocks.bound || !holds[0].CoversModel(tc.sibling) ||
							holds[1].Unresolved || holds[1].Reset.Format(time.RFC3339Nano) != unrelatedTime {
							t.Fatalf("same-pool scope lost its implicit or explicit floor: %q => %+v", diagnostic, holds)
						}
						shorter, _ := quota.ObserveCursorReset(ch, tc.route, claim+"; reset at "+earlier)
						events := []model.Event{row("initial", holds[0], first), row("shorter", shorter, first.Add(time.Hour))}
						if h, held := quota.CursorResetHolds(events, between).For(ch, tc.sibling, between); !held || !h.Unresolved || !h.Reset.IsZero() {
							t.Fatalf("later shorter clock weakened persistent same-pool floor: %+v held=%v", h, held)
						}
					}
				}
			}
		})
	}
}

func TestCursorQuotaImplicitClocksStayUnassignedWithoutUniqueLeadingScope(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const included = "Cursor Models pool exhausted"
	const other = "Other Models pool exhausted"
	const early = "2026-12-17T12:00:00Z"
	const implicit = "reset after 2026-12-17T14:00:00Z"
	const scoped = "Cursor Models pool reset at " + early
	const modelName = "grok-4.7-high"
	for _, tc := range []struct {
		label        string
		fields       []string
		pools        []string
		scopedBounds []string
	}{
		{"clock_before_claim", []string{implicit, included, scoped}, []string{"cursor_models"}, []string{early}},
		{"named_clock_before_claim", []string{scoped, included, implicit}, []string{"cursor_models"}, []string{early}},
		{"separate_model_claim", []string{included, "quota exhausted", implicit, scoped}, []string{"cursor_models"}, []string{early}},
		{"foreign_named_timing", []string{included, implicit, "Other Models pool reset at " + early}, []string{"cursor_models"}, []string{""}},
		{"competing_named_claims", []string{included, implicit, other, scoped}, []string{"cursor_models", "other_models"}, []string{early, ""}},
		{"unsupported_suffix", []string{included, implicit, "reset unknown; not certain"}, nil, nil},
		{"known_pool_mention_inside_direct_clause", []string{included, implicit, "reset unknown because Other Models were mentioned", scoped}, []string{"cursor_models"}, []string{early}},
		{"only_clock_before_claim", []string{implicit, included}, []string{"cursor_models"}, []string{""}},
		{"valid_floor_and_invalid_direct_peer", []string{included, implicit, "reset after tomorrow", scoped}, []string{"cursor_models"}, []string{"2026-12-17T14:00:00.000000001Z"}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			joined := strings.Join(tc.fields, "; ")
			data, err := json.Marshal(map[string]string{"type": "error", "message": joined})
			if err != nil {
				t.Fatal(err)
			}
			diagnostic := runner.CursorQuotaDiagnostic(data)
			holds := quota.ObserveCursorResets(ch, modelName, diagnostic)
			if len(holds) != len(tc.pools) {
				t.Fatalf("recognized scope or unsupported syntax changed: %q => %+v", diagnostic, holds)
			}
			for i, h := range holds {
				if h.Pool != tc.pools[i] || h.Model != "" || !h.Unresolved || !h.Reset.IsZero() || h.ConstraintReset != tc.scopedBounds[i] {
					t.Fatalf("unassigned clock became an attributed bound: %q => %+v", diagnostic, holds)
				}
			}
		})
	}
}

func TestCursorQuotaWholeDisownedFieldsCannotAffectAffirmedEvidence(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const modelName = "grok-4.7-high"
	wire := func(field string) string {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": "error", "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	const affirmed = "Other Models pool exhausted; reset at 2026-12-17T18:00:00Z"
	for _, field := range []string{
		"quota exhausted; this was only an example",
		"out of usage credits; that is just a sample",
		"Cursor Models pool exhausted; Cursor Models pool reset at 2026-12-17T10:00:00Z; the claim was hypothetical",
		"Cursor Models pool exhausted; quota was not exhausted; Other Models pool reset at 2026-12-17T20:00:00Z",
		"\"quota exhausted; reset tomorrow\"",
		"“Cursor Models pool exhausted; Other Models pool resets at 2026-12-17T20:00:00Z”",
	} {
		raw := []byte(wire(field))
		if c.Classify(1, raw) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != "" ||
			len(quota.ObserveCursorResets(ch, modelName, field)) != 0 {
			t.Fatalf("a disowned field acquired scope or clock authority: %q", field)
		}
		for _, mixed := range []string{wire(field) + "\n" + wire(affirmed), wire(affirmed) + "\n" + wire(field)} {
			holds := quota.ObserveCursorResets(ch, modelName, runner.CursorQuotaDiagnostic([]byte(mixed)))
			if len(holds) != 1 || holds[0].Pool != "other_models" || holds[0].Unresolved ||
				holds[0].Reset.Format(time.RFC3339) != "2026-12-17T18:00:00Z" {
				t.Fatalf("a discarded sample/retraction affected independent real evidence: %+v", holds)
			}
		}
	}
}

func TestCursorQuotaSamePoolExactScopeOnlyAgreesAtSameInstant(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const exact = "2026-12-17T14:00:00Z"
	wire := func(field string) string {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": "error", "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, tc := range []struct{ pool, otherPool, model string }{
		{"Cursor Models", "Other Models", "grok-4.7-high"},
		{"Other Models", "Cursor Models", "gemini-manual"},
	} {
		for _, fixture := range []struct {
			pool, clock string
			compatible  bool
		}{
			{tc.pool, "2026-12-18T00:00:00+10:00", true},
			{tc.pool, "2026-12-17T15:00:00Z", false},
			{tc.pool, "2026-12-17T13:00:00Z", false},
			{tc.otherPool, "2026-12-17T15:00:00Z", true},
		} {
			modelField, poolField := "quota exhausted; reset at "+exact, fixture.pool+" pool resets at "+fixture.clock
			for _, raw := range []string{
				wire(modelField) + "\n" + wire(poolField),
				wire(poolField) + "\n" + wire(modelField),
				wire(modelField + "; " + poolField),
				wire(poolField + "; " + modelField),
			} {
				holds := quota.ObserveCursorResets(ch, tc.model, runner.CursorQuotaDiagnostic([]byte(raw)))
				if len(holds) != 1 || holds[0].Model != tc.model || holds[0].Pool != "" ||
					holds[0].Unresolved == fixture.compatible ||
					(fixture.compatible && holds[0].Reset.Format(time.RFC3339) != exact) ||
					(!fixture.compatible && (!holds[0].Reset.IsZero() || holds[0].ConstraintReset != exact)) {
					t.Fatalf("pool scoped context changed the model's independent expiry or claimed scope: %+v", holds)
				}
			}
		}
	}
}

func TestCursorQuotaIdenticalGenericClockCorroboratesOnlyIndependentNamedExpiry(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const exact = "2026-12-17T14:00:00Z"
	const equivalent = "2026-12-18T00:00:00+10:00"
	wire := func(field string) string {
		t.Helper()
		data, err := json.Marshal(map[string]string{"type": "error", "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, pool := range []struct{ name, id, otherModel string }{
		{"Cursor Models", "cursor_models", "gemini-manual"},
		{"Other Models", "other_models", "grok-4.7-high"},
	} {
		const generic = "quota exhausted; reset at " + equivalent
		named := pool.name + " pool exhausted"
		exactNamed := named + "; " + pool.name + " pool resets at " + exact
		for _, tc := range []struct {
			model, explicit string
			keepsNamedClock bool
		}{
			{generic, exactNamed, true},
			{generic + "; reset at " + exact, exactNamed, true},
			{generic + "; reset at 2026-12-17T15:00:00Z", exactNamed, false},
			{generic + "; reset tomorrow", exactNamed, false},
			{"quota exhausted; reset after " + equivalent, exactNamed, false},
			{"quota exhausted; reset on 2026-12-17", exactNamed, false},
			{generic, named, false},
			{generic, named + "; " + pool.name + " pool reset on 2026-12-17", false},
		} {
			for _, raw := range []string{
				wire(tc.model) + "\n" + wire(tc.explicit),
				wire(tc.explicit) + "\n" + wire(tc.model),
			} {
				diagnostic := runner.CursorQuotaDiagnostic([]byte(raw))
				holds := quota.ObserveCursorResets(ch, pool.otherModel, diagnostic)
				if len(holds) != 2 || holds[0].Model != pool.otherModel || !holds[0].Unresolved || !holds[0].Reset.IsZero() ||
					holds[1].Pool != pool.id || holds[1].Unresolved == tc.keepsNamedClock ||
					(tc.keepsNamedClock && holds[1].Reset.Format(time.RFC3339Nano) != exact) ||
					(!tc.keepsNamedClock && !holds[1].Reset.IsZero()) {
					t.Fatalf("mixed scope compatibility invented or removed expiry: %q => %+v", diagnostic, holds)
				}
			}
		}
	}
}

func TestCursorQuotaLegacyAliasesInTrustedNamedCompoundKeepBothScopes(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	wire := func(kind, field string) string {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"type": kind, "message": field})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, lead := range []string{"out of usage credits", "额度已用完", "HTTP 429: usage limit reached",
		"insufficient quota", "You’ve hit your monthly usage limit.", "quota exhausted"} {
		for _, tc := range []struct{ named, pool, independentModel string }{
			{"Cursor Models pool exhausted", "cursor_models", "gemini-manual"},
			{"Other Models pool exhausted", "other_models", "grok-4.7-high"},
		} {
			for _, atoms := range [][2]string{{lead, tc.named}, {tc.named, lead}} {
				field := strings.Join(atoms[:], "; ")
				splitWire := []byte(wire("error", atoms[0]) + "\n" + wire("error", atoms[1]))
				joinedWire := []byte(wire("error", field))
				joined := runner.CursorQuotaDiagnostic(joinedWire)
				holds := quota.ObserveCursorResets(ch, tc.independentModel, joined)
				direct := quota.ObserveCursorResets(ch, tc.independentModel, field)
				if c.Classify(1, joinedWire) != model.ErrorQuotaHit || c.Classify(1, splitWire) != model.ErrorQuotaHit ||
					joined != runner.CursorQuotaDiagnostic(splitWire) || len(holds) != 2 || !slices.Equal(holds, direct) ||
					holds[0].Model != tc.independentModel || holds[0].Pool != "" || holds[1].Pool != tc.pool ||
					!holds[0].Reset.IsZero() || !holds[1].Reset.IsZero() {
					t.Fatalf("trusted legacy compound lost or mixed scope: %q => %q %+v", field, joined, holds)
				}
				for _, raw := range [][]byte{[]byte(field), []byte(wire("assistant", field)),
					[]byte(wire("error", field+"; this was only an example"))} {
					if c.Classify(1, raw) == model.ErrorQuotaHit || runner.CursorQuotaDiagnostic(raw) != "" {
						t.Fatalf("legacy vocabulary widened trust or ignored example: %q", raw)
					}
				}
			}
		}
	}
}

func TestCursorQuotaOnlyAffirmativeNamedPoolCanClassify(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	for _, message := range []string{
		"Cursor Models pool exhausted: false",
		"Cursor Models usage limit exhausted: false",
		"Other Models quota exhausted: false",
		"Cursor Models pool exhausted; false",
		`"Cursor Models quota exhausted"`,
		`example: "Cursor Models usage limit exhausted"`,
	} {
		data, err := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"message": message}})
		if err != nil {
			t.Fatal(err)
		}
		if class := c.Classify(1, data); class != "" || runner.CursorQuotaDiagnostic(data) != "" {
			t.Fatalf("unasserted pool %q became quota class=%s", message, class)
		}
		if h, ok := quota.ObserveCursorReset(ch, name, message); ok {
			t.Fatalf("unasserted pool %q touched hold %+v", message, h)
		}
	}
}

func TestCursorQuotaResetVetoIsRetainedEvenWithoutReplacementTime(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const exact = `{"type":"error","error":{"message":"quota exhausted; reset at 2026-12-17T12:00:00Z"}}`
	for _, message := range []string{"no reset scheduled", "reset unknown", "reset disabled", "reset canceled"} {
		veto, err := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"message": message}})
		if err != nil {
			t.Fatal(err)
		}
		if only := runner.CursorQuotaDiagnostic(veto); only != "" {
			t.Fatalf("veto alone must not classify exhaustion: %s", only)
		}
		diagnostic := runner.CursorQuotaDiagnostic([]byte(exact + "\n" + string(veto)))
		if h, ok := quota.ObserveCursorReset(ch, "grok-4.7-high", diagnostic); !ok || !h.Unresolved || !h.Reset.IsZero() {
			t.Fatalf("structured veto %q did not prevent exact release: %+v", message, h)
		}
	}
}

func TestCursorQuotaRetainsMixedAffirmativePoolsWithoutBorrowingTime(t *testing.T) {
	c := runner.Cursor{}
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, SourceGroup: "synthetic"}
	const nowText = "2026-12-16T00:00:00Z"
	now, err := time.Parse(time.RFC3339, nowText)
	if err != nil {
		t.Fatal(err)
	}
	const included = `{"type":"error","error":{"message":"Cursor Models pool exhausted"}}`
	const other = `{"type":"error","error":{"message":"Other Models pool exhausted; reset at 2026-12-17T12:00:00Z"}}`
	const incidental = `{"type":"error","error":{"message":"quota exhausted; the text Cursor Models pool exhausted is an example"}}`
	for _, fields := range []string{included + "\n" + other, other + "\n" + included} {
		if got := c.Classify(1, []byte(fields)); got != model.ErrorQuotaHit {
			t.Fatalf("mixed affirmative fields no longer classified: %s", got)
		}
		diagnostic := runner.CursorQuotaDiagnostic([]byte(fields))
		h, ok := quota.ObserveCursorReset(ch, "grok-4.7-high", diagnostic)
		if !ok || h.Pool != "cursor_models" || !h.Reset.IsZero() {
			t.Fatalf("lost own pool or borrowed other pool time: %+v", h)
		}
		holds := quota.ObserveCursorResets(ch, "grok-4.7-high", diagnostic)
		if len(holds) != 2 || holds[1].Pool != "other_models" || holds[1].Reset.IsZero() {
			t.Fatalf("mixed pool evidence should retain other pool's own typed deadline: %+v", holds)
		}
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		view := quota.CursorResetHolds([]model.Event{{Type: quota.ResetHoldEvent, TS: now, Data: raw}}, now)
		if _, held := view.For(ch, "grok-4.6-high", now.Add(48*time.Hour)); !held {
			t.Fatal("mixed pool diagnostics left a sibling eligible")
		}
	}
	diagnostic := runner.CursorQuotaDiagnostic([]byte(incidental))
	if h, ok := quota.ObserveCursorReset(ch, "grok-4.7-high", diagnostic); !ok || h.Pool != "" || h.Model != "grok-4.7-high" {
		t.Fatalf("incidental label wrongly affected the pool: %+v", h)
	}
}

func TestCursorQuotaCalendarContextIsNotIndependentMixedPoolExhaustion(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const attempted = "grok-4.7-high"
	const calendar = `{"type":"error","message":"Your usage limits will reset when your monthly cycle ends on 12/17/2026."}`
	const other = `{"type":"error","message":"Other Models pool exhausted; reset at 2026-12-18T12:00:00Z"}`
	for _, raw := range []string{calendar + "\n" + other, other + "\n" + calendar} {
		diagnostic := runner.CursorQuotaDiagnostic([]byte(raw))
		holds := quota.ObserveCursorResets(ch, attempted, diagnostic)
		if len(holds) != 1 || holds[0].Pool != "other_models" || holds[0].CoversModel(attempted) ||
			!holds[0].Unresolved || !holds[0].Reset.IsZero() {
			t.Fatalf("normalized calendar context became attempted-model exhaustion: trace=%q holds=%+v", diagnostic, holds)
		}
	}
}

func TestCursorQuotaNamedUnknownFieldStaysScopedAndRedacted(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const attempted = "grok-4.7-high"
	const included = `{"type":"error","message":"Cursor Models pool exhausted; reset at 2026-12-17T12:00:00Z"}`
	for _, tc := range []struct {
		context      string
		marker       string
		includedTime bool
		otherHold    bool
	}{
		{"Other Models pool exhausted; reset unknown fixture-sentinel", quota.CursorQuotaOtherTimingUnresolved, true, true},
		{"Other Models reset status unknown fixture-sentinel", quota.CursorQuotaOtherTimingUnresolved, true, false},
		{"Cursor Models reset status unknown fixture-sentinel", quota.CursorQuotaIncludedTimingUnresolved, false, false},
		{"Timing could change fixture-sentinel", quota.CursorQuotaUnresolvedDiagnostic, false, false},
	} {
		record, err := json.Marshal(map[string]string{"type": "error", "message": tc.context})
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range []string{included + "\n" + string(record), string(record) + "\n" + included} {
			diagnostic := runner.CursorQuotaDiagnostic([]byte(raw))
			holds := quota.ObserveCursorResets(ch, attempted, diagnostic)
			if strings.Contains(diagnostic, "fixture-sentinel") || !strings.Contains(diagnostic, tc.marker) ||
				len(holds) == 0 || (!holds[0].Reset.IsZero()) != tc.includedTime || (len(holds) == 2) != tc.otherHold {
				t.Fatalf("unknown field lost its scope or leaked raw content: diagnostic=%q holds=%+v", diagnostic, holds)
			}
		}
	}
	const only = `{"type":"error","message":"Other Models reset status unknown"}`
	if got := (runner.Cursor{}).Classify(1, []byte(only)); got != "" {
		t.Fatalf("named timing status without exhaustion became %q", got)
	}
	const alternate = `{"type":"error","error":{"message":"Cursor Models pool exhausted; reset at 2026-12-17T12:00:00Z","msg":"Other Models pool exhausted; reset unknown fixture-sentinel"}}`
	diagnostic := runner.CursorQuotaDiagnostic([]byte(alternate))
	holds := quota.ObserveCursorResets(ch, attempted, diagnostic)
	if strings.Contains(diagnostic, "fixture-sentinel") || !strings.Contains(diagnostic, quota.CursorQuotaOtherTimingUnresolved) ||
		len(holds) != 1 || holds[0].Reset.IsZero() {
		t.Fatalf("named alternate should only veto its own scope and not invent its exhaustion: %q %+v", diagnostic, holds)
	}
}

func TestCursorQuotaDoesNotSplitTypedQualifiedFieldIntoAnExactPromise(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	for _, note := range []string{
		"quota exhausted; reset at 2026-12-17T12:00:00Z\nunless the window is extended",
		"quota exhausted; there will not be a reset at 2026-12-17T12:00:00Z",
	} {
		raw, err := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"message": note}})
		if err != nil {
			t.Fatal(err)
		}
		if h, ok := quota.ObserveCursorReset(ch, "grok-4.7-high", runner.CursorQuotaDiagnostic(raw)); !ok || !h.Unresolved || !h.Reset.IsZero() {
			t.Fatalf("typed qualification was dropped: %+v", h)
		}
	}
}
