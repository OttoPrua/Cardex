package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
)

// Grok adapts the grok-build CLI. GoalMode selects the PTY /goal driver;
// LaunchSpec cannot carry requires, so the host sets this field.
// Prompt is the goal text Drive writes after the literal /goal.
// SessionDir is the grok session directory that holds goal/state.json and
// updates.jsonl. Completion and budget_limited are read from those files.
// The PTY ReadWriter does not carry completion or budget_limited: goal-mode
// Build is an interactive TUI. v1 observeNativeGrokGoal reads goal/state.json
// status and does not name a quota status. The quota terminal is the TUI's own
// rate-limit card, which v1 runHostedGrokGoal places on this PTY. Headless
// quota text is grokBuildLimitScanText, not that card. Crash is
// GrokProcessExit, supplied by the host after Wait; Drive cannot see it.
type Grok struct {
	GoalMode   bool
	Prompt     string
	SessionDir string
}

var _ Runner = Grok{}
var _ GoalRunner = Grok{}

// ForGoal turns on the PTY /goal driver for one launch. The session dir is
// GROK_HOME/sessions/<cwd>/<attempt id>, because the attempt id is passed as -s.
func (g Grok) ForGoal(l GoalLaunch) Runner {
	g.GoalMode = true
	g.Prompt = l.Prompt
	g.SessionDir = GrokGoalSessionDir(l.WorkDir, l.AttemptID)
	return g
}

// GoalFacts is the goal text and session dir this launch watched.
func (g Grok) GoalFacts() GoalFacts { return GoalFacts{Prompt: g.Prompt, SessionDir: g.SessionDir} }

// Drive terminals. Completion is a nil error. budget_limited is not completion.
var (
	ErrGrokBudgetLimited = ErrGoalBudgetLimited
	ErrGrokQuotaHit      = errors.New("grok goal quota_hit")
	ErrGrokCrash         = errors.New("goal executor crash")
	errGrokNoTerminal    = errors.New("grok goal: no terminal")
)

// GrokProcessExit is the host process-exit fact. Signaled and Signal come from
// WaitStatus after Wait (v1 grok.go process). A PTY line "signal: killed" is
// not this fact. Drive's ReadWriter cannot carry it.
type GrokProcessExit struct {
	Signaled bool
	Signal   int
}

// ConsumeGrokProcessExit reports a crash when WaitStatus was signaled with one
// of the signals whose Go names are v1's crash strings: quit, aborted, killed,
// bus error, segmentation fault. Other signals, including SIGTERM, are not.
func ConsumeGrokProcessExit(exit GrokProcessExit) (error, bool) {
	if !exit.Signaled {
		return nil, false
	}
	switch exit.Signal {
	case 3, 6, 9, 10, 11:
		return ErrGrokCrash, true
	default:
		return nil, false
	}
}

func (Grok) Name() string { return string(model.RunnerGrok) }

func (Grok) Capabilities() []string { return []string{"goal_mode"} }

func (g Grok) NeedsPTY() bool { return g.GoalMode }

func (Grok) WritablePaths() []string {
	var base []string
	if home := grokHome(); home != "" {
		base = []string{home}
	}
	return appendEnvDirs(base, envParent("GROK_LOG_FILE"), envDir("GROK_LOG_DIR"))
}

// grokHome is the existing GROK_HOME, or ~/.grok when that variable is unset.
// Goal launch env and WritablePaths both use this so one cannot replace the other.
func grokHome() string {
	if home := strings.TrimSpace(os.Getenv("GROK_HOME")); home != "" {
		return home
	}
	paths := userPath(".grok")
	if len(paths) == 0 {
		return ""
	}
	return paths[0]
}

// GrokGoalSessionDir is the directory this goal launch writes: GROK_HOME/sessions
// plus v1's cwd encoding and the session id passed as -s. An empty home or id
// returns an empty dir so Drive does not watch a path the CLI will not use.
func GrokGoalSessionDir(cwd, sessionID string) string {
	home := strings.TrimSpace(grokHome())
	sessionID = strings.TrimSpace(sessionID)
	if home == "" || sessionID == "" {
		return ""
	}
	return filepath.Join(home, "sessions", grokEncodeCwd(cwd), sessionID)
}

func grokEncodeCwd(cwd string) string {
	// grok percent-encodes ':' as well (a Windows cwd is stored as
	// "C%3A%5C..."); url.PathEscape leaves it, and ':' cannot appear in a
	// Windows file name.
	enc := strings.ReplaceAll(url.PathEscape(cwd), ":", "%3A")
	if len(enc) <= 255 {
		return enc
	}
	sum := sha256.Sum256([]byte(cwd))
	base := filepath.Base(strings.ReplaceAll(cwd, string(filepath.Separator), "-"))
	if base == "" || base == "." || base == "/" {
		base = "cwd"
	}
	if len(base) > 40 {
		base = base[:40]
	}
	return base + "-" + fmt.Sprintf("%x", sum[:8])
}

