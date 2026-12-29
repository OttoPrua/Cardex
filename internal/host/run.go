package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/proxy"
	"github.com/OttoPrua/Cardex/internal/pty"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/sandbox"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/textclip"
)

// Set only by the test harness. A same-UID CLI, environment variable,
// staged or historically healthy channel cannot supply a live adapter.
var syntheticStrictComparisonRelay func(context.Context, []byte, ...string) (*runner.CompatibleRelay, error)

// Set only by unit tests to simulate a host interruption right after
// ClaimSingleShotHost commits attempt.PID and before canonical host.identity
// is written.
var beforeSingleShotHostIdentityFinalize func(attemptDir string, attempt model.Attempt) error

type ptyChooser interface {
	NeedsPTYFor(runner.LaunchSpec) bool
}

func run(ctx context.Context, home, attemptID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	home, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		return err
	}
	defer db.Close()

	preclaim, err := db.ReadHostPreclaim(ctx, attemptID)
	if err != nil {
		return err
	}
	attempt, card := preclaim.Attempt, preclaim.Card
	reservation, err := db.CheckStrictBudgetPreparation(ctx, attempt)
	if reservation != nil || errors.Is(err, store.ErrStrictBudgetBlocked) {
		return runStrictBudget(ctx, db, home, attempt, card)
	}
	if err != nil {
		return err
	}
	promptPath := roots.ResolveStored(home, attempt.PromptPath)
	attemptDirEarly := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	strict := card.StrictComparison() || attempt.StrictComparison()
	single, err := db.SingleShot(ctx, card.ID)
	if err != nil {
		return err
	}
	if single.Enabled() {
		if single.AttemptID != attempt.ID || !single.LaunchIssued || single.HostClaimed {
			return nil
		}
		if strict || card.StrictDeps || requiresBrowser(card) || requiresGoal(card) {
			return stopUnclaimedSingleShot(ctx, db, attempt, "unsupported protected spike execution mode")
		}
		if reason := mismatchedSingleShotDuration(attemptDirEarly, single.Duration); reason != "" {
			return stopUnclaimedSingleShot(ctx, db, attempt, reason)
		}
	}
	if strict && syntheticStrictComparisonRelay == nil {
		// Never take an execution claim or touch the generic D1 admission for
		// a disabled provider. Only the writer can prove this is still the
		// same pristine, current strict dispatch and persist a no-wire refusal.
		return refuseDisabledComparison(ctx, db, card, attempt)
	}
	if !single.Enabled() && !card.StrictDeps && !strict {
		if ok, err := db.GuardPreparedRetainedRetry(ctx, attempt, false); err != nil || !ok {
			return err
		}
	}
	if card.UsesStrictReviewObjects(attempt) {
		ctx = proc.WithExactGitObjects(ctx)
	}
	if card.StrictDeps {
		allowed, err := strictLaunchGate(ctx, db, &attempt, strictProbe)
		if err != nil || !allowed {
			return err
		}
	}
	var claim store.StrictComparisonClaim
	if strict {
		var claimed bool
		claim, claimed, err = db.ClaimStrictComparison(ctx, attempt)
		if err != nil {
			return fmt.Errorf("host: cannot claim strict comparison attempt: %w", err)
		}
		if !claimed {
			// The existing/finished owner is authoritative. A duplicate
			// invocation must not resolve credentials or modify its result.
			return nil
		}
	}
	channel, err := db.GetChannel(ctx, attempt.Route.Channel)
	if err != nil {
		if single.Enabled() {
			return stopUnclaimedSingleShot(ctx, db, attempt, "protected spike route unavailable before executor start")
		}
		if strict {
			return stopHostComparison(ctx, db, &attempt, &card, "strict comparison channel is unavailable")
		}
		return fmt.Errorf("host: load channel: %w", err)
	}
	if single.Enabled() {
		if channel.Runner != model.RunnerCursor || channel.CompatibleRuntimeHeld() || channel.Health != model.HealthOK || attempt.Route != single.Route {
			return stopUnclaimedSingleShot(ctx, db, attempt, "protected spike route unavailable before executor start")
		}
		if err := os.MkdirAll(attemptDirEarly, 0o755); err != nil {
			return stopUnclaimedSingleShot(ctx, db, attempt, "protected spike attempt directory unavailable before executor start")
		}
		hostID, idErr := captureProcessIdentity(os.Getpid())
		if idErr != nil {
			return stopUnclaimedSingleShot(ctx, db, attempt, "protected spike host identity unavailable before executor start")
		}
		// Stage this host's PID-scoped identity durably BEFORE ClaimSingleShotHost
		// commits attempt.PID in SQLite. Concurrent contenders have distinct PIDs
		// so staged files never collide, and if this process exits between
		// ClaimSingleShotHost and canonical host.identity write, recovery reads
		// host.identity.<pid> instead of treating the launch as a legacy record.
		stagedHostIDPath := stagedHostIdentityPath(attemptDirEarly, os.Getpid())
		if err := persistProcessIdentityFile(stagedHostIDPath, hostID); err != nil {
			return stopUnclaimedSingleShot(ctx, db, attempt, "protected spike host identity could not be recorded before claim")
		}
		claimed, claimErr := db.ClaimSingleShotHost(ctx, &attempt, os.Getpid(), time.Now())
		if claimErr != nil {
			// Retain stagedHostIDPath on uncertain commit error so recovery still
			// sees the exact identity if SQLite committed the claim.
			return claimErr
		}
		if !claimed {
			_ = os.Remove(stagedHostIDPath)
			return stopUnclaimedSingleShot(ctx, db, attempt, "protected spike launch could not claim authorization")
		}
		if beforeSingleShotHostIdentityFinalize != nil {
			if err := beforeSingleShotHostIdentityFinalize(attemptDirEarly, attempt); err != nil {
				return err
			}
		}
		if err := persistProcessIdentityFile(filepath.Join(attemptDirEarly, hostIdentityName), hostID); err != nil {
			return failSingleShotStart(ctx, db, &attempt, err)
		}
		_ = os.Remove(stagedHostIDPath)
	}
	if strict && !comparisonTargetReady(card, attempt, channel) {
		return stopHostComparison(ctx, db, &attempt, &card, "strict comparison target is no longer available")
	}
	handoff := func(reason string) error {
		if single.Enabled() {
			return failSingleShotStart(ctx, db, &attempt, errors.New(reason))
		}
		if strict {
			return handoffReview(ctx, db, &attempt, &card, reason)
		}
		return handoffBeforeClaim(ctx, db, preclaim, channel, reason)
	}
	approvedBindingID := ""
	if attempt.RouteReason.Dispatch != nil {
		approvedBindingID = attempt.RouteReason.Dispatch.CompatibleBindingID
	}
	if !strict && syntheticCompatibleRelay == nil && (approvedBindingID != "" || channel.CompatibleRuntimeHeld()) {
		return db.HoldPreparedCompatibleAttempt(ctx, card, attempt, observeCompatibleObjective(ctx, db, card), time.Now())
	}
	if approvedBindingID != "" && approvedBindingID != runner.CompatibleBindingID(channel.EngineProfile) {
		return handoff("api channel dispatch binding changed; select an approved route again")
	}
	r, ok := runner.Lookup(string(channel.Runner))
	if !ok {
		return fmt.Errorf("host: runner %q is not registered", channel.Runner)
	}
	if attempt.Worktree == "" {
		return errors.New("host: attempt has no worktree")
	}
	var goalMode bool
	var goalRunner runner.Runner
	if gr, isGoal := r.(runner.GoalRunner); isGoal && requiresGoal(card) {
		launch := runner.GoalLaunch{WorkDir: attempt.Worktree, AttemptID: attempt.ID}
		if promptPath != "" {
			body, err := os.ReadFile(promptPath)
			if err != nil {
				return fmt.Errorf("host: goal prompt: %w", err)
			}
			launch.Prompt = string(body)
		}
		r = gr.ForGoal(launch)
		goalMode = true
		goalRunner = r
	}

	cfg := loadConfig(home)
	credentialNames := runner.CompatibleConfigCredentialNames(cfg.Engines)
	ctx = proc.WithCompatibleCredentialNames(ctx, credentialNames)
	spec := runner.LaunchSpec{
		AttemptID:    attempt.ID,
		AttemptIndex: attempt.Index,
		WorkDir:      attempt.Worktree,
		PromptPath:   promptPath,
		Model:        attempt.Route.Model,
		DropEnv:      proc.CompatibleCredentialNames(ctx),
	}
	if goalMode {
		spec.SessionID = attempt.ID
	}
	if channel.Runner == model.RunnerGrok {
		approval, reason := resolveGrokApproval(cfg, channel.ID, card.Objective)
		if reason != "" {
			return handoff(reason)
		}
		spec.GrokApproval = approval
	}
	if speed := strings.TrimSpace(attempt.Route.Speed); speed != "" {
		args, err := runner.ResolveSpeedArgs(channel, speed, cfg.ChannelSpeedArgs)
		if err != nil {
			return handoff("speed " + speed + ": " + err.Error())
		}
		spec.Speed = speed
		spec.SpeedArgs = args
	}
	attemptDir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	scriptPath := filepath.Join(attemptDir, "script.json")
	if st, err := os.Stat(scriptPath); err == nil && !st.IsDir() {
		spec.ScriptPath = scriptPath
	}
	var relay *runner.CompatibleRelay
	apiIsolated := false
	if channel.Runner != model.RunnerClaude && runner.IsCompatibleBinding(channel.EngineProfile) {
		return handoff("api channel requires the claude runner")
	}
	if channel.Runner == model.RunnerClaude && strings.TrimSpace(channel.EngineProfile) != "" {
		raw, reason := resolveEngineProfile(cfg, channel.EngineProfile)
		if reason != "" {
			return handoff(reason)
		}
		spec.Script = raw
		if runner.IsCompatibleEngine(raw) {
			if !strict && syntheticCompatibleRelay == nil {
				sum := sha256.Sum256(raw)
				proof := store.CompatibleRefusal{
					ProfileDigest: fmt.Sprintf("%x", sum),
					Verify: func(current model.Channel) bool {
						if !reflect.DeepEqual(current, channel) {
							return false
						}
						currentRaw, reason := resolveEngineProfile(loadConfig(home), current.EngineProfile)
						return reason == "" && runner.IsCompatibleEngine(currentRaw) && sha256.Sum256(currentRaw) == sum
					},
				}
				return db.HoldCompatibleRefusal(ctx, card, attempt, observeCompatibleObjective(ctx, db, card), time.Now(), proof)
			}
			apiIsolated = true
			spec.CardKind = card.Kind
			if !runner.IsCompatibleBinding(channel.EngineProfile) {
				return handoff("api channel requires an explicit channel set binding")
			}
			if requiresBrowser(card) || requiresGoal(card) {
				return handoff("api channel cannot provide requested browser or goal isolation")
			}
			var fileRoots []string
			if runner.CompatibleFileRef(raw) {
				obj, err := db.GetObjective(ctx, card.Objective)
				if err != nil {
					return handoff("api channel cannot verify credential outside the repository")
				}
				project, err := db.GetProject(ctx, obj.Project)
				if err != nil || project.RepoPath == "" {
					return handoff("api channel cannot verify credential outside the repository")
				}
				fileRoots = []string{home, project.RepoPath, attempt.Worktree}
				if project.WorktreeRoot != "" {
					fileRoots = append(fileRoots, project.WorktreeRoot)
				}
			}
			verified, err := runner.ValidateCompatibleLaunch(spec, channel, approvedBindingID, fileRoots...)
			if err != nil {
				return handoff(err.Error())
			}
			spec.Script = verified
			if _, reason := attemptDeadline(attemptDir); reason != "" {
				return handoff(reason)
			}
			spec.DropEnv = runner.CompatibleChildDropNames(home)
			configDir, err := isolateClaudeConfig(attemptDir)
			if err != nil {
				return handoff(err.Error())
			}
			spec.ConfigDir = configDir
			defer cleanupClaudeConfig(db, attempt.ID, configDir)
			startRelay := syntheticCompatibleRelay
			if strict {
				startRelay = syntheticStrictComparisonRelay
			}
			relay, err = startRelay(ctx, verified, fileRoots...)
			if err != nil {
				return handoff(err.Error())
			}
			defer relay.Close()
			if strict {
				pinned := attempt
				validatedSpec := spec
				prompt, _ := card.ComparisonInput()
				approvedBody := card.Body
				relay.RequireModelEvidence(pinned.Route.Model, prompt, func(requestCtx context.Context, generation bool) bool {
					// No private input crosses the relay if the pinned
					// binding/status changed while the process was starting.
					freshChannel, chErr := db.GetChannel(requestCtx, pinned.Route.Channel)
					freshCard, cardErr := db.GetCard(requestCtx, pinned.Card)
					if chErr != nil || cardErr != nil || !comparisonTargetReady(freshCard, pinned, freshChannel) {
						return false
					}
					raw, reason := resolveEngineProfile(loadConfig(home), freshChannel.EngineProfile)
					if reason != "" {
						return false
					}
					snapshot := validatedSpec
					snapshot.Script = raw
					verified, err := runner.ValidateCompatibleLaunch(snapshot, freshChannel, approvedBindingID, fileRoots...)
					if err != nil || !relay.CredentialCurrent(verified, fileRoots...) {
						return false
					}
					allowed, err := db.AuthorizeStrictComparisonRequest(requestCtx, claim, freshChannel.EngineProfile, approvedBody, generation)
					return err == nil && allowed
				})
			}
			spec.RelayURL, spec.RelayKey = relay.LocalURL, relay.LocalKey
		}
	} else if cfg.invalid {
		appendEvent(ctx, db, attempt.ID, "host_config", map[string]string{"message": "config.json ignored"})
	}
	var legacyObjective *model.Objective
	namedLegacy := !strict && !apiIsolated && !card.StrictDeps && channel.Runner == model.RunnerClaude &&
		strings.TrimSpace(channel.EngineProfile) != "" && !channel.CompatibleRuntimeHeld() && approvedBindingID == ""
	if namedLegacy {
		legacyObjective = observeCompatibleObjective(ctx, db, card)
	}
	argv, env, err := r.Build(spec)
	if err != nil {
		if apiIsolated {
			return handoff(err.Error())
		}
		if namedLegacy && legacyObjective != nil && runner.IsLegacyClaudeBuildBlock(err) {
			buildErr, digest := err, sha256.Sum256(spec.Script)
			held, holdErr := db.HoldLegacyClaudeBuild(ctx, card, attempt, *legacyObjective, channel, time.Now(), func() bool {
				current := loadConfig(home)
				raw, reason := resolveEngineProfile(current, channel.EngineProfile)
				dropEnv := runner.CompatibleConfigCredentialNames(current.Engines)
				return reason == "" && sha256.Sum256(raw) == digest &&
					runner.LegacyClaudeBuildBlockCurrent(buildErr, raw, dropEnv)
			})
			if holdErr != nil || held {
				return holdErr
			}
		}
		return err
	}
	if len(argv) == 0 {
		return errors.New("host: runner returned an empty command")
	}
	needPTY := r.NeedsPTY()
	if chooser, ok := r.(ptyChooser); ok {
		needPTY = chooser.NeedsPTYFor(spec)
	}

	if err := os.MkdirAll(attempt.Worktree, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(attemptDir, 0o755); err != nil {
		return err
	}
	logPath := filepath.Join(attemptDir, "output.log")
	limit, durationReason := attemptDeadline(attemptDir)
	if durationReason != "" {
		// A missing, empty, or non-positive limit must not start the executor.
		return handoff(durationReason)
	}

	if card.StrictDeps {
		allowed, err := strictLaunchGateWithHostDir(ctx, db, &attempt, strictClaim, attemptDir)
		if err != nil || !allowed {
			return err
		}
	} else if single.Enabled() {
		// ClaimSingleShotHost already recorded this host PID.
	} else {
		claimed := false
		if err := db.WithWriteTx(ctx, func(tx context.Context) error {
			fresh, err := db.GetAttempt(tx, attempt.ID)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(fresh, attempt) || fresh.Outcome != "" || fresh.Exit != nil || !fresh.EndedAt.IsZero() || (fresh.PID != 0 && fresh.PID != os.Getpid()) {
				return nil
			}
			if !strict && syntheticCompatibleRelay == nil {
				// A host built before the historical park must not claim just
				// because that park deliberately preserved the old attempt row.
				freshCard, err := db.GetCard(tx, fresh.Card)
				if err != nil {
					return err
				}
				if freshCard.WaitReason == model.CompatibleHistoricalRecoveryHold {
					return nil
				}
			}
			if !strict {
				if ok, err := allowHostHealthTx(tx, db, fresh); err != nil || !ok {
					return err
				}
				if ok, err := db.GuardPreparedRetainedRetry(tx, fresh, false); err != nil || !ok {
					return err
				}
			}
			if err := db.ClaimStrictBudgetPreparation(tx, fresh); err != nil {
				return err
			}
			if err := persistHostIdentity(attemptDir, os.Getpid()); err != nil {
				return err
			}
			attempt.PID = os.Getpid()
			if attempt.StartedAt.IsZero() {
				attempt.StartedAt = time.Now().UTC()
			}
			if err := db.UpdateAttempt(tx, &attempt); err != nil {
				return err
			}
			claimed = true
			return nil
		}); err != nil || !claimed {
			if errors.Is(err, store.ErrStrictBudgetBlocked) {
				return runStrictBudget(ctx, db, home, attempt, card)
			}
			return err
		}
	}

	if channel.Runner == model.RunnerClaude {
		attempt.RouteReason.ResolvedModel = spec.Model
		if profile, ok := runner.ParseEngineProfile(spec.Script); ok {
			attempt.RouteReason.ResolvedModel = runner.MapEngineModel(profile, spec.Model)
		}
	}

	// Legacy launch keeps its existing proxy behavior. API1 uses one
	// attempt-scoped local transport and no configured/inherited proxy.
	if !apiIsolated {
		if pe, err := proxy.ChildEnv(home, channel.ID); err != nil {
			appendEvent(ctx, db, attempt.ID, "host_config", map[string]string{"message": err.Error()})
		} else if pe != nil {
			env = append(env, pe...)
		}
	}
	// A browser card gets its own Chrome, started here outside the seatbelt
	// so Chrome keeps its own sandbox. It is stopped when this run returns.
	// A browser_start event with an error is terminal: no browser_stop follows.
	// Card cancel is watched only once the executor starts; Chrome startup is
	// bounded by browserStartTimeout.
	if card.StrictDeps && requiresBrowser(card) {
		reviewScope, err := proveStrictHostReviewScope(ctx, db, card, attempt)
		if err != nil {
			return err
		}
		allowed, err := strictLaunchGateWithReviewScope(ctx, db, &attempt, strictExec, reviewScope)
		if err != nil || !allowed {
			return err
		}
	}
	groupUnconfirmed := false
	if requiresBrowser(card) {
		b, err := launchBrowser(ctx, cfg, attemptDir)
		if err != nil {
			appendEvent(ctx, db, attempt.ID, "browser_start", map[string]any{"error": err.Error()})
			return failStart(ctx, db, &attempt, err)
		}
		defer func() {
			if groupUnconfirmed {
				return
			}
			b.Stop()
			appendEvent(context.Background(), db, attempt.ID, "browser_stop", map[string]any{"pgid": b.pgid})
		}()
		appendEvent(ctx, db, attempt.ID, "browser_start", map[string]any{"pgid": b.pgid, "cdp": b.httpURL})
		env = append(env, b.Env(env)...)
	}
	scratchDir, cleanupScratch, serr := prepareRunScratch(ctx, db, home, card, attempt.ID, attemptDir)
	if serr != nil {
		return failStart(ctx, db, &attempt, serr)
	}
	defer func() {
		if !groupUnconfirmed {
			cleanupScratch()
		}
	}()
	if apiIsolated {
		if err := runner.ProveAPIIsolation(spec, argv, env); err != nil {
			return handoffReview(ctx, db, &attempt, &card, err.Error())
		}
	}
	cmd, err := commandForEnv(argv, env, apiIsolated)
	if err == nil && !apiIsolated {
		cmd.Env = proc.CompatibleChildEnv(ctx, cmd.Env)
	}
	if err != nil {
		return failStart(ctx, db, &attempt, err)
	}
	cmd.Env = roots.ApplyTempEnv(cmd.Env, scratchDir)
	if card.Kind == model.KindSpike || card.Kind == model.KindDev {
		cmd.Env = roots.ApplyToolchainCacheEnv(cmd.Env, scratchDir)
	}
	// The shim is first on PATH. The executor keeps tool homes and GIT_*;
	// only `go test` is started with AcceptanceEnv.
	if !apiIsolated {
		wrapGo := proc.PrependGoTestWrap
		if card.UsesStrictReviewObjects(attempt) {
			wrapGo = proc.PrependExactGoTestWrap
		}
		cmd.Env, err = wrapGo(cmd.Env, filepath.Join(attemptDir, "go-wrap"))
		if err != nil {
			return failStart(ctx, db, &attempt, err)
		}
	}
	cmd.Dir = attempt.Worktree
	// The host appends each chunk to output.log. The attempt directory stays
	// outside the sandbox write list, and bytes already seen survive a crash.
	capture, err := openAttemptLog(logPath)
	if err != nil {
		return failStart(ctx, db, &attempt, err)
	}
	defer capture.Close()
	// An empty config or a closed switch keeps capture itself as the sink.
	sink, progress := executorOutput(capture, cfg, ctx, db, attempt)
	var idle *idleWatch
	if d := cfg.idleTimeout(); !single.Enabled() && d > 0 {
		idle = &idleWatch{timeout: d}
	}
	var logRead, logWrite *os.File
	var copied chan struct{}
	if !needPTY {
		if strict {
			prompt, _ := card.ComparisonInput()
			cmd.Stdin = strings.NewReader(prompt)
		} else if promptPath != "" {
			prompt, err := openPrompt(ctx, promptPath)
			if err != nil {
				return failStart(ctx, db, &attempt, err)
			}
			defer prompt.Close()
			cmd.Stdin = prompt
		}
		logRead, logWrite, err = os.Pipe()
		if err != nil {
			return failStart(ctx, db, &attempt, err)
		}
		cmd.Stdout = logWrite
		cmd.Stderr = logWrite
		var output io.Reader = logRead
		if idle != nil {
			output = activityReader{logRead, idle}
		}
		copied = make(chan struct{})
		go func() {
			defer close(copied)
			if strict {
				// Strict results come only from the authenticated relay.
				// Do not retain arbitrary executor stdout/stderr as answers.
				_, _ = io.Copy(io.Discard, output)
			} else if relay != nil {
				relay.CopyOutput(sink, output)
			} else {
				_, _ = io.Copy(sink, output)
			}
		}()
	}

	scope := sandbox.Scope{
		FixedRoots: []string{attempt.Worktree},
		CardexHome: home,
	}
	if scratchDir != "" {
		scope.FixedRoots = append(scope.FixedRoots, scratchDir)
	}
	if apiIsolated {
		scope.FixedRoots = append(scope.FixedRoots, spec.ConfigDir)
	} else {
		scope.RunnerRoots = r.WritablePaths()
		approved, relErr := sandbox.LoadRelocations(home)
		if relErr != nil {
			closePipe(logWrite, logRead)
			if copied != nil {
				<-copied
			}
			return failStart(ctx, db, &attempt, relErr)
		}
		scope.Relocations = approved
	}
	var wrapped *exec.Cmd
	if !strict && sandboxOff(ctx, db, card) {
		wrapped, err = sandbox.Off(cmd)
	} else {
		wrapped, err = sandbox.WrapScoped(cmd, scope)
	}
	if err != nil {
		closePipe(logWrite, logRead)
		if copied != nil {
			<-copied
		}
		return failStart(ctx, db, &attempt, err)
	}
	for _, ev := range sandbox.Consume(wrapped) {
		var payload any = map[string]string{"message": ev.Data}
		if json.Valid([]byte(ev.Data)) {
			payload = json.RawMessage(ev.Data)
		}
		appendEvent(ctx, db, attempt.ID, ev.Type, payload)
	}
	if !needPTY {
		proc.NewGroup(wrapped)
	}

	if strict {
		fresh, channelErr := db.GetChannel(ctx, attempt.Route.Channel)
		freshCard, cardErr := db.GetCard(ctx, attempt.Card)
		if channelErr != nil || cardErr != nil || !comparisonTargetReady(freshCard, attempt, fresh) {
			closePipe(logWrite, logRead)
			if copied != nil {
				<-copied
			}
			return stopHostComparison(ctx, db, &attempt, &card, "strict comparison target changed before executor start")
		}
	}

	// This is the last atomic database decision before executor spawn.
	// Do not hold a database transaction across process launch. A change
	// after this decision does not revoke a process already admitted.
	if card.StrictDeps {
		reviewScope, scopeErr := proveStrictHostReviewScope(ctx, db, card, attempt)
		if card.UsesStrictReviewObjects(attempt) {
			// Scope the actual post-wrapper child, not just CardeX evidence
			// commands. Plain Git used by the reviewer must see the same objects.
			wrapped.Env = proc.GitObjectScopeEnv(wrapped.Env)
		}
		allowed := false
		err := scopeErr
		if err == nil {
			allowed, err = strictLaunchGateWithReviewScope(ctx, db, &attempt, strictExec, reviewScope)
		}
		if err != nil || !allowed {
			closePipe(logWrite, logRead)
			if copied != nil {
				<-copied
			}
			return err
		}
	}
	if single.Enabled() {
		if needPTY {
			return failSingleShotStart(ctx, db, &attempt, errors.New("protected spike cannot use a PTY"))
		}
		return runSingleShot(ctx, db, home, single, card, attempt, attemptDir, wrapped, r, capture, logRead, logWrite, copied)
	}
	appendEvent(ctx, db, attempt.ID, "host_start", map[string]any{
		"runner":      r.Name(),
		"pty":         needPTY,
		"drive":       needPTY,
		"prompt_path": promptPath,
		"argv":        argv,
	})
	suspendExecutorStart(wrapped)

	var (
		waitErr    error
		driveErr   error
		pid        int
		goalStatus string
		copyResult waitCopyResult
		fired      *stopSignal
	)
	// Canceling the card stops this executor the same way the deadline does,
	// so a canceled card does not keep holding files and its worktree.
	execCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go watchCardCanceled(execCtx, db, card.ID, attempt.ID, stopWatch)
	if needPTY {
		session, err := pty.Start(wrapped)
		if err != nil {
			return failStart(ctx, db, &attempt, err)
		}
		pid = session.Cmd.Process.Pid
		executor, err := persistExecutorGroup(attemptDir, pid)
		if err != nil {
			groupUnconfirmed = executor.abortStart(session.Cmd.Process, err)
			_ = session.Master.Close()
			_ = session.Wait()
			if groupUnconfirmed {
				return err
			}
			return failStartWithState(ctx, db, &attempt, err, true, "persist_executor_group")
		}
		if err := resumeExecutor(pid); err != nil {
			groupUnconfirmed = executor.abortStart(session.Cmd.Process, err)
			_ = session.Master.Close()
			_ = session.Wait()
			if groupUnconfirmed {
				return err
			}
			return failStartWithState(ctx, db, &attempt, err, true, "resume_executor")
		}
		appendEvent(ctx, db, attempt.ID, "executor_pgid", map[string]any{"pgid": pid})
		pr, pw := io.Pipe()
		copied = make(chan struct{})
		var closeConsumer sync.Once
		closeRead := func() {
			closeConsumer.Do(func() { _ = pr.Close() })
		}
		go func() {
			defer close(copied)
			defer pw.Close()
			tmp := make([]byte, 32*1024)
			forward := true
			for {
				n, rerr := session.Master.Read(tmp)
				if n > 0 {
					if idle != nil {
						idle.touch()
					}
					_, _ = sink.Write(tmp[:n])
					if forward {
						if _, werr := pw.Write(tmp[:n]); werr != nil {
							// Drive stopped reading. Keep draining the master
							// into the attempt log.
							forward = false
						}
					}
				}
				if rerr != nil {
					return
				}
			}
		}()
		release := func() {
			_ = session.Master.Close()
			closeRead()
		}
		var stop func()
		var killed <-chan struct{}
		stop, killed, fired = executor.arm(execCtx, pid, limit, release, idle)
		driveErr = r.Drive(ctx, struct {
			io.Reader
			io.Writer
		}{pr, session.Master})
		// Drive has returned. Unblock the capture writer and keep draining.
		closeRead()
		if goalMode {
			goalStatus = goalTerminalStatus(driveErr)
		}
		if goalStatus != "" || (goalMode && errors.Is(driveErr, runner.ErrGoalStartFailed)) {
			// Keep the deadline armed until the verified group has exited.
			executor.stopPTYGoal(pid)
		}
		waitErr, copyResult = osWaitExecutor(session.Wait, pid, func() waitCopyResult {
			return executor.waitCopy(copied, stop, killed, pid)
		})
		_ = session.Master.Close()
	} else {
		if err := wrapped.Start(); err != nil {
			closePipe(logWrite, logRead)
			// Cmd.Start failed without handing us a process. The subsequent
			// process-group persistence failures are NOT no-spawn paths.
			// Exclude preparatory browser/relay children from this proof.
			if card.StrictDeps && wrapped.Process == nil && !requiresBrowser(card) && relay == nil {
				if copied != nil {
					<-copied
				}
				return failStrictNoExecutor(ctx, db, &attempt, err)
			}
			return failStart(ctx, db, &attempt, err)
		}
		pid = wrapped.Process.Pid
		executor, err := persistExecutorGroup(attemptDir, pid)
		if err != nil {
			groupUnconfirmed = executor.abortStart(wrapped.Process, err)
			_ = wrapped.Wait()
			closePipe(logWrite, logRead)
			if groupUnconfirmed {
				return err
			}
			return failStartWithState(ctx, db, &attempt, err, true, "persist_executor_group")
		}
		if err := resumeExecutor(pid); err != nil {
			groupUnconfirmed = executor.abortStart(wrapped.Process, err)
			_ = wrapped.Wait()
			closePipe(logWrite, logRead)
			if groupUnconfirmed {
				return err
			}
			return failStartWithState(ctx, db, &attempt, err, true, "resume_executor")
		}
		appendEvent(ctx, db, attempt.ID, "executor_pgid", map[string]any{"pgid": pid})
		if logWrite != nil {
			_ = logWrite.Close()
			logWrite = nil
		}
		release := func() {
			if logRead != nil {
				_ = logRead.Close()
			}
		}
		var stop func()
		var killed <-chan struct{}
		stop, killed, fired = executor.arm(execCtx, pid, limit, release, idle)
		waitErr, copyResult = osWaitExecutor(wrapped.Wait, pid, func() waitCopyResult {
			return executor.waitCopy(copied, stop, killed, pid)
		})
		if logRead != nil {
			_ = logRead.Close()
		}
	}
	if copyResult.captureTimedOut {
		appendEvent(context.Background(), db, attempt.ID, "capture_wait_timeout", map[string]any{
			"pgid":    pid,
			"wait_ms": postKillWaitBound.Milliseconds(),
		})
	}
	if copyResult.unreapedGroup {
		appendEvent(context.Background(), db, attempt.ID, "unreaped_group", map[string]any{
			"pgid":    pid,
			"wait_ms": postKillWaitBound.Milliseconds(),
		})
	}
	if goalMode {
		driveErr = noteGoalExit(ctx, db, attempt.ID, goalRunner, waitErr, driveErr, goalStatus != "")
		if errors.Is(driveErr, runner.ErrGrokCrash) {
			goalStatus = ""
		}
	}
	reason := fired.Reason()
	if driveErr != nil && reason != stopNone && (errors.Is(driveErr, context.Canceled) || errors.Is(driveErr, io.ErrClosedPipe) || errors.Is(driveErr, os.ErrClosed)) {
		driveErr = nil
	}
	if progress != nil {
		progress.flush()
	}
	output := capture.Bytes()
	if strict {
		proof := relay.ModelEvidence()
		attempt.RouteReason.ProviderModel = &proof
		answer := relay.ComparisonAnswer()
		if exitCode(waitErr) != 0 || reason != stopNone || driveErr != nil || !attempt.VerifiedComparison(card) || answer == "" {
			why := "strict comparison did not produce a verified response"
			if proof.Status == "identity_mismatch" {
				why = "strict comparison provider returned a different model"
			}
			return stopHostComparison(ctx, db, &attempt, &card, why)
		}
		pctx, cancel := persistContext(ctx)
		defer cancel()
		if err := db.CompleteStrictComparison(pctx, claim, proof, answer); err != nil {
			return stopHostComparison(ctx, db, &attempt, &card, "strict comparison result could not be finalized")
		}
		return nil
	}
	unknownBillingEndpoint := hasUnknownBillingEndpoint(channel, wrapped.Env)
	if err := capture.Close(); err != nil {
		_ = finishWithStop(ctx, db, attemptDir, &attempt, card, output, exitCode(waitErr), r, err, driveErr, reason, idle, goalStatus, unknownBillingEndpoint)
		return err
	}
	return finishWithStop(ctx, db, attemptDir, &attempt, card, output, exitCode(waitErr), r, nil, driveErr, reason, idle, goalStatus, unknownBillingEndpoint)
}

