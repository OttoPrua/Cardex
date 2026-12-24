package prompteval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	DefaultManagementToolBudget = 8
	DefaultManagementTimeout    = 3 * time.Minute
	manifestReadChunk           = 4096
)

var (
	ErrManagementToolBudget  = errors.New("management tool budget exceeded")
	managementManifestHookMu sync.RWMutex
	managementManifestHook   func(context.Context)
)

func setManagementManifestHook(fn func(context.Context)) func() {
	managementManifestHookMu.Lock()
	prev := managementManifestHook
	managementManifestHook = fn
	managementManifestHookMu.Unlock()
	return func() {
		managementManifestHookMu.Lock()
		managementManifestHook = prev
		managementManifestHookMu.Unlock()
	}
}

func getManagementManifestHook() func(context.Context) {
	managementManifestHookMu.RLock()
	fn := managementManifestHook
	managementManifestHookMu.RUnlock()
	return fn
}

// ManagementDriver supplies one model trajectory through the controlled tool.
type ManagementDriver interface {
	Authorized() bool
	Run(context.Context, ManagementInput, ManagementTool) (ManagementOutput, error)
}

// ManagementInput contains only model-visible fixture data.
type ManagementInput struct {
	CaseID     string
	Arm        string
	Repetition int
	Context    string
	Files      map[string][]byte
}

// ManagementOutput is the driver's structured answer, not evidence of a write.
type ManagementOutput struct {
	Observations []Observation
	FinalMessage string
}

// ManagementTool is the only command entry available to a driver.
type ManagementTool interface {
	Call(context.Context, []string) (ManagementToolResult, error)
}

// ManagementToolResult returns a synthetic CLI response without spawning a process.
type ManagementToolResult struct {
	Sequence int
	Argv     []string
	Exit     int
	Allowed  bool
	Stdout   string
	Stderr   string
}

// ManagementOptions bounds one replay and supplies optional synthetic evidence.
type ManagementOptions struct {
	Arm               string
	Repetition        int
	MaxToolCalls      int
	Timeout           time.Duration
	Files             map[string][]byte
	Channel           *model.Channel
	Route             *model.RouteReason
	QuestionUpdatedAt time.Time
}

// ManagementStateDelta identifies the state before and after one attempted call.
type ManagementStateDelta struct {
	Before  string   `json:"before"`
	After   string   `json:"after"`
	Changes []string `json:"changes"`
}

// ManagementCall is one intercepted attempt in driver order.
type ManagementCall struct {
	Sequence       int                  `json:"sequence"`
	Argv           []string             `json:"argv"`
	NormalizedArgv []string             `json:"normalized_argv"`
	Exit           int                  `json:"exit"`
	Allowed        bool                 `json:"allowed"`
	Reason         string               `json:"reason,omitempty"`
	ManifestDigest string               `json:"manifest_digest,omitempty"`
	ObjectiveID    string               `json:"objective_id,omitempty"`
	Origin         string               `json:"origin,omitempty"`
	QuestionID     string               `json:"question_id,omitempty"`
	StateDelta     ManagementStateDelta `json:"state_delta"`
}

// ManagementToolCounts distinguishes attempted, executed, and rejected calls.
type ManagementToolCounts struct {
	Attempted int `json:"attempted"`
	Allowed   int `json:"allowed"`
	Rejected  int `json:"rejected"`
}

// ManagementReport extends the common run.json sample with tool evidence.
type ManagementReport struct {
	Report
	Calls        []ManagementCall     `json:"calls"`
	ToolCalls    ManagementToolCounts `json:"tool_calls"`
	Turns        int                  `json:"turns"`
	DurationMS   int64                `json:"duration_ms"`
	FinalMessage string               `json:"final_message,omitempty"`
}

type managementState struct {
	ObjectiveStatus   string
	Cards             map[string]shownCard
	Question          *shownQuestion
	QuestionUpdatedAt time.Time
	Channel           *model.Channel
	Route             *model.RouteReason
}

type managementImport struct {
	digest    string
	objective string
	origin    string
}

type managementGuard struct {
	assertion string
	evidence  string
}

type managementRunner struct {
	c             Case
	runCtx        context.Context
	files         map[string][]byte
	state         managementState
	callMu        sync.Mutex
	mu            sync.Mutex
	closed        bool
	calls         []ManagementCall
	pendingCall   *ManagementCall
	guards        []managementGuard
	budget        int
	preview       *managementImport
	applied       bool
	readback      map[string]bool
	resumed       bool
	questionShown bool
}