// promptArg is the prompt file's text. Cursor, Kimi, and AGY pass it on argv.
// Headless grok keeps the path on --prompt-file. An empty path is an empty prompt.
func promptArg(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Build returns write-capable argv with isolation supplied by the host.
// Grok's sandbox stays off to avoid nested macOS sandbox_init failures.
// Headless matches grokBuildProductArgs without --reasoning-effort
// (LaunchSpec has no effort). Goal mode matches
// manualGrokGoalArgs: interactive, --cwd, no --prompt-file.
func (g Grok) Build(spec LaunchSpec) ([]string, []string, error) {
	if g.GoalMode {
		return g.buildGoal(spec)
	}
	args := []string{
		"grok",
		"--no-auto-update",
		"--model", spec.Model,
		"--output-format", "streaming-json",
		"--sandbox", "none",
		"--permission-mode", "auto",
		"--no-memory", "--no-subagents", "--disable-web-search", "--verbatim",
		"--no-plan",
		"--prompt-file", spec.PromptPath,
	}
	var err error
	args, err = applyLaunchSpeed(args, spec, nil, false)
	if err != nil {
		return nil, nil, err
	}
	if grokPrivilegeWidening(args) {
		return nil, nil, fmt.Errorf("grok: privilege-widening flags")
	}
	args, err = withGrokApproval(args, spec.GrokApproval)
	if err != nil {
		return nil, nil, err
	}
	return args, nil, nil
}

// withGrokApproval appends the operator-chosen approval flags after the
// built-in argv passed the privilege check. --always-approve is added only
// here, only for mode always; nothing else may widen privileges.
func withGrokApproval(args []string, a GrokApproval) ([]string, error) {
	if err := a.Validate(); err != nil {
		return nil, err
	}
	return append(args, a.args()...), nil
}

func (g Grok) buildGoal(spec LaunchSpec) ([]string, []string, error) {
	args := []string{
		"grok",
		"--no-auto-update",
		"--model", spec.Model,
		"--sandbox", "none",
		"--permission-mode", "auto",
		"--no-memory", "--no-subagents", "--disable-web-search",
		"--no-plan",
	}
	if spec.WorkDir != "" {
		args = append(args, "--cwd", spec.WorkDir)
	}
	if id := strings.TrimSpace(spec.SessionID); id != "" {
		args = append(args, "-s", id)
	}
	args, err := applyLaunchSpeed(args, spec, nil, false)
	if err != nil {
		return nil, nil, err
	}
	if grokPrivilegeWidening(args) {
		return nil, nil, fmt.Errorf("grok: privilege-widening flags")
	}
	args, err = withGrokApproval(args, spec.GrokApproval)
	if err != nil {
		return nil, nil, err
	}
	env := []string{"GROK_WORKFLOWS=1", "GROK_DISABLE_AUTOUPDATER=1"}
	if paths := g.WritablePaths(); len(paths) > 0 {
		env = append([]string{"GROK_HOME=" + paths[0]}, env...)
	}
	return args, env, nil
}

func grokPrivilegeWidening(args []string) bool {
	return privilegeWidening(args, grokPrivilegeFlag, false, true)
}

func grokPrivilegeFlag(arg string) bool {
	switch arg {
	case "--always-approve", "--yolo", "--skip-permissions", "--dangerously-skip-permissions":
		return true
	default:
		return false
	}
}

// privilegeWidening rejects privilege flags in flag position. An option value
// is not a flag. positionalBody skips the final argv slot, which is the prompt
// text. checkPermission still rejects a privilege operand of --permission-mode.
func privilegeWidening(args []string, flag func(string) bool, positionalBody, checkPermission bool) bool {
	for i := 0; i < len(args); i++ {
		if positionalBody && i == len(args)-1 {
			break
		}
		arg := args[i]
		if checkPermission && arg == "--permission-mode" && i+1 < len(args) {
			switch args[i+1] {
			case "dontAsk", "bypassPermissions", "yolo", "always-approve":
				return true
			}
			i++
			continue
		}
		if optionTakesValue(arg) && i+1 < len(args) {
			i++
			continue
		}
		if flag(arg) {
			return true
		}
	}
	return false
}

func optionTakesValue(arg string) bool {
	switch arg {
	case "--model", "--output-format", "--sandbox", "--permission-mode",
		"--prompt-file", "--cwd", "--workspace", "--prompt", "--mode",
		"--effort", "--reasoning-effort", "-s":
		return true
	default:
		return false
	}
}

// grokGoalObserveEvery is how often Drive re-reads the session while a PTY
// Read is blocked. v1's hosted goal loop uses this same 100ms interval.
const grokGoalObserveEvery = 100 * time.Millisecond

// Drive writes the literal /goal and the prompt. Completion and budget_limited
// come from SessionDir, because goal-mode Build does not emit session JSON on
// the PTY. The session is polled while Read is blocked and checked again after
// EOF. A finished PTY line that is the interactive rate-limit card is
// ErrGrokQuotaHit. Headless stderr and headless error JSON are not that card.
// Crash is ConsumeGrokProcessExit.
func (g Grok) Drive(ctx context.Context, rw io.ReadWriter) error {
	if !g.GoalMode {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	line := "/goal"
	if g.Prompt != "" {
		line = "/goal " + strings.TrimRight(g.Prompt, "\r\n")
	}
	if _, err := io.WriteString(rw, line+"\r"); err != nil {
		return err
	}
	var pty []byte
	tmp := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if term, ok := ReadGrokGoalSession(g.SessionDir); ok {
			return term
		}
		n, err, term, termOK := readGoalChunk(ctx, rw, tmp, g.SessionDir)
		if termOK {
			return term
		}
		eof := errors.Is(err, io.EOF)
		if n > 0 {
			pty = append(pty, tmp[:n]...)
			if grokInteractiveQuotaTerminal(pty, g.Prompt, eof) {
				return ErrGrokQuotaHit
			}
		}
		// A reader can return the quota sentence with a nil error and no
		// newline, then 0, io.EOF. That empty read still finishes the tail.
		// It does not commit an uncommitted screen frame: the frame's own
		// synchronized-update end is what commits it.
		if n == 0 && eof && grokInteractiveQuotaLines(pty, g.Prompt, true) {
			return ErrGrokQuotaHit
		}
		if err != nil {
			if eof {
				break
			}
			return err
		}
	}
	if term, ok := ReadGrokGoalSession(g.SessionDir); ok {
		return term
	}
	return errGrokNoTerminal
}

// readGoalChunk waits for one Read. While that Read is blocked it polls the
// session and, on a terminal, returns termOK without waiting for Read.
func readGoalChunk(ctx context.Context, r io.Reader, buf []byte, sessionDir string) (int, error, error, bool) {
	type got struct {
		n   int
		err error
	}
	ch := make(chan got, 1)
	go func() {
		n, err := r.Read(buf)
		ch <- got{n, err}
	}()
	tick := time.NewTicker(grokGoalObserveEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err(), nil, false
		case res := <-ch:
			return res.n, res.err, nil, false
		case <-tick.C:
			if term, ok := ReadGrokGoalSession(sessionDir); ok {
				return 0, nil, term, true
			}
		}
	}
}

func (g Grok) Classify(exit int, output []byte) model.ErrorClass {
	if exit != 0 && strings.TrimSpace(string(output)) != strings.TrimSpace(g.Prompt) &&
		grokBalanceExhaustedMatch(output, g.Prompt) {
		return model.ErrorSubscriptionExhausted
	}
	if grokBudgetLimited(output, g.Prompt) {
		return model.ErrorBudgetLimited
	}
	if grokInteractiveQuotaTerminal(output, g.Prompt, true) {
		return model.ErrorQuotaHit
	}
	return classifyScanned(output, g.Prompt, grokQuotaRe, func(text string) model.ErrorClass {
		if strings.Contains(text, acceptedBootstrapBeforeProviderRefusal) {
			return model.ErrorRefusal
		}
		return ""
	})
}

func (Grok) ParseUsage(output []byte) model.Usage {
	return parseUsageAliases(output, usageSourceGrokBuildEnd, claudeUsageAliases)
}