func hasUnknownBillingEndpoint(channel model.Channel, env []string) bool {
	if strings.TrimSpace(channel.EngineProfile) != "" {
		return true
	}
	var keys []string
	switch channel.Runner {
	case model.RunnerClaude:
		keys = []string{
			"ANTHROPIC_BASE_URL",
			"ANTHROPIC_FOUNDRY_BASE_URL",
			"ANTHROPIC_BEDROCK_BASE_URL",
			"ANTHROPIC_VERTEX_BASE_URL",
			"CLAUDE_CODE_USE_BEDROCK",
			"CLAUDE_CODE_USE_VERTEX",
			"CLAUDE_CODE_USE_FOUNDRY",
		}
	case model.RunnerCodex:
		keys = []string{
			"OPENAI_BASE_URL",
			"OPENAI_API_BASE",
			"CODEX_API_BASE_URL",
		}
	case model.RunnerCursor:
		keys = []string{
			"CURSOR_BASE_URL",
			"OPENAI_BASE_URL",
			"ANTHROPIC_BASE_URL",
		}
	case model.RunnerGrok:
		keys = []string{
			"XAI_BASE_URL",
			"GROK_BASE_URL",
			"OPENAI_BASE_URL",
		}
	}
	for _, k := range keys {
		if strings.TrimSpace(envLookup(env, k)) != "" {
			return true
		}
	}
	return false
}