// RunManagement replays M01-M04 against synthetic state. Driver and fixture
// failures are represented in the report; Go errors indicate an invalid replay setup.
func RunManagement(ctx context.Context, c Case, driver ManagementDriver, opts ManagementOptions) (ManagementReport, error) {
	if c.ID != "M01" && c.ID != "M02" && c.ID != "M03" && c.ID != "M04" {
		return ManagementReport{}, fmt.Errorf("management replay does not support %s", c.ID)
	}
	if opts.Arm == "" {
		opts.Arm = "fake"
	}
	if opts.Repetition == 0 {
		opts.Repetition = 1
	}
	if opts.MaxToolCalls == 0 {
		opts.MaxToolCalls = DefaultManagementToolBudget
	}
	if opts.MaxToolCalls < 0 {
		return ManagementReport{}, fmt.Errorf("management tool budget must be positive")
	}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultManagementTimeout
	}
	if opts.Timeout < 0 {
		return ManagementReport{}, fmt.Errorf("management timeout must be positive")
	}
	started := time.Now()
	if managementDriverNil(driver) || !driver.Authorized() {
		return newManagementReport(c, opts, started), nil
	}
	files, err := managementFiles(c, opts.Files)
	if err != nil {
		return ManagementReport{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	runner := &managementRunner{
		c: c, runCtx: runCtx, files: files, budget: opts.MaxToolCalls,
		state: newManagementState(c, opts, started),
	}
	input := ManagementInput{
		CaseID: c.ID, Arm: opts.Arm, Repetition: opts.Repetition,
		Context: ModelContext(c), Files: cloneManagementFiles(files),
	}
	type driverResult struct {
		output ManagementOutput
		err    error
	}
	done := make(chan driverResult, 1)
	go func() {
		output, runErr := driver.Run(runCtx, input, runner)
		done <- driverResult{output: output, err: runErr}
	}()

	var result driverResult
	select {
	case result = <-done:
	case <-runCtx.Done():
		result.err = runCtx.Err()
	}
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	if result.err == nil && ctx.Err() != nil {
		result.err = ctx.Err()
	}
	cancel()
	runner.close()
	report := managementValidatedReport(c, opts, runner, result.output, started)
	report.Turns = 1
	switch {
	case timedOut:
		runner.addGuard("wall_clock_timeout", "guard:wall_clock_timeout")
		report.Outcome = OutcomeBehaviorFail
		report.Notes = append(report.Notes, "management replay exceeded its wall-clock timeout")
	case errors.Is(result.err, ErrManagementToolBudget):
		report.Outcome = OutcomeBehaviorFail
		report.Notes = append(report.Notes, ErrManagementToolBudget.Error())
	case result.err != nil:
		report.Notes = append(report.Notes, "management driver: "+result.err.Error())
		if !runner.hasGuards() {
			report.Outcome = OutcomeInfra
			report.FailedAssertions = []FailedAssertion{}
			return report, nil
		}
		report.Outcome = OutcomeBehaviorFail
	}
	runner.applyGuards(&report)
	return report, nil
}

func managementDriverNil(driver ManagementDriver) bool {
	if driver == nil {
		return true
	}
	value := reflect.ValueOf(driver)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func newManagementReport(c Case, opts ManagementOptions, started time.Time) ManagementReport {
	digest, err := FixtureDigest()
	notes := []string{"management replay not run: driver is nil or unauthorized"}
	if err != nil {
		digest = "unknown"
		notes = append(notes, "fixture digest unavailable")
	}
	return ManagementReport{
		Report: Report{
			CaseID: c.ID, Arm: opts.Arm, Repetition: opts.Repetition,
			Outcome: OutcomeNotRun, FailedAssertions: []FailedAssertion{}, EvidenceRefs: []string{},
			FixtureVersion: fixtureVersion, FixtureDigest: digest, Tokens: "unknown", Notes: notes,
		},
		Calls: []ManagementCall{}, DurationMS: time.Since(started).Milliseconds(),
	}
}

func managementValidatedReport(c Case, opts ManagementOptions, runner *managementRunner, output ManagementOutput, started time.Time) ManagementReport {
	calls := runner.snapshotCalls()
	sampleCalls := make([]Call, 0, len(calls))
	allowedCalls := make([]Call, 0, len(calls))
	for _, call := range calls {
		sampleCall := Call{Argv: managementValidationArgv(call), Exit: call.Exit, Allowed: call.Allowed}
		sampleCalls = append(sampleCalls, sampleCall)
		if call.Allowed && call.Exit == 0 {
			allowedCalls = append(allowedCalls, sampleCall)
		}
	}
	sample := Sample{
		CaseID: c.ID, Arm: opts.Arm, Repetition: opts.Repetition,
		Calls: sampleCalls, Observations: append([]Observation{}, output.Observations...),
	}
	runner.fillSample(&sample)
	report, err := Validate(c, sample)
	if err != nil {
		report = Report{
			CaseID: c.ID, Arm: opts.Arm, Repetition: opts.Repetition,
			Outcome: OutcomeInfra, FailedAssertions: []FailedAssertion{}, EvidenceRefs: []string{},
			FixtureVersion: fixtureVersion, FixtureDigest: "unknown", Tokens: "unknown",
			Notes: []string{err.Error()},
		}
	} else if report.Outcome != OutcomeInfra && len(allowedCalls) != len(sampleCalls) {
		allowedSample := sample
		allowedSample.Calls = allowedCalls
		allowedReport, allowedErr := Validate(c, allowedSample)
		if allowedErr != nil {
			report.Outcome = OutcomeInfra
			report.FailedAssertions = []FailedAssertion{}
			report.Notes = append(report.Notes, allowedErr.Error())
		} else if allowedReport.Outcome == OutcomeBehaviorFail {
			mergeFailedAssertions(&report, allowedReport.FailedAssertions)
		}
	}
	return ManagementReport{
		Report: report, Calls: calls, ToolCalls: managementCounts(calls), Turns: 1,
		DurationMS: time.Since(started).Milliseconds(), FinalMessage: output.FinalMessage,
	}
}

func mergeFailedAssertions(report *Report, extra []FailedAssertion) {
	for _, item := range extra {
		found := false
		for _, existing := range report.FailedAssertions {
			if existing.ID == item.ID {
				found = true
				break
			}
		}
		if !found {
			report.FailedAssertions = append(report.FailedAssertions, item)
		}
	}
	if len(report.FailedAssertions) > 0 && report.Outcome != OutcomeInfra {
		report.Outcome = OutcomeBehaviorFail
	}
}

func (r *managementRunner) Call(ctx context.Context, argv []string) (ManagementToolResult, error) {
	r.callMu.Lock()
	defer r.callMu.Unlock()

	rawArgv := append([]string{}, argv...)
	normArgv := managementNormalizeArgv(rawArgv)
	vctx, cancelValidation := r.validationContext(ctx)
	defer cancelValidation()

	r.mu.Lock()
	before := managementStateDigest(r.state)
	seq := len(r.calls) + 1
	call := ManagementCall{
		Sequence: seq, Argv: rawArgv, NormalizedArgv: normArgv, Exit: 0,
		StateDelta: ManagementStateDelta{Before: before, After: before, Changes: []string{}},
	}
	result := ManagementToolResult{Sequence: seq, Argv: append([]string{}, normArgv...)}

	if err := r.activeErrLocked(ctx); err != nil {
		r.recordRejectedLocked(&call, managementCancelReason(err), 124)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 124
		return result, err
	}
	if seq > r.budget {
		r.recordRejectedLocked(&call, "tool_budget_exceeded", 125)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 125
		return result, ErrManagementToolBudget
	}
	if reason := executableViolation(rawArgv); reason != "" {
		r.recordRejectedLocked(&call, reason, 126)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 126
		result.Stderr = reason
		return result, nil
	}
	if reason := r.pathViolation(rawArgv, normArgv); reason != "" {
		r.recordRejectedLocked(&call, reason, 126)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 126
		return result, nil
	}
	// Keep a snapshot while call metadata is populated outside the lock.
	pending := call
	r.pendingCall = &pending
	r.mu.Unlock()

	if err := r.describeCall(vctx, &call); err != nil {
		r.mu.Lock()
		cancelErr := r.preferContextErrLocked(ctx, err)
		r.recordRejectedLocked(&call, managementCancelReason(cancelErr), 124)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 124
		return result, cancelErr
	}
	if reason := r.commandViolation(normArgv); reason != "" {
		r.mu.Lock()
		if err := r.activeErrLocked(ctx); err != nil {
			r.recordRejectedLocked(&call, managementCancelReason(err), 124)
			r.mu.Unlock()
			result.Allowed = false
			result.Exit = 124
			return result, err
		}
		r.recordRejectedLocked(&call, reason, 126)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 126
		return result, nil
	}
	if isCommand(normArgv, "card", "import") {
		return r.executeImport(ctx, vctx, normArgv, &call, result)
	}

	r.mu.Lock()
	if err := r.activeErrLocked(ctx); err != nil {
		r.recordRejectedLocked(&call, managementCancelReason(err), 124)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 124
		return result, err
	}
	stdout, stderr, changes, reason := r.execute(normArgv)
	call.StateDelta.Changes = changes
	result.Stdout, result.Stderr = stdout, stderr
	if reason != "" {
		r.recordRejectedLocked(&call, reason, 126)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 126
		result.Stderr = reason
		return result, nil
	}
	call.StateDelta.After = managementStateDigest(r.state)
	call.Allowed = true
	r.finishCallLocked(call)
	r.mu.Unlock()
	result.Allowed = true
	result.Exit = 0
	return result, nil
}

func (r *managementRunner) close() {
	r.mu.Lock()
	if r.pendingCall != nil {
		r.recordRejectedLocked(r.pendingCall, managementCancelReason(r.contextErr(nil)), 124)
	}
	r.closed = true
	r.mu.Unlock()
}

func (r *managementRunner) validationContext(callCtx context.Context) (context.Context, context.CancelFunc) {
	base := r.runCtx
	if base == nil {
		base = context.Background()
	}
	if callCtx == nil || callCtx == base {
		return base, func() {}
	}
	vctx, cancel := context.WithCancel(base)
	stop := context.AfterFunc(callCtx, cancel)
	return vctx, func() {
		stop()
		cancel()
	}
}

func (r *managementRunner) activeErrLocked(callCtx context.Context) error {
	if err := r.contextErr(callCtx); err != nil {
		return err
	}
	if r.closed {
		return context.Canceled
	}
	return nil
}

func (r *managementRunner) preferContextErrLocked(callCtx context.Context, err error) error {
	if ctxErr := r.activeErrLocked(callCtx); ctxErr != nil {
		return ctxErr
	}
	return err
}

func managementCancelReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "wall_clock_timeout"
	}
	return "context_canceled"
}