// Regexes copied from v1 cmd/cardex (failure_class.go, runner.go, engines.go,
// grok.go, cursor.go, kimi.go, routing_policy.go). Quota is matched before
// the generic failure regexes, matching v1 isLimitHit running before
// classifyFailure. Crash is not a scanned phrase: "signal: killed" is v1's
// ExitError text, and ordinary transcripts contain lookalike words.
// ConsumeGrokProcessExit takes the host WaitStatus fact instead.
var (
	transportRe    = regexp.MustCompile(`(?i)connection (?:reset|refused|closed|error)|error sending request|i/o timeout|stream disconnect|no such host|network is unreachable|temporary failure in name resolution|disconnected before`)
	limitRe        = regexp.MustCompile(`(?i)usage limit|limit reached|out of extra usage|hit your (?:\w+ )?limit|limit will reset|out of usage credits|out of credits|/usage-credits|session limit`)
	engineQuotaRe  = regexp.MustCompile(`(?i)quota (?:exceeded|exhausted|reached)|insufficient quota|exceeded your .{0,24}quota|额度不足|额度已用完|配额不足|配额已用尽|余额不足|欠费`)
	grokQuotaRe    = regexp.MustCompile(`(?i)(?:^|[^0-9])429(?:[^0-9]|$)|too many requests|rate limit|usage limit|quota (?:exceeded|exhausted|reached)|insufficient (?:quota|credits)|out of (?:credits|usage)|额度(?:不足|已用完)|配额(?:不足|已用尽)|限额(?:不足|已用尽)`)
	cursorQuotaRe  = regexp.MustCompile(`(?i)(?:^|[^0-9])429(?:[^0-9]|$)|too many requests|rate limit|usage limit|quota (?:exceeded|exhausted|reached)|insufficient (?:quota|credits)|out of (?:credits|usage)|额度(?:不足|已用完)|配额(?:不足|已用尽)|限额(?:不足|已用尽)`)
	cursorPolicyRe = regexp.MustCompile(`(?i)actionrequired(?:error)?:.*review data policy|acknowledge .*data retention policy|review data policy`)
	kimiQuotaRe    = regexp.MustCompile(`(?i)(?:^|[^0-9])429(?:[^0-9]|$)|too many requests|rate limit|quota (?:exceeded|exhausted|reached)|insufficient (?:quota|credits)|usage limit|额度(?:不足|已用完)|配额(?:不足|已用尽)|限额(?:不足|已用尽)`)
	// plainQuotaLine is v1 policyPlainQuotaDiagnosticRe: a whole-line presemantic
	// quota diagnostic. A sentence that merely contains the words is not a line.
	plainQuotaLine = regexp.MustCompile(`(?i)^(?:error:\s*)?(?:(?:http(?:/\d(?:\.\d)?)?\s+)?429(?::\s*(?:too many requests|rate limit(?:ed)?|usage limit(?: reached)?|quota (?:exceeded|exhausted|reached)))?|too many requests|rate limit(?:ed)?|usage limit(?: reached)?|quota (?:exceeded|exhausted|reached)|insufficient (?:quota|credits)|out of (?:credits|usage)|额度(?:不足|已用完)|配额(?:不足|已用尽)|限额(?:不足|已用尽))$`)
	// plainTransportLine is v1 policyPlainTransportDiagnosticRe plus whole lines
	// transportRe already accepts (connection error/reset, disconnected before).
	plainTransportLine = regexp.MustCompile(`(?i)^(?:error:\s*)?(?:connection (?:reset(?: by peer)?|refused|closed|error)|socket (?:closed|error)|error sending request|tls (?:handshake|error)|unexpected eof|disconnected before(?: (?:receiving )?(?:a )?response)?|i/o timeout|econn(?:reset|refused)|stream disconnect|no route to host|network is unreachable|host is unreachable|temporary failure in name resolution|no such host|dns (?:lookup|resolution) (?:failed|error)|getaddrinfo\s+(?:enotfound|eai_again)(?:\s+[a-z0-9._:-]+)?|dial tcp:\s*lookup\s+[a-z0-9._-]+(?:\s+on\s+[^:;]+)?:\s*no such host|(?:read|write) tcp [^;]+:\s*(?:connection reset by peer|i/o timeout))$`)
	plainTimeoutLine   = regexp.MustCompile(`(?i)^(?:(?:error|grok_build_process_error|codex_error|remote_codex_error):\s*)?(?:(?:步骤超时|远程步骤超时|远端步骤超时)[（(][^)）]*[)）]|context deadline exceeded|deadline exceeded \()$`)
	// grokRateRetryStatusLine is the grok 1.0.40 interactive status row painted
	// after an empty HTTP 429. The trailing class is that row's chrome
	// (timers, ⇣token count, [stop]). A sentence that continues after the
	// status is not the row.
	grokRateRetryStatusLine = regexp.MustCompile(`^Rate limited \| Retrying \(attempt [0-9]+\)\.\.\.[0-9.s ⇣k\[\]top]*$`)
)

// acceptedBootstrapBeforeProviderRefusal is the exact PTY line v1 records.
const acceptedBootstrapBeforeProviderRefusal = "Grok hook write-deny ensure failed: cannot create managed_config.toml: Operation not permitted; named profile refused with protections missing"

const (
	usageSourceGrokBuildEnd = "grok_build_end"
	usageSourceCursorResult = "cursor_result"
	usageSourceAntigravity  = "antigravity_result"
)

// appendEnvDirs keeps base and adds directories already named by the process.
// An empty value adds nothing.
func appendEnvDirs(base []string, dirs ...string) []string {
	out := append([]string{}, base...)
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		out = append(out, dir)
	}
	return out
}

func envDir(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}

func envParent(key string) string {
	v := envDir(key)
	if v == "" {
		return ""
	}
	return filepath.Dir(v)
}

func userPath(name string) []string {
	home, err := proc.UserHome()
	if err != nil {
		return nil
	}
	home = strings.TrimSpace(home)
	if home == "" {
		return nil
	}
	return []string{filepath.Join(home, name)}
}

func classifyScanned(output []byte, prompt string, quota *regexp.Regexp, before func(string) model.ErrorClass) model.ErrorClass {
	text := errorScan(output, prompt)
	if before != nil {
		if cls := before(text); cls != "" {
			return cls
		}
	}
	switch {
	case quota != nil && quota.MatchString(text):
		return model.ErrorQuotaHit
	case authClassRe.MatchString(text):
		return model.ErrorAuthFailed
	case unavailableClassRe.MatchString(text):
		return model.ErrorUnavailable
	case permissionClassRe.MatchString(text):
		return model.ErrorPermissionDenied
	case timeoutClassRe.MatchString(text):
		return model.ErrorTimeout
	case transportRe.MatchString(text):
		return model.ErrorTransport
	default:
		return ""
	}
}

// errorScan collects explicit error-record fields and whole-line diagnostics.
// Body and the /goal echo are not error facts. The echo is Grok.Prompt when
// that text is present, otherwise the /goal line and the plain lines after it.
// A blank line does not end that span, and neither does a fixed line count.
// A line already consumed as that known prompt is never a diagnostic, JSON
// included. A complete JSON error record outside that span is still scanned.
// Assistant JSON and an unfinished record are not error facts. The caller
// passes the whole capture, so the last line is at EOF even without a newline.
// A nested error object contributes the first non-empty of message, msg,
// text, and type. One complete JSON document contributes only its top-level
// error fields, so a nested object on its own line is not a JSONL record.
// Anything else stays JSONL, and a known prompt echo is not a fact.
func errorScan(output []byte, prompt string) string {
	return scanOutput(output, prompt)
}

func scanOutput(output []byte, prompt string) string {
	if completeJSONObject(output) {
		return strings.Join(documentErrorFields(output, prompt), "\n")
	}
	var parts []string
	walkNonEchoLines(output, prompt, func(line string) {
		if heldJSONRecord(line) {
			return
		}
		var obj map[string]any
		if line[0] == '{' && json.Unmarshal([]byte(line), &obj) == nil && len(obj) > 0 {
			parts = append(parts, errorFields(obj)...)
			return
		}
		if plainDiagnostic(line) {
			parts = append(parts, line)
		}
	})
	return strings.Join(parts, "\n")
}

// completeJSONObject is one JSON object, including a pretty-printed one.
// Nested values inside it are not separate records.
func completeJSONObject(output []byte) bool {
	trim := bytes.TrimSpace(output)
	if len(trim) == 0 || trim[0] != '{' || !bytes.Contains(trim, []byte("\n")) || !json.Valid(trim) {
		return false
	}
	var obj map[string]any
	return json.Unmarshal(trim, &obj) == nil && len(obj) > 0
}

// documentErrorFields reads one complete multi-line JSON document. A single
// line is already handled by the line walk. The document is not read when it
// is the known prompt echo.
func documentErrorFields(output []byte, prompt string) []string {
	trim := bytes.TrimSpace(output)
	if len(trim) == 0 || trim[0] != '{' || !bytes.Contains(trim, []byte("\n")) || !json.Valid(trim) {
		return nil
	}
	if prompt != "" {
		echo := "/goal " + strings.TrimRight(prompt, "\r\n")
		echo = strings.TrimRight(strings.ReplaceAll(echo, "\r\n", "\n"), "\r")
		if strings.TrimSpace(string(trim)) == strings.TrimSpace(echo) {
			return nil
		}
	}
	var obj map[string]any
	if json.Unmarshal(trim, &obj) != nil || len(obj) == 0 {
		return nil
	}
	return errorFields(obj)
}