func projectScratch(ctx context.Context, db *store.Store, card model.Card) string {
	obj, err := db.GetObjective(ctx, card.Objective)
	if err != nil {
		return ""
	}
	p, err := db.GetProject(ctx, obj.Project)
	if err != nil {
		return ""
	}
	return p.ScratchDir
}

func commandFor(argv, extra []string) (*exec.Cmd, error) {
	return commandForEnv(argv, extra, false)
}

func commandForEnv(argv, extra []string, isolated bool) (*exec.Cmd, error) {
	// ApplyEngineEnv already removed another profile's managed keys. Merging
	// that list back onto os.Environ() would put those keys back.
	base := os.Environ()
	overlay := extra
	if isolated || completeEngineEnv(extra) {
		base = extra
		overlay = nil
	}
	// Do not pass host bootstrap state back into the executable. This marker is
	// a CardeX workflow guard, not an OS permission boundary.
	env := mergeEnv(proc.ExecutorEnv(base), proc.ExecutorEnv(overlay))
	env = mergeEnv(env, []string{proc.ManagedExecutorEnv + "=1"})
	cmd := &exec.Cmd{}
	if argv[0] == "fake" {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		cmd.Path = exe
		cmd.Args = append([]string{exe}, argv...)
		env = mergeEnv(env, []string{"CARDEX_FAKE_CHILD=1"})
	} else {
		path := argv[0]
		if isolated && envLookup(env, "PATH") == "" {
			return nil, errors.New("api channel requires a trusted executor search path")
		}
		if !filepath.IsAbs(path) {
			if found, err := proc.LookPath(path, env); err == nil {
				path = found
			}
		}
		if isolated && !filepath.IsAbs(path) {
			return nil, errors.New("api channel executor could not be resolved to an absolute path")
		}
		cmd.Path = path
		cmd.Args = append([]string{}, argv...)
		proc.Script(cmd)
	}
	cmd.Env = env
	return cmd, nil
}