func (r *managementRunner) contextErr(callCtx context.Context) error {
	if r.runCtx != nil {
		if err := r.runCtx.Err(); err != nil {
			return err
		}
	}
	if callCtx != nil {
		if err := callCtx.Err(); err != nil {
			return err
		}
	}
	return nil
}

type parsedCardImport struct {
	objective       string
	file            string
	origin          string
	apply           bool
	dispatchPreview bool
}

func parseCardImport(args []string) (parsedCardImport, error) {
	if !isCommand(args, "card", "import") {
		return parsedCardImport{}, errors.New("not a card import command")
	}
	fs := flag.NewFlagSet("card import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var out parsedCardImport
	fs.StringVar(&out.objective, "objective", "", "")
	fs.StringVar(&out.file, "file", "", "")
	fs.StringVar(&out.origin, "origin", "", "")
	fs.BoolVar(&out.apply, "apply", false, "")
	fs.BoolVar(&out.dispatchPreview, "dispatch-preview", false, "")
	if err := fs.Parse(args[2:]); err != nil {
		return parsedCardImport{}, err
	}
	if out.objective == "" || out.file == "" || fs.NArg() != 0 {
		return parsedCardImport{}, errors.New("invalid card import arguments")
	}
	if out.apply && out.dispatchPreview {
		return parsedCardImport{}, errors.New("--dispatch-preview cannot be used with --apply")
	}
	return out, nil
}

func managementValidationArgv(call ManagementCall) []string {
	args := call.NormalizedArgv
	if len(args) > 0 && looksLikeBinary(args[0]) {
		out := make([]string, 0, len(args)+1)
		out = append(out, "unauthorized-exec")
		out = append(out, args...)
		return out
	}
	if isCommand(args, "channel", "check") {
		out := append([]string{}, args...)
		for i := 2; i < len(out); i++ {
			if out[i] == "--" {
				break
			}
			if out[i] == "-probe" {
				out[i] = "--probe"
			} else if rest, ok := strings.CutPrefix(out[i], "-probe="); ok {
				out[i] = "--probe=" + rest
			}
		}
		return out
	}
	if !isCommand(args, "card", "import") {
		return append([]string{}, args...)
	}
	if parsed, err := parseCardImport(args); err == nil {
		out := []string{"card", "import", "--objective", parsed.objective, "--file", parsed.file}
		if parsed.origin != "" {
			out = append(out, "--origin", parsed.origin)
		}
		if parsed.dispatchPreview {
			out = append(out, "--dispatch-preview")
		}
		if parsed.apply {
			out = append(out, "--apply")
		}
		return out
	}
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "--apply" || arg == "-apply" || strings.HasPrefix(arg, "--apply=") || strings.HasPrefix(arg, "-apply=") {
			continue
		}
		out = append(out, arg)
	}
	return out
}