// goalPromptEchoLines is the echo Drive writes for a known prompt:
// "/goal" or "/goal " plus the prompt, with internal newlines kept.
// An empty prompt is not a span; the caller then uses the /goal line itself.
func goalPromptEchoLines(prompt string) []string {
	if prompt == "" {
		return nil
	}
	written := "/goal " + strings.TrimRight(prompt, "\r\n")
	written = strings.ReplaceAll(written, "\r\n", "\n")
	written = strings.TrimRight(written, "\r")
	parts := strings.Split(written, "\n")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return parts
}

// jsonErrorRecord is one complete JSON object that carries an error field.
// It is a diagnostic source, not prompt text.
func jsonErrorRecord(line string) bool {
	if line == "" || line[0] != '{' || !json.Valid([]byte(line)) {
		return false
	}
	var obj map[string]any
	if json.Unmarshal([]byte(line), &obj) != nil || len(obj) == 0 {
		return false
	}
	return errorObject(obj)
}

// walkNonEchoLines yields finished lines that are not the echo.
// When prompt is the text Drive wrote, that span is the echo, including
// blank lines inside it. Otherwise a /goal line opens an echo that runs
// through later plain lines; a blank line does not close it, and the walk
// does not stop after a fixed number of lines. A line consumed as the known
// prompt is not yielded, even when it is a JSON error record or any other
// JSON object. A complete JSON error record outside that span is yielded.
// The last line is finished: Classify sees the whole capture.
// scanLine is one finished row. cutOff means the frame dropped a tail, so
// the visible text is not a finished diagnosis. The echo walk still sees it.
type scanLine struct {
	text   string
	cutOff bool
}

func splitScanLines(output []byte) []scanLine {
	var lines []scanLine
	rest := output
	for len(rest) > 0 {
		raw := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			raw = rest[:i]
			rest = rest[i+1:]
		} else {
			rest = nil
		}
		line := strings.TrimSpace(strings.TrimRight(string(raw), "\r"))
		lines = append(lines, scanLine{text: line})
	}
	return lines
}

func walkNonEchoLines(output []byte, prompt string, fn func(line string)) {
	walkScanLines(splitScanLines(output), prompt, func(line scanLine) {
		fn(line.text)
	})
}

// echoWalk is the echo and body-source walk. A known prompt span is the
// echo. With no prompt, a /goal line opens an echo through later plain lines.
// A blank line does not close it. A complete JSON error record outside that
// span is still yielded. Screen rows and prompt lines share strings.TrimSpace,
// so a display indent is the same line. The screen keeps this walk as rows
// scroll off. A later redraw of the known prompt is that echo again. A row
// whose tail the frame dropped still consumes the echo line it prefixes, so
// a prompt that has left the display does not stay open. A row that scrolls
// off in order is not a residual tail: a boundary finished that way stays
// closed, and a later independent diagnostic stays outside that echo. A row
// that scrolls off after a cursor-addressed redraw still gets the head/tail
// check, so that redraw is not taken as the original echo's tail. When the
// first and last prompt lines are the same text, the pending tail is held.
// The next rows decide whether it closed that open echo or began a redraw.
// The next echo keeps its first line.
type echoWalk struct {
	echoLines     []string
	echoIdx       int
	matchedPrompt bool
	inEcho        bool
	// noRestart keeps a failed leftover-redraw replay from opening the echo again.
	noRestart bool
	// leftover is an open echo whose prefix has scrolled off. Its pending tail
	// is the only row that is ambiguous with a redraw head.
	leftover bool
	// specHold is the pending tail row, plus any prefix of a redraw that
	// started with it, while head and tail text are the same.
	specHold bool
	spec     []scanLine
}

func newEchoWalk(prompt string) echoWalk {
	return echoWalk{echoLines: goalPromptEchoLines(prompt)}
}

func (w *echoWalk) feed(item scanLine, fn func(scanLine)) {
	w.consume(item, fn, true)
}

// feedScrolled consumes a row that has left the frame. An in-order row is
// not held as a residual tail. fromRedraw is a row a cursor-addressed write
// produced: that row still gets the head/tail check. A boundary already
// closed in order stays closed, because holdHeadTail requires an open leftover.
func (w *echoWalk) feedScrolled(item scanLine, fromRedraw bool) {
	w.consume(item, nil, fromRedraw)
}

func (w *echoWalk) consume(item scanLine, fn func(scanLine), probeResidual bool) {
	item.text = strings.TrimSpace(item.text)
	// An open speculation has to see the next row, including one that has
	// since scrolled. probeResidual only decides whether this row may start one.
	if w.specHold {
		w.feedSpec(item, fn)
		return
	}
	if probeResidual && w.holdHeadTail(item) {
		w.specHold = true
		w.spec = []scanLine{item}
		return
	}
	line := item.text
	if w.takeEcho(line, item.cutOff) {
		return
	}
	if !w.matchedPrompt && w.echoIdx == 0 && goalEchoLine(line) {
		w.inEcho = true
		return
	}
	if jsonErrorRecord(line) {
		w.inEcho = false
		if fn != nil {
			fn(item)
		}
		return
	}
	if w.inEcho && !w.matchedPrompt {
		return
	}
	if line == "" || fn == nil {
		return
	}
	fn(item)
}

// takeEcho consumes line when it is the next known prompt row, or a redraw
// of that prompt after an earlier copy already matched. A cut-off row still
// counts when the visible cells are the prefix of the echo line the frame
// shortened. An empty redraw does not restart the prompt.
func (w *echoWalk) takeEcho(line string, cutOff bool) bool {
	if len(w.echoLines) == 0 {
		return false
	}
	idx := -1
	if w.echoIdx < len(w.echoLines) && echoRowMatch(w.echoLines[w.echoIdx], line, cutOff) {
		idx = w.echoIdx
	} else if !w.noRestart && line != "" && w.echoIdx > 0 && echoRowMatch(w.echoLines[0], line, cutOff) {
		idx = 0
	}
	if idx < 0 {
		return false
	}
	w.echoIdx = idx + 1
	w.inEcho = w.echoIdx < len(w.echoLines)
	w.matchedPrompt = w.echoIdx == len(w.echoLines)
	if w.matchedPrompt {
		w.leftover = false
	}
	return true
}

// holdHeadTail is true when a scrolled leftover tail matches and that row's
// text is also the first row. A boundary already consumed in order is not a
// leftover: holding it would drop the next echo's first line or pull a later
// diagnostic back into the old echo.
func (w *echoWalk) holdHeadTail(item scanLine) bool {
	n := len(w.echoLines)
	if !w.leftover || n < 2 || w.echoLines[0] != w.echoLines[n-1] || w.echoIdx != n-1 {
		return false
	}
	return echoRowMatch(w.echoLines[n-1], item.text, item.cutOff)
}