// completeEngineEnv reports that extra is a full engines environment, not a
// handful of extra variables. It carries PATH and the injected base URL.
func completeEngineEnv(env []string) bool {
	path, base := false, false
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case strings.EqualFold(key, "PATH"): // Windows spells it Path
			path = true
		case key == "ANTHROPIC_BASE_URL":
			base = true
		}
	}
	return path && base
}

func envLookup(env []string, key string) string {
	var got string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, key) {
			got = v
		}
	}
	return got
}

func closePipe(write, read *os.File) {
	if write != nil {
		_ = write.Close()
	}
	if read != nil {
		_ = read.Close()
	}
}

func mergeEnv(base, extra []string) []string {
	vals := map[string]string{}
	order := make([]string, 0, len(base)+len(extra))
	add := func(list []string) {
		for _, kv := range list {
			i := strings.IndexByte(kv, '=')
			if i <= 0 {
				continue
			}
			key := kv[:i]
			if _, ok := vals[key]; !ok {
				order = append(order, key)
			}
			vals[key] = kv[i+1:]
		}
	}
	add(base)
	add(extra)
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, key+"="+vals[key])
	}
	return out
}

// Populated exclusively by a host test helper. Production cannot activate
// compatible provider traffic by configuring an engine, changing health, or
// invoking a prepared attempt directly.
var syntheticCompatibleRelay func(context.Context, []byte, ...string) (*runner.CompatibleRelay, error)