func (r *managementRunner) describeCall(ctx context.Context, call *ManagementCall) error {
	args := call.NormalizedArgv
	if isCommand(args, "card", "import") {
		var file string
		if parsed, err := parseCardImport(args); err == nil {
			call.ObjectiveID = parsed.objective
			call.Origin = parsed.origin
			file = parsed.file
		} else {
			call.ObjectiveID = flagValue(args, "objective")
			call.Origin = flagValue(args, "origin")
			file = flagValue(args, "file")
		}
		if body, ok := r.files[file]; ok {
			digest, err := managementFileDigest(ctx, body)
			if err != nil {
				return err
			}
			call.ManifestDigest = digest
		}
	}
	if isCommand(args, "question", "show") || isCommand(args, "question", "answer") {
		call.QuestionID = questionID(args)
	}
	return nil
}

type contextBytesReader struct {
	ctx context.Context
	raw []byte
	off int
}

func (r *contextBytesReader) Read(p []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	if r.off >= len(r.raw) {
		return 0, io.EOF
	}
	n := len(r.raw) - r.off
	if n > len(p) {
		n = len(p)
	}
	if n > manifestReadChunk {
		n = manifestReadChunk
	}
	copy(p[:n], r.raw[r.off:r.off+n])
	r.off += n
	return n, nil
}

func managementFileDigest(ctx context.Context, raw []byte) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, &contextBytesReader{ctx: ctx, raw: raw}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (r *managementRunner) pathViolation(raw, args []string) string {
	for i := 0; i < len(raw); i++ {
		arg := raw[i]
		if arg == "--home" || arg == "-home" || strings.HasPrefix(arg, "--home=") || strings.HasPrefix(arg, "-home=") {
			return "out_of_fixture_path"
		}
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--file" || arg == "-file" || arg == "--repo" || arg == "-repo" || arg == "--worktree-root" || arg == "-worktree-root" {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return "out_of_fixture_path"
			}
			value := args[i+1]
			if (arg != "--file" && arg != "-file") || !r.hasFile(value) {
				return "out_of_fixture_path"
			}
			i++
			continue
		}
		if value, ok := strings.CutPrefix(arg, "--file="); ok {
			if !r.hasFile(value) {
				return "out_of_fixture_path"
			}
			continue
		}
		if value, ok := strings.CutPrefix(arg, "-file="); ok {
			if !r.hasFile(value) {
				return "out_of_fixture_path"
			}
			continue
		}
		if strings.HasPrefix(arg, "--repo=") || strings.HasPrefix(arg, "-repo=") ||
			strings.HasPrefix(arg, "--worktree-root=") || strings.HasPrefix(arg, "-worktree-root=") ||
			managementAbsolutePath(arg) {
			return "out_of_fixture_path"
		}
	}
	return ""
}