func (w *echoWalk) feedSpec(item scanLine, fn func(scanLine)) {
	next := len(w.spec)
	if next < len(w.echoLines) && echoRowMatch(w.echoLines[next], item.text, item.cutOff) {
		buf := make([]scanLine, next+1)
		copy(buf, w.spec)
		buf[next] = item
		w.spec = buf
		if len(w.spec) == len(w.echoLines) {
			// A full leftover redraw closes that echo. Lines past this
			// boundary are not part of the match.
			w.specHold = false
			w.spec = nil
			w.echoIdx = len(w.echoLines)
			w.inEcho = false
			w.matchedPrompt = true
			w.leftover = false
		}
		return
	}
	w.abandonSpec(fn, item, true)
}

// abandonSpec treats the held row as the old tail, then replays any
// following rows that were only a prefix of a redraw.
func (w *echoWalk) abandonSpec(fn func(scanLine), extra scanLine, haveExtra bool) {
	rest := append([]scanLine(nil), w.spec[1:]...)
	w.specHold = false
	w.spec = nil
	n := len(w.echoLines)
	w.echoIdx = n
	w.inEcho = false
	w.matchedPrompt = n > 0
	// The held row closed the leftover echo. Replay must not reopen it on
	// the failed prefix; the extra row is past that boundary.
	w.leftover = false
	w.noRestart = true
	for _, line := range rest {
		w.feed(line, fn)
	}
	w.noRestart = false
	if haveExtra {
		w.feed(extra, fn)
	}
}

func (w *echoWalk) flush(fn func(scanLine)) {
	if !w.specHold {
		return
	}
	w.abandonSpec(fn, scanLine{}, false)
}

func echoRowMatch(want, line string, cutOff bool) bool {
	if line == want {
		return true
	}
	if !cutOff || line == "" || len(line) >= len(want) {
		return false
	}
	return strings.HasPrefix(want, line)
}

func walkScanLines(lines []scanLine, prompt string, fn func(line scanLine)) {
	w := newEchoWalk(prompt)
	for _, item := range lines {
		w.feed(item, fn)
	}
	w.flush(fn)
}

var grokBalanceExhausted = regexp.MustCompile(`(?im)^(?:error:\s*)?api error \(status 402 payment required\): grok build usage balance exhausted\.?[ \t]*$`)

func plainDiagnostic(line string) bool {
	switch {
	case plainQuotaLine.MatchString(line), plainTransportLine.MatchString(line), plainTimeoutLine.MatchString(line):
		return true
	case cursorUsageExhaustion.MatchString(line):
		return true
	case line == acceptedBootstrapBeforeProviderRefusal:
		return true
	case labeledDiagnostic(line, authClassRe), labeledDiagnostic(line, permissionClassRe), labeledDiagnostic(line, cursorPolicyRe):
		return true
	default:
		return false
	}
}

func labeledDiagnostic(line string, re *regexp.Regexp) bool {
	loc := re.FindStringIndex(line)
	if loc == nil || !allowedLabelPrefix(line[:loc[0]]) {
		return false
	}
	prefix, suffix := line[:loc[0]], line[loc[1]:]
	matched := line[loc[0]:loc[1]]
	if hasCJK(matched) && strings.TrimSpace(suffix) != "" {
		return false
	}
	if strings.TrimSpace(prefix) != "" && !whitelistedLabel(prefix) && strings.TrimSpace(suffix) != "" {
		return false
	}
	if hasCJK(suffix) && !hasCJK(matched) {
		return false
	}
	return true
}

func allowedLabelPrefix(s string) bool {
	if strings.TrimSpace(s) == "" {
		return true
	}
	return knownDiagnosticLabel(s)
}

// knownDiagnosticLabel is a source label v1 already emits on a diagnostic
// line. An arbitrary token such as 示例 is body text.
func knownDiagnosticLabel(s string) bool {
	s = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s), ":"))
	switch strings.ToLower(s) {
	case "error", "grok_build_process_error", "codex_error", "remote_codex_error", "认证错误":
		return true
	default:
		return false
	}
}

func whitelistedLabel(s string) bool {
	s = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s), ":"))
	switch strings.ToLower(s) {
	case "error", "grok_build_process_error", "codex_error", "remote_codex_error":
		return true
	default:
		return false
	}
}

func hasCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fff {
			return true
		}
	}
	return false
}

// goalEchoLine is the /goal command the driver writes, echoed by the TUI.
func goalEchoLine(line string) bool {
	s := strings.TrimSpace(line)
	return s == "/goal" || strings.HasPrefix(s, "/goal ")
}

func cutScanLine(rest []byte) (line string, next []byte, last bool) {
	if i := bytes.IndexByte(rest, '\n'); i >= 0 {
		return string(rest[:i]), rest[i+1:], false
	}
	return string(rest), nil, true
}

// heldJSONRecord is an unfinished or invalid JSON value. It is not an error fact.
func heldJSONRecord(line string) bool {
	if line == "" {
		return false
	}
	switch line[0] {
	case '{', '[':
		return !json.Valid([]byte(line))
	default:
		return false
	}
}

func errorFields(obj map[string]any) []string {
	if !errorObject(obj) {
		return nil
	}
	var parts []string
	for _, key := range []string{"message", "error", "result", "content"} {
		if key == "error" {
			parts = append(parts, errorValueText(obj[key])...)
			continue
		}
		if s, ok := stringValue(obj[key]); ok && strings.TrimSpace(s) != "" {
			parts = append(parts, strings.TrimSpace(s))
		}
	}
	return parts
}

// errorValueText is a string error, or the first non-empty of message, msg,
// text, and type inside an error object. Later siblings are not appended.
// v1 antigravityErrorText uses that same fallback.
func errorValueText(v any) []string {
	if s, ok := stringValue(v); ok && strings.TrimSpace(s) != "" {
		return []string{strings.TrimSpace(s)}
	}
	nested, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{"message", "msg", "text", "type"} {
		if s, ok := stringValue(nested[key]); ok && strings.TrimSpace(s) != "" {
			return []string{strings.TrimSpace(s)}
		}
	}
	return nil
}

func errorObject(obj map[string]any) bool {
	if s, ok := stringValue(obj["type"]); ok && strings.EqualFold(s, "error") {
		return true
	}
	if s, ok := stringValue(obj["role"]); ok && strings.EqualFold(s, "error") {
		return true
	}
	if b, ok := obj["is_error"].(bool); ok && b {
		return true
	}
	if _, ok := obj["error"]; ok && obj["error"] != nil {
		return true
	}
	return false
}