func isolateClaudeConfig(attemptDir string) (string, error) {
	if err := os.MkdirAll(attemptDir, 0o700); err != nil {
		return "", errors.New("api channel isolation parent directory cannot be created")
	}
	dir, err := os.MkdirTemp(attemptDir, "claude-config-")
	if err != nil {
		return "", errors.New("api channel isolation directory cannot be created")
	}
	return dir, nil
}

func cleanupClaudeConfig(db *store.Store, attemptID, dir string) {
	err := os.RemoveAll(dir)
	appendEvent(context.Background(), db, attemptID, "api_channel_cleanup", map[string]any{
		"removed": err == nil,
	})
}

// A detached host can arrive after another attempt has taken the probe.
// Check the current owner in the PID writer, without acquiring or releasing
// anything. An unclaimed preparation can only be resumed by the scheduler.
func allowHostHealthTx(tx context.Context, db *store.Store, a model.Attempt) (bool, error) {
	ch, err := db.GetChannel(tx, a.Route.Channel)
	if err != nil || syntheticCompatibleRelay == nil && ch.CompatibleRuntimeHeld() {
		return false, err
	}
	if !ch.HealthBlocksModel(a.Route.Model) {
		return true, nil
	}
	// Classifier side attempts do not consume a work-route health probe.
	markers, err := db.ListEntityEvents(tx, "attempt:"+a.ID, "classify_attempt")
	if err != nil {
		return false, err
	}
	if len(markers) != 0 {
		return true, nil
	}
	if ch.Health != model.HealthDegraded || a.Route.Model == "" {
		return false, nil
	}
	entity := "channel:" + ch.ID
	events, err := db.ListEntityEvents(tx, entity, model.EventModelHealthRecovery)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	state := model.EvaluateChannelHealthRecovery(ch, events, nil, nil, now).ForModel(a.Route.Model)
	if state.Status == model.HealthManualRecovery {
		strikes, err := db.ListEntityEvents(tx, entity, "unavailable_strike")
		if err != nil {
			return false, err
		}
		state = model.EvaluateChannelHealthRecovery(ch, events, strikes, nil, now).ForModel(a.Route.Model)
	}
	return state.Status == model.HealthProbing && state.ProbeAttempt == a.ID, nil
}