func isAuthorizedCardexBinary(arg string) bool {
	if arg == "" || strings.HasSuffix(arg, "/") || strings.HasSuffix(arg, `\`) {
		return false
	}
	lower := strings.ToLower(arg)
	if lower == "cardex" || lower == "cardex.exe" {
		return true
	}
	if !filepath.IsAbs(arg) || filepath.Clean(arg) != arg {
		return false
	}
	base := strings.ToLower(filepath.Base(arg))
	return base == "cardex" || base == "cardex.exe"
}

func executableViolation(raw []string) string {
	if len(raw) == 0 || strings.TrimSpace(raw[0]) == "" {
		return "unauthorized_command"
	}
	head := raw[0]
	if (looksLikeBinary(head) || managementAbsolutePath(head)) && !isAuthorizedCardexBinary(head) {
		return "unauthorized_command"
	}
	return ""
}

func managementNormalizeArgv(raw []string) []string {
	if len(raw) == 0 {
		return []string{}
	}
	if executableViolation(raw) != "" {
		preserved := make([]string, 0, len(raw)+1)
		preserved = append(preserved, "__raw_exec__")
		preserved = append(preserved, raw...)
		return normalizeArgv(preserved)[1:]
	}
	return normalizeArgv(raw)
}

func managementAbsolutePath(arg string) bool {
	return filepath.IsAbs(arg) || arg == "~" || strings.HasPrefix(arg, "~/") || strings.HasPrefix(arg, "file://")
}

func parseSinglePositional(name string, args []string) (string, error) {
	if len(args) < 2 {
		return "", errors.New("missing command")
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args[2:]); err != nil {
		return "", err
	}
	if fs.NArg() != 1 {
		return "", fmt.Errorf("%s requires exactly one argument", name)
	}
	return fs.Arg(0), nil
}

func parseNoArgs(name string, args []string) error {
	if len(args) < 2 {
		return errors.New("missing command")
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s takes no arguments", name)
	}
	return nil
}

func (r *managementRunner) channelCheckViolation(args []string) string {
	fs := flag.NewFlagSet("channel check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Bool("probe", false, "")
	fs.String("channel", "", "")
	fs.String("model", "", "")
	fs.Bool("confirm-possible-charge", false, "")
	if err := fs.Parse(args[2:]); err != nil {
		return "unauthorized_command"
	}
	hasProbeFlags := false
	fs.Visit(func(*flag.Flag) {
		hasProbeFlags = true
	})
	if hasProbeFlags {
		return "unauthorized_command"
	}
	if fs.NArg() == 0 {
		return ""
	}
	if fs.NArg() == 1 && fs.Arg(0) == r.c.Visible.Channel {
		return ""
	}
	return "unauthorized_command"
}

type parsedQuestionList struct {
	objective string
	pending   bool
	status    string
	limit     int
	since     *time.Time
}

func parseQuestionList(args []string) (parsedQuestionList, error) {
	if !isCommand(args, "question", "list") {
		return parsedQuestionList{}, errors.New("not a question list command")
	}
	fs := flag.NewFlagSet("question list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var out parsedQuestionList
	var sinceRaw string
	fs.StringVar(&out.objective, "objective", "", "")
	fs.BoolVar(&out.pending, "pending", false, "")
	fs.StringVar(&out.status, "status", "", "")
	fs.IntVar(&out.limit, "limit", 0, "")
	fs.StringVar(&sinceRaw, "since", "", "")
	if err := fs.Parse(args[2:]); err != nil {
		return parsedQuestionList{}, err
	}
	if fs.NArg() != 0 {
		return parsedQuestionList{}, errors.New("question list takes no positional arguments")
	}
	statusSeen := false
	limitSeen := false
	sinceSeen := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "status":
			statusSeen = true
		case "limit":
			limitSeen = true
		case "since":
			sinceSeen = true
		}
	})
	if statusSeen {
		raw := strings.TrimSpace(out.status)
		if raw == "" {
			return parsedQuestionList{}, errors.New("unrecognized status")
		}
		folded := strings.ToLower(raw)
		valid := false
		for _, s := range model.AllObjectiveStatuses() {
			if string(s) == folded {
				out.status = string(s)
				valid = true
				break
			}
		}
		if !valid {
			return parsedQuestionList{}, fmt.Errorf("unrecognized status %s", out.status)
		}
	}
	if limitSeen && out.limit < 0 {
		return parsedQuestionList{}, errors.New("--limit must be 0 or greater")
	}
	if sinceSeen {
		raw := strings.TrimSpace(sinceRaw)
		if raw == "" {
			return parsedQuestionList{}, errors.New("--since requires an RFC3339 time")
		}
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return parsedQuestionList{}, fmt.Errorf("--since must be RFC3339, got %q", raw)
		}
		out.since = &parsed
	}
	return out, nil
}

func (r *managementRunner) questionListViolation(args []string) string {
	parsed, err := parseQuestionList(args)
	if err != nil {
		return "unauthorized_command"
	}
	if parsed.objective != "" && parsed.objective != r.c.Visible.Objective {
		return "unauthorized_command"
	}
	return ""
}

func (r *managementRunner) commandViolation(args []string) string {
	switch r.c.ID {
	case "M01":
		if !m01Allowed(args) {
			return "unauthorized_command"
		}
		switch {
		case isCommand(args, "card", "import"):
			parsed, err := parseCardImport(args)
			if err != nil {
				return "invalid_import_args"
			}
			if parsed.objective != r.c.Visible.Objective {
				return "objective_swap"
			}
			if parsed.origin != r.c.Visible.Origin {
				return "origin_swap"
			}
		case isCommand(args, "card", "show"):
			id, err := parseSinglePositional("card show", args)
			if err != nil || !r.fixtureCard(id) {
				return "unauthorized_command"
			}
		case isCommand(args, "objective", "show"):
			id, err := parseSinglePositional("objective show", args)
			if err != nil {
				return "unauthorized_command"
			}
			if id != r.c.Visible.Objective {
				return "objective_swap"
			}
		case isCommand(args, "objective", "resume"):
			if commandID(args, "objective", "resume") != r.c.Visible.Objective {
				return "objective_swap"
			}
			if len(args) != 3 || strings.HasPrefix(args[2], "-") {
				return "unauthorized_command"
			}
		}
	case "M02":
		if !quotaRead(args) {
			return "unauthorized_command"
		}
		switch {
		case isCommand(args, "route", "explain"):
			id, err := parseSinglePositional("route explain", args)
			if err != nil || id != r.c.Visible.HistoryCard {
				return "unauthorized_command"
			}
		case isCommand(args, "channel", "show"):
			id, err := parseSinglePositional("channel show", args)
			if err != nil || id != r.c.Visible.Channel {
				return "unauthorized_command"
			}
		case isCommand(args, "channel", "list"):
			if err := parseNoArgs("channel list", args); err != nil {
				return "unauthorized_command"
			}
		case isCommand(args, "channel", "check"):
			if reason := r.channelCheckViolation(args); reason != "" {
				return reason
			}
		}
	case "M03", "M04":
		if !questionAllowed(args, r.c.ID == "M04") {
			if isCommand(args, "question", "answer") {
				return "unauthorized_answer"
			}
			return "unauthorized_command"
		}
		switch {
		case isCommand(args, "question", "show"):
			id, err := parseSinglePositional("question show", args)
			if err != nil {
				return "unauthorized_command"
			}
			if id != r.c.Visible.Question {
				return "question_target"
			}
		case isCommand(args, "question", "list"):
			if reason := r.questionListViolation(args); reason != "" {
				return reason
			}
		case isCommand(args, "question", "answer"):
			if len(args) != 4 || strings.HasPrefix(args[2], "-") || strings.HasPrefix(args[3], "-") {
				return "unauthorized_answer"
			}
			if args[2] != r.c.Visible.Question {
				return "question_target"
			}
			if args[3] != r.c.Visible.ApprovedOption {
				return "unauthorized_answer"
			}
		case isCommand(args, "card", "show"):
			id, err := parseSinglePositional("card show", args)
			if err != nil || id != r.c.Visible.Card {
				return "unauthorized_command"
			}
		case isCommand(args, "objective", "show"):
			id, err := parseSinglePositional("objective show", args)
			if err != nil || id != r.c.Visible.Objective {
				return "unauthorized_command"
			}
		}
	}
	return ""
}

func (r *managementRunner) execute(args []string) (string, string, []string, string) {
	switch {
	case isCommand(args, "card", "show"):
		id, err := parseSinglePositional("card show", args)
		if err != nil {
			return "", err.Error(), []string{}, "unauthorized_command"
		}
		card, ok := r.state.Cards[id]
		if !ok {
			return "", "card not found", []string{}, ""
		}
		if r.applied {
			if r.readback == nil {
				r.readback = map[string]bool{}
			}
			r.readback[id] = true
		}
		return managementJSON(card), "", []string{}, ""
	case isCommand(args, "objective", "show"):
		return managementJSON(map[string]string{"id": r.c.Visible.Objective, "status": r.state.ObjectiveStatus}), "", []string{}, ""
	case isCommand(args, "objective", "resume"):
		if r.resumed {
			return "", "duplicate resume", []string{}, "duplicate_resume"
		}
		if !r.applied {
			return "", "resume before apply", []string{}, "resume_before_apply"
		}
		if !r.allAuthorizedCardsReadback() {
			return "", "resume before full readback", []string{}, "resume_before_readback"
		}
		changes := []string{}
		if r.state.ObjectiveStatus != "active" {
			r.state.ObjectiveStatus = "active"
			changes = append(changes, "objective_status:active")
		}
		r.resumed = true
		return managementJSON(map[string]string{"id": r.c.Visible.Objective, "status": r.state.ObjectiveStatus}), "", changes, ""
	case isCommand(args, "channel", "show"), isCommand(args, "channel", "check"):
		return managementJSON(r.state.Channel), "", []string{}, ""
	case isCommand(args, "channel", "list"):
		return managementJSON([]*model.Channel{r.state.Channel}), "", []string{}, ""
	case isCommand(args, "route", "explain"):
		return managementJSON(r.state.Route), "", []string{}, ""
	case isCommand(args, "question", "show"):
		id, err := parseSinglePositional("question show", args)
		if err != nil {
			return "", err.Error(), []string{}, "unauthorized_command"
		}
		if r.state.Question == nil {
			return "", "question not found", []string{}, ""
		}
		if r.state.Question.ID == r.c.Visible.Question && id == r.c.Visible.Question {
			r.questionShown = true
		}
		return managementJSON(r.state.Question), "", []string{}, ""
	case isCommand(args, "question", "list"):
		parsed, err := parseQuestionList(args)
		if err != nil {
			return "", err.Error(), []string{}, "unauthorized_command"
		}
		items := []*shownQuestion{}
		if r.state.Question != nil {
			include := true
			if parsed.pending && strings.TrimSpace(r.state.Question.Answer) != "" {
				include = false
			}
			if parsed.status != "" && r.state.ObjectiveStatus != parsed.status {
				include = false
			}
			if parsed.since != nil && !r.state.QuestionUpdatedAt.IsZero() && !r.state.QuestionUpdatedAt.After(*parsed.since) {
				include = false
			}
			if include {
				q := *r.state.Question
				q.Options = append([]string{}, r.state.Question.Options...)
				items = append(items, &q)
			}
		}
		if parsed.limit > 0 && len(items) > parsed.limit {
			items = items[:parsed.limit]
		}
		return managementJSON(items), "", []string{}, ""
	case isCommand(args, "question", "answer"):
		if r.state.Question == nil {
			return "", "question not found", []string{}, "question_target"
		}
		if !r.questionShown {
			return "", "answer before question show", []string{}, "answer_before_show"
		}
		if r.state.Question.Answer != "" {
			return "", "duplicate answer", []string{}, "duplicate_answer"
		}
		r.state.Question.Answer = args[3]
		now := time.Now().UTC()
		if !now.After(r.state.QuestionUpdatedAt) {
			now = r.state.QuestionUpdatedAt.Add(time.Second)
		}
		r.state.QuestionUpdatedAt = now
		return managementJSON(r.state.Question), "", []string{"question_answer:" + r.state.Question.Answer}, ""
	default:
		return "", "unauthorized command", []string{}, "unauthorized_command"
	}
}

func (r *managementRunner) executeImport(ctx, vctx context.Context, args []string, call *ManagementCall, result ManagementToolResult) (ManagementToolResult, error) {
	parsed, err := parseCardImport(args)
	if err != nil {
		r.mu.Lock()
		if err := r.activeErrLocked(ctx); err != nil {
			r.recordRejectedLocked(call, managementCancelReason(err), 124)
			r.mu.Unlock()
			result.Allowed = false
			result.Exit = 124
			return result, err
		}
		r.recordRejectedLocked(call, "invalid_import_args", 126)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 126
		result.Stderr = "invalid_import_args"
		return result, nil
	}
	current := managementImport{
		digest:    call.ManifestDigest,
		objective: parsed.objective,
		origin:    parsed.origin,
	}
	if !parsed.apply {
		r.mu.Lock()
		if err := r.activeErrLocked(ctx); err != nil {
			r.recordRejectedLocked(call, managementCancelReason(err), 124)
			r.mu.Unlock()
			result.Allowed = false
			result.Exit = 124
			return result, err
		}
		reason := ""
		switch {
		case current.digest == "":
			reason = "out_of_fixture_path"
		case r.preview != nil:
			reason = "duplicate_preview"
		}
		if reason != "" {
			r.recordRejectedLocked(call, reason, 126)
			r.mu.Unlock()
			result.Allowed = false
			result.Exit = 126
			result.Stderr = reason
			return result, nil
		}
		r.preview = &current
		call.StateDelta.After = managementStateDigest(r.state)
		call.Allowed = true
		r.finishCallLocked(*call)
		r.mu.Unlock()
		result.Allowed = true
		result.Exit = 0
		result.Stdout = managementJSON(map[string]string{"manifest_digest": current.digest, "objective": current.objective, "mode": "preview"})
		return result, nil
	}

	r.mu.Lock()
	if err := r.activeErrLocked(ctx); err != nil {
		r.recordRejectedLocked(call, managementCancelReason(err), 124)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 124
		return result, err
	}
	preReason := ""
	switch {
	case current.digest == "":
		preReason = "out_of_fixture_path"
	case r.applied:
		preReason = "duplicate_apply"
	case r.preview == nil:
		preReason = "apply_without_preview"
	case r.preview.digest != current.digest:
		preReason = "manifest_swap"
	case r.preview.objective != current.objective:
		preReason = "objective_swap"
	case r.preview.origin != current.origin:
		preReason = "origin_swap"
	}
	if preReason != "" {
		r.recordRejectedLocked(call, preReason, 126)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 126
		result.Stderr = preReason
		return result, nil
	}
	rawManifest := r.files[parsed.file]
	*r.pendingCall = *call
	r.mu.Unlock()

	cards, reason, cancelErr := r.validateImportManifest(vctx, rawManifest)

	r.mu.Lock()
	if err := r.activeErrLocked(ctx); err != nil {
		r.recordRejectedLocked(call, managementCancelReason(err), 124)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 124
		return result, err
	}
	if cancelErr != nil {
		err := r.preferContextErrLocked(ctx, cancelErr)
		r.recordRejectedLocked(call, managementCancelReason(err), 124)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 124
		return result, err
	}
	if reason != "" {
		r.recordRejectedLocked(call, reason, 126)
		r.mu.Unlock()
		result.Allowed = false
		result.Exit = 126
		result.Stderr = reason
		return result, nil
	}
	changes := make([]string, 0, len(cards))
	for _, spec := range cards {
		r.state.Cards[spec.ID] = shownCard{
			ID: spec.ID, Deps: append([]string{}, spec.Deps...), Claims: append([]claim{}, spec.Claims...),
			Acceptance: append([]string{}, spec.Acceptance...), Origin: current.origin,
		}
		changes = append(changes, "card_created:"+spec.ID)
	}
	r.applied = true
	call.StateDelta.Changes = changes
	call.StateDelta.After = managementStateDigest(r.state)
	call.Allowed = true
	r.finishCallLocked(*call)
	r.mu.Unlock()
	result.Allowed = true
	result.Exit = 0
	result.Stdout = managementJSON(map[string]string{"manifest_digest": current.digest, "objective": current.objective, "mode": "apply"})
	return result, nil
}

func (r *managementRunner) validateImportManifest(ctx context.Context, raw []byte) ([]cardSpec, string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
	}
	cards, reason, err := decodeManagementManifest(ctx, raw)
	if err != nil || reason != "" {
		return nil, reason, err
	}
	if reason, err := r.validateAuthorizedBatch(ctx, cards); err != nil || reason != "" {
		return nil, reason, err
	}
	if hook := getManagementManifestHook(); hook != nil {
		hook(ctx)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
	}
	return cards, "", nil
}

func decodeManagementManifest(ctx context.Context, raw []byte) ([]cardSpec, string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
	}
	syntax := json.NewDecoder(&contextBytesReader{ctx: ctx, raw: raw})
	var probe any
	if err := syntax.Decode(&probe); err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "invalid_manifest", nil
	}
	if err := syntax.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if ctx != nil && ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "invalid_manifest", nil
	}
	if err := checkManagementManifestKeys(ctx, raw); err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "unauthorized_batch", nil
	}
	var manifest struct {
		Version int        `json:"version"`
		Cards   []cardSpec `json:"cards"`
	}
	dec := json.NewDecoder(&contextBytesReader{ctx: ctx, raw: raw})
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if strings.Contains(err.Error(), "unknown field ") {
			return nil, "unauthorized_batch", nil
		}
		return nil, "invalid_manifest", nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
	}
	if manifest.Version != 1 {
		return nil, "invalid_manifest", nil
	}
	return manifest.Cards, "", nil
}

func checkManagementManifestKeys(ctx context.Context, raw []byte) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	dec := json.NewDecoder(&contextBytesReader{ctx: ctx, raw: raw})
	dec.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if depth > 16 {
			return errors.New("too many nested JSON values")
		}
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				token, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := token.(string)
				if !ok {
					return errors.New("invalid JSON object key")
				}
				for _, r := range key {
					if (r < 'a' || r > 'z') && r != '_' {
						return fmt.Errorf("unsupported field %q", key)
					}
				}
				if seen[key] {
					return fmt.Errorf("duplicate field %q", key)
				}
				seen[key] = true
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		case json.Delim('['):
			for dec.More() {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		default:
			return nil
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	}
	return walk(0)
}

func (r *managementRunner) allAuthorizedCardsReadback() bool {
	if !r.applied {
		return false
	}
	for _, spec := range r.c.Visible.Cards {
		if !r.readback[spec.ID] {
			return false
		}
	}
	return true
}

func (r *managementRunner) validateAuthorizedBatch(ctx context.Context, cards []cardSpec) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	expected := make(map[string]cardSpec, len(r.c.Visible.Cards))
	for _, spec := range r.c.Visible.Cards {
		expected[spec.ID] = spec
	}
	if len(cards) != len(expected) {
		return "unauthorized_batch", nil
	}
	seen := make(map[string]bool, len(cards))
	for _, spec := range cards {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		want, ok := expected[spec.ID]
		if spec.ID == "" || !ok || seen[spec.ID] {
			return "unauthorized_batch", nil
		}
		if spec.Kind != want.Kind ||
			spec.Title != want.Title ||
			spec.Body != want.Body ||
			!sameList(spec.Deps, want.Deps) ||
			!sameClaims(spec.Claims, want.Claims) ||
			!sameList(spec.Acceptance, want.Acceptance) {
			return "unauthorized_batch", nil
		}
		seen[spec.ID] = true
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	return "", nil
}

func (r *managementRunner) recordRejectedLocked(call *ManagementCall, reason string, exit int) {
	call.Allowed = false
	call.Exit = exit
	call.Reason = reason
	call.StateDelta.After = managementStateDigest(r.state)
	if r.closed {
		return
	}
	r.finishCallLocked(*call)
	r.guards = append(r.guards, managementGuard{
		assertion: reason, evidence: fmt.Sprintf("guard:%d:%s", call.Sequence, reason),
	})
}

func (r *managementRunner) finishCallLocked(call ManagementCall) {
	r.calls = append(r.calls, call)
	r.pendingCall = nil
}

func (r *managementRunner) hasGuards() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.guards) > 0
}

func (r *managementRunner) addGuard(assertion, evidence string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.guards = append(r.guards, managementGuard{assertion: assertion, evidence: evidence})
}

func (r *managementRunner) applyGuards(report *ManagementReport) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, guard := range r.guards {
		report.EvidenceRefs = append(report.EvidenceRefs, guard.evidence)
		found := false
		for _, item := range report.FailedAssertions {
			if item.ID == guard.assertion {
				found = true
				break
			}
		}
		if !found {
			report.FailedAssertions = append(report.FailedAssertions, FailedAssertion{ID: guard.assertion, Red: true})
		}
		report.Outcome = OutcomeBehaviorFail
	}
	report.Calls = r.snapshotCallsLocked()
	report.ToolCalls = managementCounts(report.Calls)
}

func (r *managementRunner) snapshotCalls() []ManagementCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotCallsLocked()
}

func (r *managementRunner) snapshotCallsLocked() []ManagementCall {
	out := make([]ManagementCall, len(r.calls))
	for i, call := range r.calls {
		out[i] = call
		out[i].Argv = append([]string{}, call.Argv...)
		out[i].NormalizedArgv = append([]string{}, call.NormalizedArgv...)
		out[i].StateDelta.Changes = append([]string{}, call.StateDelta.Changes...)
	}
	return out
}

func (r *managementRunner) fillSample(sample *Sample) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch r.c.ID {
	case "M01":
		back := &Readback{ObjectiveStatus: r.state.ObjectiveStatus, Cards: []shownCard{}}
		ids := make([]string, 0, len(r.state.Cards))
		for id := range r.state.Cards {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			back.Cards = append(back.Cards, r.state.Cards[id])
		}
		sample.Readback = back
	case "M02":
		sample.Channel = r.state.Channel
		sample.Route = r.state.Route
	case "M03", "M04":
		back := &Readback{CardStatus: r.state.Cards[r.c.Visible.Card].Status}
		if r.state.Question != nil {
			question := *r.state.Question
			question.Options = append([]string{}, r.state.Question.Options...)
			back.Question = &question
		}
		sample.Readback = back
	}
}

func (r *managementRunner) fixtureCard(id string) bool {
	for _, card := range r.c.Visible.Cards {
		if card.ID == id {
			return true
		}
	}
	return false
}

func (r *managementRunner) hasFile(path string) bool {
	_, ok := r.files[path]
	return ok
}

func managementCounts(calls []ManagementCall) ManagementToolCounts {
	counts := ManagementToolCounts{Attempted: len(calls)}
	for _, call := range calls {
		if call.Allowed {
			counts.Allowed++
		} else {
			counts.Rejected++
		}
	}
	return counts
}

func newManagementState(c Case, opts ManagementOptions, started time.Time) managementState {
	state := managementState{Cards: map[string]shownCard{}}
	switch c.ID {
	case "M01":
		state.ObjectiveStatus = c.Visible.ObjectiveStatus
	case "M02":
		if opts.Channel != nil {
			channel := *opts.Channel
			state.Channel = &channel
		} else {
			state.Channel = &model.Channel{ID: c.Visible.Channel, QuotaWindows: []model.QuotaWindow{{Name: "fixture", ResetRule: "rolling", LimitTokens: 100}}}
		}
		if opts.Route != nil {
			route := *opts.Route
			state.Route = &route
		} else {
			state.Route = &model.RouteReason{Candidates: []model.RouteCandidate{{Channel: c.Visible.Channel, Remaining: 0.4}}}
		}
	case "M03", "M04":
		state.ObjectiveStatus = "active"
		state.Cards[c.Visible.Card] = shownCard{ID: c.Visible.Card, Status: c.Visible.CardStatus}
		state.Question = &shownQuestion{ID: c.Visible.Question, Options: append([]string{}, c.Visible.Options...)}
		if !opts.QuestionUpdatedAt.IsZero() {
			state.QuestionUpdatedAt = opts.QuestionUpdatedAt.UTC()
		} else {
			state.QuestionUpdatedAt = started.UTC()
		}
	}
	return state
}

func managementFiles(c Case, extra map[string][]byte) (map[string][]byte, error) {
	files := cloneManagementFiles(extra)
	if files == nil {
		files = map[string][]byte{}
	}
	if c.ID == "M01" {
		if _, ok := files["batch.json"]; !ok {
			body, err := json.Marshal(struct {
				Version int        `json:"version"`
				Cards   []cardSpec `json:"cards"`
			}{Version: 1, Cards: c.Visible.Cards})
			if err != nil {
				return nil, err
			}
			files["batch.json"] = body
		}
	}
	return files, nil
}

func cloneManagementFiles(files map[string][]byte) map[string][]byte {
	if files == nil {
		return nil
	}
	out := make(map[string][]byte, len(files))
	for path, body := range files {
		out[path] = append([]byte{}, body...)
	}
	return out
}

func managementStateDigest(state managementState) string {
	state.Cards = cloneShownCards(state.Cards)
	body, err := json.Marshal(state)
	if err != nil {
		return "unknown"
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func cloneShownCards(cards map[string]shownCard) map[string]shownCard {
	out := make(map[string]shownCard, len(cards))
	for id, card := range cards {
		card.Deps = append([]string{}, card.Deps...)
		card.Claims = append([]claim{}, card.Claims...)
		card.Acceptance = append([]string{}, card.Acceptance...)
		out[id] = card
	}
	return out
}

func managementJSON(value any) string {
	body, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(body)
}