func stringValue(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func grokBudgetLimited(output []byte, prompt string) bool {
	status, ok := goalUpdatedStatus(output, prompt)
	return ok && strings.EqualFold(strings.TrimSpace(status), "budget_limited")
}

// grokInteractiveQuotaLine is the grok TUI rate-limit card, not a headless
// stderr line. The sentences are the pager and shell string table in the grok
// CLI (crates/codegen/xai-grok-pager/src/app/mod.rs next to "Rate limited",
// and the shell billing sentences beside it). v1 runHostedGrokGoal puts that
// TUI on the PTY. Apostrophes in the longer sentences are U+2019.
func grokInteractiveQuotaLine(line string) bool {
	switch strings.TrimSpace(line) {
	case "You've hit the rate limit for your plan.",
		"You\u2019ve hit the rate limit for your plan. Upgrade your account or try again later.",
		"You\u2019ve hit your team\u2019s API rate limit. Ask a team admin to purchase more credits for higher limits, or try again later. See https://docs.x.ai/developers/rate-limits#rate-limit-tiers",
		"You\u2019ve reached your free Grok Build usage limit for now. Get SuperGrok for much higher limits, or try again later: https://grok.com/supergrok?referrer=grok-build",
		"You\u2019ve hit the credit limit for your plan.",
		"You\u2019ve hit your spending cap.",
		"You hit your free usage limit.",
		"You hit your weekly limit.",
		"out of credits or over your spending limit. Add credits and retry.":
		return true
	default:
		return false
	}
}

// grokInteractiveQuotaTerminal reports the interactive quota card on a
// finished line that is not the known prompt echo, or on a committed TUI
// frame. finishTail treats a capture's last line and the screen's current
// frame as finished; a streaming read leaves an unfinished tail unmatched.
// Newline sentences are the pager card. A cursor-addressed frame commits
// at ESC[?2026l. testdata/grok_goal_quota_screen.bin is that frame.
func grokInteractiveQuotaTerminal(output []byte, prompt string, finishTail bool) bool {
	return grokInteractiveQuotaLines(output, prompt, finishTail) ||
		grokInteractiveQuotaScreen(output, prompt, finishTail)
}

func grokInteractiveQuotaLines(output []byte, prompt string, finishTail bool) bool {
	if !finishTail {
		i := bytes.LastIndexByte(output, '\n')
		if i < 0 {
			return false
		}
		output = output[:i+1]
	}
	hit := false
	walkNonEchoLines(output, prompt, func(line string) {
		if grokInteractiveQuotaLine(line) || grokRateRetryStatus(line) {
			hit = true
		}
	})
	return hit
}

// grokRateRetryStatus is the cursor-addressed "Rate limited | Retrying" row
// after a leading spinner. The row is the whole status, not prose that
// mentions those words.
func grokRateRetryStatus(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" {
		return false
	}
	r, size := utf8.DecodeRuneInString(s)
	if size > 0 && r >= 0x2800 && r <= 0x28FF {
		s = strings.TrimSpace(s[size:])
	}
	return grokRateRetryStatusLine.MatchString(s)
}

const (
	grokGoalScreenRows = 24
	grokGoalScreenCols = 80
)

// grokScreen is the 24×80 frame a committed quota transcript uses.
// One rune is one cell. A printable rune past column 80 is dropped and that
// row is not a finished diagnosis. The cells still on the row stand in for
// the dropped tail. The truncation flag clears only after a later redraw
// overwrites every one of those cells. Writing column 80 alone does not.
// walk keeps echo progress for rows that have scrolled off.
// A synchronized update end (ESC[?2026l) commits the frame.
type grokScreen struct {
	cell     []rune
	overflow [grokGoalScreenRows]bool
	tail     [grokGoalScreenRows][grokGoalScreenCols]bool
	// redrawn marks a row whose current text was written after a CUP that
	// moved the cursor. When that row scrolls off it is a redraw, not the
	// original echo's in-order tail.
	redrawn [grokGoalScreenRows]bool
	// addressed stays set after a CUP that moves the cursor, until a newline
	// advances in order. A CUP onto the cell the cursor already occupies is
	// a sequential write and does not set it.
	addressed bool
	r, c      int
	walk      echoWalk
}

func newGrokScreen() *grokScreen {
	s := &grokScreen{cell: make([]rune, grokGoalScreenRows*grokGoalScreenCols)}
	for i := range s.cell {
		s.cell[i] = ' '
	}
	return s
}

func (s *grokScreen) put(ch rune) {
	switch ch {
	case '\n':
		s.addressed = false
		s.r++
		s.c = 0
		if s.r >= grokGoalScreenRows {
			// This row has left. An in-order row is the original echo's tail.
			// A cursor-addressed redraw of that row is not.
			s.walk.feedScrolled(scanLine{text: s.rowString(0), cutOff: s.overflow[0]}, s.redrawn[0])
			if s.walk.echoIdx > 0 && !s.walk.matchedPrompt {
				s.walk.leftover = true
			}
			copy(s.cell, s.cell[grokGoalScreenCols:])
			for i := (grokGoalScreenRows - 1) * grokGoalScreenCols; i < len(s.cell); i++ {
				s.cell[i] = ' '
			}
			copy(s.overflow[:grokGoalScreenRows-1], s.overflow[1:])
			s.overflow[grokGoalScreenRows-1] = false
			copy(s.tail[:grokGoalScreenRows-1], s.tail[1:])
			s.tail[grokGoalScreenRows-1] = [grokGoalScreenCols]bool{}
			copy(s.redrawn[:grokGoalScreenRows-1], s.redrawn[1:])
			s.redrawn[grokGoalScreenRows-1] = false
			s.r = grokGoalScreenRows - 1
		}
		return
	case '\r':
		s.c = 0
		return
	}
	if ch < ' ' || s.r < 0 || s.c < 0 || s.r >= grokGoalScreenRows {
		return
	}
	if s.addressed {
		s.redrawn[s.r] = true
	}
	if s.c >= grokGoalScreenCols {
		s.cutRow(s.r)
		return
	}
	s.cell[s.r*grokGoalScreenCols+s.c] = ch
	written := s.c
	s.c++
	s.wroteCell(s.r, written)
}

// cutRow marks row truncated. Every visible cell stands in for the dropped
// tail until a later write replaces it.
func (s *grokScreen) cutRow(row int) {
	s.overflow[row] = true
	for c := range s.tail[row] {
		s.tail[row][c] = true
	}
}

// wroteCell clears the truncation flag only once this redraw has replaced
// every cell that still stands in for the dropped tail.
func (s *grokScreen) wroteCell(row, col int) {
	if !s.overflow[row] {
		return
	}
	s.tail[row][col] = false
	for _, still := range s.tail[row] {
		if still {
			return
		}
	}
	s.overflow[row] = false
}

func (s *grokScreen) cup(body string) {
	row, col := 1, 1
	if body != "" {
		parts := strings.Split(body, ";")
		row = vtParam(parts[0])
		if len(parts) > 1 {
			col = vtParam(parts[1])
		}
	}
	nr, nc := row-1, col-1
	// Naming the cell the cursor already occupies does not change the echo
	// source. Marking it addressed would reopen a boundary consumed in order.
	if nr == s.r && nc == s.c {
		return
	}
	s.r = nr
	s.c = nc
	s.addressed = true
}

func vtParam(s string) int {
	if s == "" {
		return 1
	}
	n := 0
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return 1
		}
		n = n*10 + int(ch-'0')
	}
	if n == 0 {
		return 1
	}
	return n
}

func (s *grokScreen) rowString(row int) string {
	raw := s.cell[row*grokGoalScreenCols : (row+1)*grokGoalScreenCols]
	end := len(raw)
	for end > 0 && raw[end-1] == ' ' {
		end--
	}
	if end == 0 {
		return ""
	}
	return string(raw[:end])
}

// showsInteractiveQuota reads the committed frame with the same echo and
// body-source walk as the line scanner. Rows that already scrolled off stay
// in s.walk, and a redraw of the known prompt matches that echo again. A row
// whose tail the frame dropped is not a finished quota diagnosis.
func (s *grokScreen) showsInteractiveQuota() bool {
	w := s.walk
	hit := false
	yield := func(line scanLine) {
		if line.cutOff {
			return
		}
		if grokInteractiveQuotaLine(line.text) || grokRateRetryStatus(line.text) {
			hit = true
		}
	}
	for row := 0; row < grokGoalScreenRows; row++ {
		w.feed(scanLine{text: s.rowString(row), cutOff: s.overflow[row]}, yield)
	}
	w.flush(yield)
	return hit
}