func handoffBeforeClaim(ctx context.Context, db *store.Store, observed store.HostPreclaim, channel model.Channel, reason string) error {
	return db.RecordHostPreclaimHandoff(ctx, observed, channel, reason, trimExcerpt(reason), time.Now())
}

func handoffReview(ctx context.Context, db *store.Store, attempt *model.Attempt, card *model.Card, reason string) error {
	if card.StrictComparison() || attempt.StrictComparison() {
		return stopHostComparison(ctx, db, attempt, card, reason)
	}
	attempt.EndedAt = time.Now().UTC()
	attempt.ErrorExcerpt = trimExcerpt(reason)
	card.Status = model.CardNeedsInput
	card.WaitReason = trimExcerpt(reason)
	if err := db.UpdateCard(ctx, card); err != nil {
		return err
	}
	if err := db.UpdateAttempt(ctx, attempt); err != nil {
		return err
	}
	appendEvent(ctx, db, attempt.ID, "needs_review", map[string]string{"reason": reason})
	return nil
}

const captureFailureName = "capture-failure.json"

// CaptureFailure is a durable local receipt written when workspace capture
// fails so lost-host reconciliation and harvest still block acceptance if the
// finish database transaction rolls back.
type CaptureFailure struct {
	Error      string           `json:"error"`
	ErrorClass model.ErrorClass `json:"error_class,omitempty"`
	Exit       *int             `json:"exit,omitempty"`
	Excerpt    string           `json:"excerpt,omitempty"`
}

// ReadCaptureFailure reads a persisted local capture-failure receipt for an
// attempt. It distinguishes an absent receipt (false, nil) from an unreadable
// or malformed receipt (false, err) so reconcile and harvest defer instead of
// treating the attempt as a clean capture.
func ReadCaptureFailure(home, attemptID, promptPath string) (CaptureFailure, bool, error) {
	if strings.TrimSpace(home) == "" || strings.TrimSpace(attemptID) == "" {
		return CaptureFailure{}, false, nil
	}
	dir := roots.AttemptDir(home, attemptID, promptPath)
	raw, err := os.ReadFile(filepath.Join(dir, captureFailureName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CaptureFailure{}, false, nil
		}
		return CaptureFailure{}, false, fmt.Errorf("read capture failure receipt: %w", err)
	}
	var receipt CaptureFailure
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return CaptureFailure{}, false, fmt.Errorf("decode capture failure receipt: %w", err)
	}
	receipt.Error = strings.TrimSpace(receipt.Error)
	if receipt.Error == "" {
		return CaptureFailure{}, false, errors.New("invalid capture failure receipt: empty error")
	}
	return receipt, true, nil
}

func persistCaptureFailure(attemptDir string, receipt CaptureFailure) error {
	if strings.TrimSpace(attemptDir) == "" {
		return nil
	}
	if err := os.MkdirAll(attemptDir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(attemptDir, ".capture-failure-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(raw)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(attemptDir, captureFailureName)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func removeCaptureFailure(attemptDir string) error {
	if strings.TrimSpace(attemptDir) == "" {
		return nil
	}
	err := os.Remove(filepath.Join(attemptDir, captureFailureName))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func finish(ctx context.Context, db *store.Store, attemptDir string, attempt *model.Attempt, card model.Card, output []byte, code int, r runner.Runner, prior, driveErr error, timedOut bool, goalStatus string, unknownBillingEndpoint bool) error {
	reason := stopNone
	if timedOut {
		reason = stopHardLimit
	}
	return finishWithStop(ctx, db, attemptDir, attempt, card, output, code, r, prior, driveErr, reason, nil, goalStatus, unknownBillingEndpoint)
}

func finishWithStop(ctx context.Context, db *store.Store, attemptDir string, attempt *model.Attempt, card model.Card, output []byte, code int, r runner.Runner, prior, driveErr error, reason stopReason, idle *idleWatch, goalStatus string, unknownBillingEndpoint bool) error {
	commitCtx, commitCancel := persistContext(ctx)
	defer commitCancel()
	attempt.Exit = &code
	attempt.EndedAt = time.Now().UTC()
	attempt.Usage = r.ParseUsage(output)
	attempt.ErrorClass = r.Classify(code, output)
	attempt.ErrorExcerpt = excerpt(output, attempt.ErrorClass)
	if cursor, ok := r.(runner.Cursor); ok && attempt.ErrorClass == model.ErrorQuotaHit {
		if diagnostic := runner.CursorUsageExhaustion(output, cursor.Prompt); diagnostic != "" {
			attempt.ErrorExcerpt = trimExcerpt(diagnostic)
		}
	}
	// A goal terminal already observed is host cleanup when the reaper follows
	// up. That signal must not be stored as the hard-limit timeout.
	if goalStatus != "" {
		reason = stopNone
	}
	if reason == stopHardLimit {
		attempt.ErrorClass = model.ErrorTimeout
		if attempt.ErrorExcerpt == "" {
			attempt.ErrorExcerpt = "hard-limit timeout"
		} else if !strings.Contains(attempt.ErrorExcerpt, "hard-limit timeout") {
			attempt.ErrorExcerpt = trimExcerpt("hard-limit timeout: " + attempt.ErrorExcerpt)
		}
	}
	if driveErr != nil && !errors.Is(driveErr, context.Canceled) {
		msg := trimExcerpt(driveErr.Error())
		if msg != "" && !strings.Contains(attempt.ErrorExcerpt, msg) {
			if attempt.ErrorExcerpt == "" {
				attempt.ErrorExcerpt = msg
			} else {
				attempt.ErrorExcerpt = trimExcerpt(attempt.ErrorExcerpt + "\n" + msg)
			}
		}
		if attempt.ErrorClass == "" {
			raw, merr := json.Marshal(map[string]any{
				"type":  "error",
				"error": map[string]string{"message": driveErr.Error()},
			})
			if merr == nil {
				attempt.ErrorClass = r.Classify(code, raw)
			}
		}
	}
	if attempt.ErrorExcerpt == "" && prior != nil {
		attempt.ErrorExcerpt = trimExcerpt(prior.Error())
	}
	// Keep the watchdog diagnosis independent of PTY teardown diagnostics.
	switch reason {
	case stopIdleTimeout:
		attempt.ErrorClass = model.ErrorTimeout
		attempt.ErrorExcerpt = fmt.Sprintf("idle timeout after %s with no output", idle.timeout)
	case stopCanceled:
		if attempt.ErrorClass == model.ErrorTimeout {
			attempt.ErrorClass = model.ErrorNone
		}
	}
	switch goalStatus {
	case "budget_limited":
		attempt.ErrorClass = model.ErrorBudgetLimited
	case "complete":
		if attempt.ErrorClass == model.ErrorTimeout {
			attempt.ErrorClass = ""
		}
	}
	// Commit keeps this bound. Write-back below opens another one: a child of
	// an expired commit context is already expired, so the result would be lost.
	mgr := workspaceFrom(commitCtx)
	native, managed := mgr.(interface {
		CommitCandidate(context.Context, string, string, string, string, string, bool) (string, error)
	})
	var head string
	var commitErr error
	msg := "cardex " + card.ID + " " + attempt.ID
	if managed {
		var obj model.Objective
		var project model.Project
		obj, commitErr = db.GetObjective(commitCtx, card.Objective)
		if commitErr == nil {
			project, commitErr = db.GetProject(commitCtx, obj.Project)
		}
		if commitErr == nil {
			head, commitErr = native.CommitCandidate(commitCtx, project.RepoPath, attempt.Worktree, attempt.Branch, attempt.BaseCommit, msg, card.Kind == model.KindReview)
		}
	} else {
		head, commitErr = mgr.Commit(commitCtx, attempt.Worktree, msg)
	}
	commitCancel()
	if commitErr == nil && head != "" {
		attempt.HeadCommit = head
	}
	writeCtx, writeCancel := persistContext(ctx)
	defer writeCancel()
	// A failed capture keeps the checkout and leaves outcome, the question, and
	// dev_disposed to harvest. Pre-writing a violation made harvest skip quota
	// observation and stranded manual and paused cards without a question.
	if commitErr != nil {
		attempt.HeadCommit = ""
	}
	receipt := runner.DescribeUsage(r, output, attempt.Usage)
	if unknownBillingEndpoint {
		receipt.InputSemantics = runner.InputSemanticsUnknown
	}
	finishEvent := map[string]any{
		"exit":          code,
		"tokens":        attempt.Usage.Tokens,
		"source":        attempt.Usage.Source,
		"usage_receipt": receipt,
		"error_class":   attempt.ErrorClass,
	}
	switch reason {
	case stopHardLimit:
		finishEvent["stop"] = "hard_limit_timeout"
	case stopIdleTimeout:
		finishEvent["stop"] = "idle_timeout"
	case stopCanceled:
		finishEvent["stop"] = "canceled"
	}
	if goalStatus != "" {
		finishEvent["goal_status"] = goalStatus
	}
	if driveErr != nil && !errors.Is(driveErr, context.Canceled) {
		finishEvent["drive_error"] = driveErr.Error()
	}
	if commitErr == nil {
		if err := db.UpdateAttempt(writeCtx, attempt); err != nil {
			return err
		}
		appendEvent(writeCtx, db, attempt.ID, "host_finish", finishEvent)
		appendEvent(writeCtx, db, attempt.ID, "workspace_commit", map[string]string{"head": head})
		return nil
	}
	// Git errors can include checkout-controlled text. Keep the diagnostic
	// on one line before putting it in the receipt, event, or question.
	errText := trimExcerpt(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, commitErr.Error()))
	if errText == "" {
		errText = "workspace commit failed"
	}
	commitEvent := map[string]any{
		"error":       errText,
		"error_class": string(attempt.ErrorClass),
		"exit":        code,
	}
	exitCopy := code
	receiptErr := persistCaptureFailure(attemptDir, CaptureFailure{
		Error:      errText,
		ErrorClass: attempt.ErrorClass,
		Exit:       &exitCopy,
		Excerpt:    attempt.ErrorExcerpt,
	})
	txErr := db.WithWriteTx(writeCtx, func(tx context.Context) error {
		if err := db.UpdateAttempt(tx, attempt); err != nil {
			return err
		}
		if err := insertEvent(tx, db, attempt.ID, "host_finish", finishEvent); err != nil {
			return err
		}
		return insertEvent(tx, db, attempt.ID, "workspace_commit", commitEvent)
	})
	if txErr == nil {
		_ = removeCaptureFailure(attemptDir)
	}
	if txErr != nil && receiptErr != nil {
		return errors.Join(txErr, receiptErr)
	}
	return txErr
}

func failStart(ctx context.Context, db *store.Store, attempt *model.Attempt, cause error) error {
	return failStartWithState(ctx, db, attempt, cause, false, "executor_start")
}

func failStartWithState(ctx context.Context, db *store.Store, attempt *model.Attempt, cause error, started bool, stage string) error {
	if shot, err := db.SingleShot(ctx, attempt.Card); err == nil && shot.Enabled() && shot.HostClaimed {
		return failSingleShotStart(ctx, db, attempt, cause)
	}
	pctx, cancel := persistContext(ctx)
	defer cancel()
	code := 127
	attempt.Exit = &code
	attempt.EndedAt = time.Now().UTC()
	attempt.ErrorClass = model.ErrorLaunchFailed
	attempt.ErrorExcerpt = trimExcerpt(cause.Error())
	if err := db.UpdateAttempt(pctx, attempt); err != nil {
		return err
	}
	appendEvent(pctx, db, attempt.ID, "host_finish", map[string]any{
		"exit":        code,
		"error":       attempt.ErrorExcerpt,
		"started":     started,
		"error_class": string(attempt.ErrorClass),
		"stage":       stage,
	})
	return cause
}

func trimExcerpt(s string) string {
	s = strings.TrimSpace(s)
	return textclip.TruncateHead(s, 400)
}

// goalTerminalStatus names the goal terminal Drive observed, or "" when Drive
// ended without one. Blocked and paused are terminals for an unattended run:
// nobody is there to resume the goal, so the TUI is closed like on completion.
func goalTerminalStatus(driveErr error) string {
	switch {
	case driveErr == nil:
		return "complete"
	case errors.Is(driveErr, runner.ErrGoalBudgetLimited):
		return "budget_limited"
	case errors.Is(driveErr, runner.ErrGoalBlocked):
		return "blocked"
	case errors.Is(driveErr, runner.ErrGoalPaused):
		return "paused"
	}
	return ""
}

func requiresGoal(card model.Card) bool {
	for _, item := range card.Requires {
		if item == "goal_mode" {
			return true
		}
	}
	return false
}

// noteGoalExit records the WaitStatus fact and calls ConsumeGrokProcessExit.
// A crash replaces driveErr. A PTY line is not this fact.
// keepGoal means a goal terminal was already observed. The host reaper's
// follow-up signal is cleanup, so it does not replace that terminal with a crash.
// Grok keeps its grok_process_exit event; other goal runners record
// goal_process_exit with the runner name.
func noteGoalExit(ctx context.Context, db *store.Store, attemptID string, r runner.Runner, waitErr, driveErr error, keepGoal bool) error {
	exit := runner.GrokProcessExit{}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			exit.Signaled = true
			exit.Signal = int(ws.Signal())
		}
	}
	crash, crashed := runner.ConsumeGrokProcessExit(exit)
	if keepGoal {
		crashed = false
		crash = nil
	}
	var facts runner.GoalFacts
	if rep, ok := r.(runner.GoalReporter); ok {
		facts = rep.GoalFacts()
	}
	event := "goal_process_exit"
	if r.Name() == string(model.RunnerGrok) {
		event = "grok_process_exit"
	}
	appendEvent(ctx, db, attemptID, event, map[string]any{
		"runner":      r.Name(),
		"signaled":    exit.Signaled,
		"signal":      exit.Signal,
		"crash":       crashed,
		"goal_mode":   true,
		"prompt":      facts.Prompt,
		"session_dir": facts.SessionDir,
	})
	if crashed {
		return crash
	}
	return driveErr
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			if ws.Exited() {
				return ws.ExitStatus()
			}
		}
		if code := ee.ExitCode(); code >= 0 {
			return code
		}
	}
	return 1
}