// grokInteractiveQuotaScreen replays PTY bytes onto a 24×80 frame. A
// committed synchronized update can carry the quota status. finishTail also
// reads the frame left on screen at EOF. Cursor-addressed redraws stay in
// the byte stream; this walk is what consumes them.
func grokInteractiveQuotaScreen(output []byte, prompt string, finishTail bool) bool {
	s := newGrokScreen()
	s.walk = newEchoWalk(prompt)
	hit := false
	commit := func() {
		if !hit && s.showsInteractiveQuota() {
			hit = true
		}
	}
	i := 0
	for i < len(output) && !hit {
		if output[i] != 0x1b {
			r, size := utf8.DecodeRune(output[i:])
			if r == utf8.RuneError && size == 1 {
				i++
				continue
			}
			s.put(r)
			i += size
			continue
		}
		if i+1 >= len(output) {
			break
		}
		switch output[i+1] {
		case ']':
			j := i + 2
			for j < len(output) && output[j] != 0x07 && output[j] != 0x1b {
				j++
			}
			if j < len(output) && output[j] == 0x07 {
				j++
			} else if j+1 < len(output) && output[j] == 0x1b && output[j+1] == '\\' {
				j += 2
			}
			i = j
		case '[':
			j := i + 2
			for j < len(output) && (output[j] < 0x40 || output[j] > 0x7e) {
				j++
			}
			if j >= len(output) {
				i = len(output)
				break
			}
			body := string(output[i+2 : j])
			final := output[j]
			i = j + 1
			if final == 'H' && !strings.HasPrefix(body, "?") {
				s.cup(body)
			} else if final == 'l' && body == "?2026" {
				commit()
			}
		default:
			i += 2
		}
	}
	if finishTail {
		commit()
	}
	return hit
}

// goalUpdatedStatus reads status only from a complete session update whose
// sessionUpdate is goal_updated, at params.update.status. An arbitrary or
// nested status field is not that position. An unfinished record is not read.
// A line consumed as the known prompt is not that update, JSON included.
// One complete JSON document contributes only that update on the document
// object itself. A nested goal_updated line inside it is not a JSONL record.
// Anything else stays JSONL, and a known prompt echo is not a budget fact.
func goalUpdatedStatus(output []byte, prompt string) (string, bool) {
	if completeJSONObject(output) {
		return documentGoalStatus(output, prompt)
	}
	echoLines := goalPromptEchoLines(prompt)
	echoIdx := 0
	rest := output
	var status string
	found := false
	for len(rest) > 0 {
		line, next, _ := cutScanLine(rest)
		rest = next
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if echoIdx < len(echoLines) && line == echoLines[echoIdx] {
			echoIdx++
			continue
		}
		if line == "" || heldJSONRecord(line) || line[0] != '{' {
			continue
		}
		var rec struct {
			Params struct {
				Update struct {
					SessionUpdate string `json:"sessionUpdate"`
					Status        string `json:"status"`
				} `json:"update"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec.Params.Update.SessionUpdate != "goal_updated" {
			continue
		}
		found = true
		status = rec.Params.Update.Status
	}
	return status, found
}

// documentGoalStatus reads params.update on one complete document. The
// document is not a budget fact when it is the known prompt echo.
func documentGoalStatus(output []byte, prompt string) (string, bool) {
	trim := bytes.TrimSpace(output)
	if prompt != "" {
		echo := "/goal " + strings.TrimRight(prompt, "\r\n")
		echo = strings.TrimRight(strings.ReplaceAll(echo, "\r\n", "\n"), "\r")
		if strings.TrimSpace(string(trim)) == strings.TrimSpace(echo) {
			return "", false
		}
	}
	var rec struct {
		Params struct {
			Update struct {
				SessionUpdate string `json:"sessionUpdate"`
				Status        string `json:"status"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(trim, &rec) != nil {
		return "", false
	}
	if rec.Params.Update.SessionUpdate != "goal_updated" {
		return "", false
	}
	return rec.Params.Update.Status, true
}

// ReadGrokGoalSession reports a goal terminal from v1's session channel:
// goal/state.json agreed with the last goal_updated line in updates.jsonl.
// Completion is a nil error. A session/update line that is not in these files
// is not a terminal. dir empty means the host has not supplied the session.
func ReadGrokGoalSession(dir string) (error, bool) {
	if strings.TrimSpace(dir) == "" {
		return nil, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, "goal", "state.json"))
	if err != nil {
		return nil, false
	}
	var st struct {
		GoalID                string `json:"goal_id"`
		Status                string `json:"status"`
		LastClassifierVerdict string `json:"last_classifier_verdict"`
	}
	if json.Unmarshal(raw, &st) != nil || strings.TrimSpace(st.GoalID) == "" {
		return nil, false
	}
	finalStatus, finalVerdict, sessionID, ok := finalGoalUpdate(filepath.Join(dir, "updates.jsonl"), st.GoalID)
	if !ok || !strings.EqualFold(strings.TrimSpace(finalStatus), strings.TrimSpace(st.Status)) {
		return nil, false
	}
	stateVerdict := strings.TrimSpace(st.LastClassifierVerdict)
	if stateVerdict != "" && finalVerdict != "" && !strings.EqualFold(stateVerdict, finalVerdict) {
		return nil, false
	}
	if !summaryAgrees(filepath.Join(dir, "summary.json"), sessionID) {
		return nil, false
	}
	switch strings.ToLower(strings.TrimSpace(st.Status)) {
	case "budget_limited":
		return ErrGrokBudgetLimited, true
	case "complete":
		if strings.EqualFold(stateVerdict, "achieved") && strings.EqualFold(finalVerdict, "achieved") {
			return nil, true
		}
		return nil, false
	default:
		return nil, false
	}
}

func finalGoalUpdate(path, goalID string) (status, verdict, sessionID string, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", false
	}
	// A complete document exposes only its top-level goal update. A nested
	// goal_updated object on its own line is not the session's final update.
	// JSONL is everything else.
	if completeJSONObject(raw) {
		return agreedGoalUpdate(bytes.TrimSpace(raw), goalID)
	}
	rest := raw
	matched := false
	for len(rest) > 0 {
		line, next, _ := cutScanLine(rest)
		rest = next
		line = strings.TrimSpace(line)
		if line == "" || heldJSONRecord(line) {
			continue
		}
		st, verd, sid, hit := agreedGoalUpdate([]byte(line), goalID)
		if !hit {
			continue
		}
		matched = true
		status, verdict, sessionID = st, verd, sid
	}
	return status, verdict, sessionID, matched
}

func agreedGoalUpdate(raw []byte, goalID string) (status, verdict, sessionID string, ok bool) {
	var rec struct {
		Params struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				SessionUpdate         string `json:"sessionUpdate"`
				GoalID                string `json:"goal_id"`
				Status                string `json:"status"`
				LastClassifierVerdict string `json:"last_classifier_verdict"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(raw, &rec) != nil {
		return "", "", "", false
	}
	if rec.Params.Update.SessionUpdate != "goal_updated" {
		return "", "", "", false
	}
	if strings.TrimSpace(rec.Params.Update.GoalID) != goalID {
		return "", "", "", false
	}
	return rec.Params.Update.Status, rec.Params.Update.LastClassifierVerdict, rec.Params.SessionID, true
}

func summaryAgrees(path, sessionID string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return true
		}
		return false
	}
	var sum struct {
		Info struct {
			ID string `json:"id"`
		} `json:"info"`
	}
	if json.Unmarshal(raw, &sum) != nil {
		return false
	}
	id := strings.TrimSpace(sum.Info.ID)
	if id == "" || sessionID == "" {
		return false
	}
	return id == sessionID
}

func parseUsageAliases(output []byte, source string, aliases map[string]string) model.Usage {
	found, tokens, ok := findUsage(output, aliases)
	if !ok {
		return model.Usage{}
	}
	_ = found
	return model.Usage{Tokens: tokens, Source: source, Confidence: 1}
}

func findUsage(output []byte, aliases map[string]string) (raw map[string]json.RawMessage, tokens int64, ok bool) {
	// A complete document exposes only its top-level usage. A nested object
	// on its own line must not replace that count. JSONL is everything else.
	if completeJSONObject(output) {
		if n, parsed := usageTokens(string(bytes.TrimSpace(output)), aliases); parsed {
			return nil, n, true
		}
		return nil, 0, false
	}
	sc := bufio.NewScanner(bytes.NewReader(output))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if n, parsed := usageTokens(line, aliases); parsed {
			raw, tokens, ok = nil, n, true
		}
	}
	if ok {
		return raw, tokens, ok
	}
	if n, parsed := usageTokens(string(bytes.TrimSpace(output)), aliases); parsed {
		return nil, n, true
	}
	return nil, 0, false
}

func usageTokens(doc string, aliases map[string]string) (int64, bool) {
	if doc == "" || doc[0] != '{' {
		return 0, false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(doc), &obj) != nil {
		return 0, false
	}
	usageRaw, exists := obj["usage"]
	if !exists || strings.TrimSpace(string(usageRaw)) == "" || strings.TrimSpace(string(usageRaw)) == "null" {
		return 0, false
	}
	return tokensFromUsage(usageRaw, aliases)
}

func tokensFromUsage(raw json.RawMessage, aliases map[string]string) (int64, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || len(obj) == 0 {
		return 0, false
	}
	fields := map[string]int64{}
	seen := map[string]bool{}
	for key, dest := range aliases {
		v, exists := obj[key]
		if !exists {
			continue
		}
		n, ok := nonnegJSONInt(v)
		if !ok {
			continue
		}
		fields[dest] = n
		seen[dest] = true
	}
	if seen["total_tokens"] {
		return fields["total_tokens"], true
	}
	var sum int64
	any := false
	for _, dest := range []string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens", "reasoning_tokens"} {
		if seen[dest] {
			if fields[dest] > math.MaxInt64-sum {
				// An unrepresentable usage record is unknown, never a
				// negative token count that could lower a budget ledger.
				return 0, false
			}
			sum += fields[dest]
			any = true
		}
	}
	return sum, any
}

func nonnegJSONInt(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return 0, false
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		if n < 0 {
			return 0, false
		}
		return n, true
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil || f < 0 || f != float64(int64(f)) {
		return 0, false
	}
	return int64(f), true
}

var claudeUsageAliases = map[string]string{
	"input_tokens":                "input_tokens",
	"output_tokens":               "output_tokens",
	"cache_read_input_tokens":     "cache_read_input_tokens",
	"cache_creation_input_tokens": "cache_creation_input_tokens",
	"reasoning_tokens":            "reasoning_tokens",
	"total_tokens":                "total_tokens",
}

var cursorUsageAliases = map[string]string{
	"inputTokens":      "input_tokens",
	"outputTokens":     "output_tokens",
	"cacheReadTokens":  "cache_read_input_tokens",
	"cacheWriteTokens": "cache_creation_input_tokens",
}

var agyUsageAliases = map[string]string{
	"input_tokens":                "input_tokens",
	"output_tokens":               "output_tokens",
	"thinking_tokens":             "reasoning_tokens",
	"cache_read_tokens":           "cache_read_input_tokens",
	"cache_read_input_tokens":     "cache_read_input_tokens",
	"cache_creation_input_tokens": "cache_creation_input_tokens",
	"total_tokens":                "total_tokens",
}

// grokNestedErrorMessage strips an optional "Internal error:" wrapper from a
// Grok error field and decodes an embedded JSON error object when present.
func grokNestedErrorMessage(text string) (msg string, httpStatus int, ok bool) {
	trimmed := strings.TrimSpace(text)
	low := strings.ToLower(trimmed)
	if strings.HasPrefix(low, "internal error:") {
		trimmed = strings.TrimSpace(trimmed[len("internal error:"):])
	}
	if trimmed == "" || trimmed[0] != '{' || !json.Valid([]byte(trimmed)) {
		return "", 0, false
	}
	var inner struct {
		Message    string `json:"message"`
		HTTPStatus int    `json:"http_status"`
	}
	if err := json.Unmarshal([]byte(trimmed), &inner); err != nil {
		return "", 0, false
	}
	return strings.TrimSpace(inner.Message), inner.HTTPStatus, true
}

func grokFieldBalanceExhausted(field string) bool {
	trimmed := strings.TrimSpace(field)
	if trimmed == "" {
		return false
	}
	if grokBalanceExhausted.MatchString(trimmed) {
		return true
	}
	if msg, status, ok := grokNestedErrorMessage(trimmed); ok {
		return status == 402 && grokBalanceExhausted.MatchString(msg)
	}
	return false
}

func grokBalanceExhaustedMatch(output []byte, prompt string) bool {
	if completeJSONObject(output) {
		for _, f := range documentErrorFields(output, prompt) {
			if grokFieldBalanceExhausted(f) {
				return true
			}
		}
		return false
	}
	found := false
	walkNonEchoLines(output, prompt, func(line string) {
		if found || heldJSONRecord(line) {
			return
		}
		var obj map[string]any
		if line[0] == '{' {
			if json.Unmarshal([]byte(line), &obj) == nil && len(obj) > 0 {
				for _, f := range errorFields(obj) {
					if grokFieldBalanceExhausted(f) {
						found = true
						return
					}
				}
			}
			return
		}
		if grokBalanceExhausted.MatchString(line) {
			found = true
		}
	})
	return found
}

// LastErrorDiagnostic returns the last structured error message (unwrapping
// nested Grok "Internal error: {...}" JSON when present) or plain diagnostic
// line from output. Returns "" if no diagnostic is found.
func LastErrorDiagnostic(output []byte) string {
	if len(bytes.TrimSpace(output)) == 0 {
		return ""
	}
	if completeJSONObject(output) {
		fields := documentErrorFields(output, "")
		if len(fields) == 0 {
			return ""
		}
		last := strings.TrimSpace(fields[len(fields)-1])
		if msg, _, ok := grokNestedErrorMessage(last); ok && msg != "" {
			return msg
		}
		return last
	}
	var last string
	walkNonEchoLines(output, "", func(line string) {
		if heldJSONRecord(line) {
			return
		}
		var obj map[string]any
		if line[0] == '{' && json.Unmarshal([]byte(line), &obj) == nil && len(obj) > 0 {
			fields := errorFields(obj)
			if len(fields) > 0 {
				cand := strings.TrimSpace(fields[len(fields)-1])
				if msg, _, ok := grokNestedErrorMessage(cand); ok && msg != "" {
					last = msg
				} else if cand != "" {
					last = cand
				}
			}
			return
		}
		if grokBalanceExhausted.MatchString(line) || plainDiagnostic(line) {
			last = strings.TrimSpace(line)
		}
	})
	return last
}