// resultPersistTimeout bounds one post-execution step. The workspace commit
// and the attempt write-back that follows it each take a fresh bound, so a
// commit deadline does not expire the write-back. It is not the run deadline.
var resultPersistTimeout = 30 * time.Second

// persistContext outlives cancellation of the run context, keeps values stored
// on it (the workspace manager), and has its own deadline. Call it again for
// the next step; do not derive that step from the context this call returned.
func persistContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), resultPersistTimeout)
}

// attemptLog appends executor output to output.log as it arrives and keeps
// the same bytes for usage parsing and error classification.
type attemptLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
	f   *os.File
	err error
}

func openAttemptLog(path string) (*attemptLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &attemptLog{f: f}, nil
}

func (l *attemptLog) Write(p []byte) (int, error) {
	if len(p) == 0 || l == nil {
		return 0, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	if l.f != nil {
		n, err := l.f.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		if err != nil && l.err == nil {
			l.err = err
		}
	}
	return len(p), nil
}

func (l *attemptLog) Bytes() []byte {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.buf.Bytes()...)
}

func (l *attemptLog) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		l.err = errors.Join(l.err, l.f.Sync(), l.f.Close())
		l.f = nil
	}
	return l.err
}

// openPrompt opens path. When the run context is cancelled first, the error is
// the context error so failStart still records the attempt.
func openPrompt(ctx context.Context, path string) (*os.File, error) {
	if ctx == nil || ctx.Done() == nil {
		return os.Open(path)
	}
	type result struct {
		f   *os.File
		err error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := os.Open(path)
		ch <- result{f, err}
	}()
	select {
	case <-ctx.Done():
		go func() {
			r := <-ch
			if r.f != nil {
				_ = r.f.Close()
			}
		}()
		return nil, ctx.Err()
	case r := <-ch:
		return r.f, r.err
	}
}

// cancelPoll is how often a running host rereads its card's status.
var cancelPoll = 3 * time.Second

func watchCardCanceled(ctx context.Context, db *store.Store, cardID, attemptID string, stop context.CancelFunc) {
	t := time.NewTicker(cancelPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c, err := db.GetCard(ctx, cardID)
		if err != nil || c.Status != model.CardCanceled {
			continue
		}
		appendEvent(context.Background(), db, attemptID, "card_canceled", map[string]string{"message": "card canceled; executor stopped"})
		stop()
		return
	}
}

// sandboxOff reports whether the card runs outside the Cardex sandbox. An
// explicit card setting wins; an empty one inherits its project's default.
// When the project cannot be read the card stays sandboxed.
func sandboxOff(ctx context.Context, db *store.Store, card model.Card) bool {
	switch card.Sandbox {
	case "off":
		return true
	case "on":
		return false
	}
	obj, err := db.GetObjective(ctx, card.Objective)
	if err != nil {
		return false
	}
	p, err := db.GetProject(ctx, obj.Project)
	if err != nil {
		return false
	}
	return p.Sandbox == "off"
}

func observeCompatibleObjective(ctx context.Context, db *store.Store, card model.Card) *model.Objective {
	if objective, err := db.GetObjective(ctx, card.Objective); err == nil {
		return &objective
	}
	return nil
}
