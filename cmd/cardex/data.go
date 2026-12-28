package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

// objectiveQuestionWrite is nil on the success path. A test may set it so the
// Question step returns an error after CreateObjective, inside the same WithTx.
var objectiveQuestionWrite func(ctx context.Context, db *store.Store, q *model.Question) error

var errSpeedOnStrict = errors.New("--strict-comparison cannot be combined with --speed")
var errSingleShotSpeed = errors.New("single-shot spikes cannot use --speed")

func cmdProject(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, projectGroupUsage) {
		return 0
	}
	switch args[0] {
	case "add":
		return projectAdd(home, asJSON, args[1:], stdout, stderr)
	case "list":
		return projectList(home, asJSON, args[1:], stdout, stderr)
	case "show":
		return projectShow(home, asJSON, args[1:], stdout, stderr)
	case "set":
		return projectSet(home, asJSON, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown project verb %q\n", args[0])
		return 2
	}
}

func projectAdd(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("project add", "create a project record in the home database", "--json", stdout, stderr)
	id := fs.String("id", "", "project id")
	repo := fs.String("repo", "", "main checkout")
	root := fs.String("worktree-root", "", "worktree root")
	testCmd := fs.String("test-cmd", "", "test command")
	design := fs.String("design-dir", "", "design directory")
	sandboxMode := fs.String("sandbox", "on", "project default for its cards: on, or off to run them outside the Cardex sandbox")
	reviewMode := fs.String("review", "", "review mode: auto, off, check, review, or inherit (see docs/review-policy.md)")
	scratchDir := fs.String("scratch-dir", "", "scratch directory for this project's card runs and acceptance commands; overrides the home scratch_dir")
	eventsMode := fs.String("events", "", "card lifecycle events: on, blockers, or off (default off)")
	var forbidden, rules stringsFlag
	fs.Var(&forbidden, "forbidden", "forbidden path")
	fs.Var(&rules, "hard-rule", "project hard rule inherited by prompts; repeat for multiple rules")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if *repo == "" {
		fmt.Fprintln(stderr, "--repo is required")
		return 2
	}
	p := model.Project{
		ID:             *id,
		RepoPath:       *repo,
		WorktreeRoot:   *root,
		TestCmd:        *testCmd,
		DesignDir:      *design,
		ForbiddenPaths: forbidden,
		HardRules:      rules,
		Sandbox:        *sandboxMode,
		Review:         *reviewMode,
		ScratchDir:     *scratchDir,
		Events:         *eventsMode,
	}
	if p.ID == "" {
		gen, err := newID("p")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		p.ID = gen
	}
	if p.WorktreeRoot == "" {
		p.WorktreeRoot = filepath.Join(filepath.Dir(p.RepoPath), "worktrees", "cardex")
	}
	if p.TestCmd == "" {
		p.TestCmd = "go test ./..."
	}
	if p.DesignDir == "" {
		p.DesignDir = "docs/design/"
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	if err := db.CreateProject(context.Background(), &p); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, p, p.ID+"\t"+p.RepoPath)
}

func projectList(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("project list", "list stored projects", "--json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	items, err := db.ListProjects(context.Background())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, items)
	}
	for _, p := range items {
		fmt.Fprintf(stdout, "%s\t%s\n", p.ID, p.RepoPath)
	}
	return 0
}

func projectShow(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("project show", "show one stored project", "<id> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "project show <id>")
		return 2
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	p, err := db.GetProject(context.Background(), fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, p, p.ID+"\t"+p.RepoPath)
}

func cmdObjective(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, objectiveGroupUsage) {
		return 0
	}
	switch args[0] {
	case "add":
		return objectiveAdd(home, asJSON, args[1:], stdout, stderr)
	case "budget":
		return budgetReport(home, args[1:], true, stdout, stderr)
	case "list":
		return objectiveList(home, asJSON, args[1:], stdout, stderr)
	case "show":
		return objectiveShow(home, asJSON, args[1:], stdout, stderr)
	case "brief":
		return objectiveResumeBrief(home, asJSON, args[1:], stdout, stderr)
	case "set":
		return objectiveSet(home, asJSON, args[1:], stdout, stderr)
	case "pause", "resume", "cancel":
		return objectiveTransition(home, asJSON, args[0], args[1:], stdout, stderr)
	case "review-batch":
		return objectiveReviewBatch(home, asJSON, args[1:], stdout, stderr)
	case "completion":
		return objectiveCompletion(home, asJSON, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown objective verb %q\n", args[0])
		return 2
	}
}

func objectiveReviewBatch(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("objective review-batch", "request or reuse a review of the current integration range", "<id> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
		fmt.Fprintln(stderr, "objective review-batch requires an objective id")
		return 2
	}
	if refuseManagedCardWrite(stderr) {
		return 2
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	id, err := loop.ReviewBatch(context.Background(), db, fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	line := id
	if line == "" {
		line = "no batch review queued"
	}
	return emit(stdout, asJSON, map[string]string{"objective": fs.Arg(0), "review_card": id}, line)
}

func objectiveCompletion(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	usage := "objective completion <waive|exclude|revoke|confirm> [flags]"
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	verb := args[0]
	switch verb {
	case "waive", "exclude", "revoke":
		fs := newFlagSet("objective completion "+verb, "record a human completion disposition for a failed or canceled card", "--json", stdout, stderr)
		objectiveID := fs.String("objective", "", "objective id (required)")
		cardID := fs.String("card", "", "card id (required)")
		reason := fs.String("reason", "", "human reason for this disposition")
		actor := fs.String("actor", "operator", "actor identity")
		if code, ok := parseSet(fs, args[1:]); !ok {
			return code
		}
		if strings.TrimSpace(*objectiveID) == "" || strings.TrimSpace(*cardID) == "" {
			fmt.Fprintln(stderr, "--objective and --card are required")
			return 2
		}
		db, err := openStoreForWrite(home)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		defer db.Close()
		disp, err := loop.RecordCompletionCardDisposition(context.Background(), db, *objectiveID, *cardID, verb, *reason, *actor)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return emit(stdout, asJSON, disp, disp.DecisionID+"\t"+disp.Action+"\t"+disp.CardID)
	case "confirm":
		fs := newFlagSet("objective completion confirm", "verify manual integration ancestry and mark the objective done", "--json", stdout, stderr)
		objectiveID := fs.String("objective", "", "objective id (required)")
		candidateID := fs.String("candidate", "", "optional candidate id to confirm")
		actor := fs.String("actor", "operator", "actor identity")
		if code, ok := parseSet(fs, args[1:]); !ok {
			return code
		}
		if strings.TrimSpace(*objectiveID) == "" {
			fmt.Fprintln(stderr, "--objective is required")
			return 2
		}
		db, err := openStoreForWrite(home)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		defer db.Close()
		receipt, err := loop.ConfirmManualObjectiveIntegration(context.Background(), db, home, *objectiveID, *candidateID, *actor)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		summary := fmt.Sprintf("%v\t%v", *objectiveID, receipt["integration_sha"])
		return emit(stdout, asJSON, receipt, summary)
	default:
		fmt.Fprintf(stderr, "unknown objective completion verb %q\n%s\n", verb, usage)
		return 2
	}
}

func objectiveAdd(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("objective add", "create an objective. origin comes from --origin, or from CARDEX_ORIGIN when the flag is absent", "--json", stdout, stderr)
	id := fs.String("id", "", "objective id")
	project := fs.String("project", "", "project id")
	title := fs.String("title", "", "title")
	var acceptance, checks, rules stringsFlag
	fs.Var(&acceptance, "acceptance", "acceptance command")
	fs.Var(&checks, "check", "acceptance checklist item")
	fs.Var(&rules, "hard-rule", "objective hard rule inherited by prompts; repeat for multiple rules")
	soft := &softNumber{name: "soft-tokens", kind: numberInt64}
	hard := &softNumber{name: "hard-tokens", kind: numberInt64}
	priority := &softNumber{name: "priority", kind: numberInt}
	fs.Var(soft, "soft-tokens", "soft token budget")
	fs.Var(hard, "hard-tokens", "hard token budget")
	fs.Var(priority, "priority", "priority")
	attemptBudget := fs.Int64("strict-attempt-tokens", 0, "hard non-cache tokens per attempt (requires --strict-objective-tokens)")
	objectiveBudget := fs.Int64("strict-objective-tokens", 0, "total non-cache budget (requires --strict-attempt-tokens)")
	mode := fs.String("mode", string(model.ModeAuto), "auto or manual")
	freeze := fs.String("freeze-mode", string(model.FreezeSafe), "safe or fast")
	originFlag := fs.String("origin", "", "origin session kind:id; a present flag wins over CARDEX_ORIGIN")
	status := fs.String("status", string(model.ObjectiveActive), "status")
	branch := fs.String("integration-branch", "", "integration branch")
	channel := fs.String("channel", "", "explicit channel")
	modelName := fs.String("model", "", "explicit model")
	workflow := fs.String("workflow", "", "inherit a workflow's profile and objective defaults (explicit flags override, hard rules append)")
	profile := fs.String("profile", "", "dispatch profile name, or clear to inherit the global setting")
	objReview := fs.String("review", "", "review mode: auto, off, check, review, batch, or inherit (see docs/review-policy.md)")
	eventsMode := fs.String("events", "", "card lifecycle events: on, blockers, off, or inherit (defaults to on with --origin; otherwise inherits the project)")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	strictBudget := flagSeen(fs, "strict-attempt-tokens") || flagSeen(fs, "strict-objective-tokens")
	if strictBudget && (*attemptBudget <= 0 || *objectiveBudget <= 0) {
		fmt.Fprintln(stderr, "both strict budgets must be explicitly set to positive token counts")
		return 2
	}
	origin := resolvedOrigin(args)
	if origin != "" && strings.TrimSpace(*originFlag) != "" && !flagSeen(fs, "events") {
		*eventsMode = "on"
	}
	if *project == "" {
		fmt.Fprintln(stderr, "--project is required")
		return 2
	}
	useWorkflow := flagSeen(fs, "workflow")
	explicitProfile := flagSeen(fs, "profile")
	if useWorkflow {
		dir, err := resolveHome(home)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		w, err := findWorkflow(loop.LoadConfig(dir), *workflow)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		if !explicitProfile {
			if w.Shadowed {
				fmt.Fprintf(stderr, "workflow %q is shadowed by config.json dispatch_profiles; specify --profile explicitly\n", w.Name)
				return 2
			}
			*profile = w.Name
		}
		if d := w.ObjectiveDefaults; d != nil {
			if !flagSeen(fs, "events") && d.Events != "" {
				*eventsMode = d.Events
			}
			if !flagSeen(fs, "mode") && d.Mode != "" {
				*mode = d.Mode
			}
			if !flagSeen(fs, "freeze-mode") && d.FreezeMode != "" {
				*freeze = d.FreezeMode
			}
			if !flagSeen(fs, "review") {
				*objReview = d.Review
			}
			if flagSeen(fs, "hard-rule") {
				// CreateObjective normalizes the combined list in the transaction.
				rules = append(d.HardRules, rules...)
			} else {
				rules = d.HardRules
			}
		}
	}
	modeVal, modeOK := normalizeObjectiveMode(*mode)
	freezeVal, freezeOK := normalizeFreezeMode(*freeze)
	statusVal, statusOK := normalizeObjectiveStatus(*status)
	titleVal := *title
	var reasons []string
	if titleVal == "" {
		titleVal = "(needs input)"
		statusVal = model.ObjectivePaused
		reasons = append(reasons, "missing title")
	}
	if !modeOK {
		reasons = append(reasons, "unrecognized mode "+*mode)
		modeVal = model.ModeAuto
		statusVal = model.ObjectivePaused
	}
	if !freezeOK {
		reasons = append(reasons, "unrecognized freeze-mode "+*freeze)
		freezeVal = model.FreezeSafe
		statusVal = model.ObjectivePaused
	}
	if !statusOK {
		reasons = append(reasons, "unrecognized status "+*status)
		statusVal = model.ObjectivePaused
	}
	softTokens := int64(0)
	if soft.ok {
		softTokens = soft.i64
	}
	hardTokens := int64(0)
	if hard.ok {
		hardTokens = hard.i64
	}
	priorityVal := 0
	if priority.ok {
		priorityVal = priority.n
	}
	var numNotes []string
	numNotes = append(numNotes, soft.bad...)
	numNotes = append(numNotes, hard.bad...)
	numNotes = append(numNotes, priority.bad...)
	o := model.Objective{
		ID: *id, Project: *project, Title: titleVal, HardRules: rules,
		Acceptance: model.Acceptance{Commands: acceptance, Checklist: checks},
		Budget:     model.Budget{SoftTokens: softTokens, HardTokens: hardTokens},
		Priority:   priorityVal, Mode: modeVal, FreezeMode: freezeVal,
		Origin: origin, Status: statusVal, IntegrationBranch: *branch,
		Channel: *channel, Model: *modelName, Review: *objReview, Events: *eventsMode,
	}
	if o.ID == "" {
		gen, err := newID("o")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		o.ID = gen
	}
	if o.IntegrationBranch == "" {
		o.IntegrationBranch = "cardex/" + o.ID + "/main"
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	profileName := *profile
	if explicitProfile {
		// Only an explicit --profile interprets "clear" as a sentinel.
		profileName, err = objectiveProfileName(db.Home(), *profile)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	err = db.WithTx(context.Background(), func(ctx context.Context) error {
		if err := db.CreateObjective(ctx, &o); err != nil {
			return err
		}
		if explicitProfile || useWorkflow {
			if err := db.SetObjectiveProfile(ctx, o.ID, profileName); err != nil {
				return err
			}
		}
		if strictBudget {
			if err := db.ConfigureStrictAttemptBudget(ctx, o.ID, model.StrictAttemptBudget{AttemptTokens: *attemptBudget, ObjectiveTokens: *objectiveBudget}); err != nil {
				return err
			}
		}
		if len(reasons) == 0 {
			return nil
		}
		q := model.Question{
			Objective: o.ID,
			Kind:      model.QuestionCustom,
			Text:      strings.Join(reasons, "; "),
		}
		if objectiveQuestionWrite != nil {
			if err := objectiveQuestionWrite(ctx, db, &q); err != nil {
				return err
			}
		}
		return db.CreateQuestion(ctx, &q)
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	line := o.ID + "\t" + o.Title
	if o.Origin != "" {
		line += "\t" + o.Origin
	}
	return finishSoft(stdout, stderr, asJSON, numNotes, o, line)
}

func objectiveList(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("objective list", "list stored objectives, optionally for one project", "--project --status --json", stdout, stderr)
	project := fs.String("project", "", "project id")
	status := fs.String("status", "", "only objectives with this status: active, paused, done_candidate, done, or canceled")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	var statusFilter model.ObjectiveStatus
	if flagSeen(fs, "status") {
		parsed, ok := normalizeObjectiveStatus(*status)
		if !ok || strings.TrimSpace(*status) == "" {
			fmt.Fprintf(stderr, "unrecognized status %s\n", *status)
			return 2
		}
		statusFilter = parsed
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	items, err := db.ListObjectives(context.Background(), *project)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if statusFilter != "" {
		filtered := items[:0]
		for _, item := range items {
			if item.Status == statusFilter {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	if asJSON {
		return writeJSON(stdout, items)
	}
	for _, o := range items {
		fmt.Fprintf(stdout, "%s\t%s\n", o.ID, o.Title)
	}
	return 0
}

func objectiveShow(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("objective show", "show one stored objective, including its origin", "<id> --origin --json --brief", stdout, stderr)
	brief := fs.Bool("brief", false, "card counts by status, plus one line each for needs_input and failed cards")
	acceptOrigin(fs)
	if code, ok := parseSet(fs, hoistFlags(fs, args)); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "objective show <id>")
		return 2
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	o, err := db.GetObjective(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if origin := readOrigin(fs); origin != "" {
		if cards, err := db.ListCardWaitStates(ctx, o.ID); err == nil {
			ids := make([]string, 0, len(cards))
			for _, card := range cards {
				ids = append(ids, card.ID)
			}
			noteReads(db, origin, "objective-show", ids)
		}
	}
	if *brief {
		cards, err := db.ListCards(ctx, o.ID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		view := buildObjectiveBrief(o.ID, cards)
		failedNormalizers := make(map[string][]string)
		for _, card := range cards {
			if card.Kind == model.KindNormalize && card.Status == model.CardFailed && len(card.Deps) > 0 {
				failedNormalizers[card.Deps[0]] = append(failedNormalizers[card.Deps[0]], card.ID)
			}
		}
		for i := range view.Blocked {
			card := &view.Blocked[i]
			if card.Reason != "" && !loop.IsNormalizationFailureWait(card.Reason) {
				continue
			}
			reason, err := objectiveFallbackReason(ctx, db, *card, failedNormalizers[card.ID])
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if reason != "" && (card.Reason == "" || strings.HasPrefix(reason, "normalize ")) {
				card.Reason = reason
			}
		}
		return emitObjectiveBrief(stdout, asJSON, view)
	}
	line := o.ID + "\t" + o.Title
	if o.Origin != "" {
		line += "\t" + o.Origin
	}
	return emit(stdout, asJSON, o, line)
}

func cmdCard(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, cardGroupUsage) {
		return 0
	}
	switch args[0] {
	case "add":
		return cardAdd(home, asJSON, args[1:], stdout, stderr)
	case "import":
		return cardImport(home, asJSON, args[1:], stdout, stderr)
	case "list":
		return cardList(home, asJSON, args[1:], stdout, stderr)
	case "show":
		return cardShow(home, asJSON, args[1:], stdout, stderr)
	case "usage":
		return budgetReport(home, args[1:], false, stdout, stderr)
	case "update":
		return cardUpdate(home, asJSON, args[1:], stdout, stderr)
	case "cancel", "retry", "pause", "resume", "revive":
		return cardTransition(home, asJSON, args[0], args[1:], stdout, stderr)
	case "absorb":
		return cardAbsorb(home, asJSON, args[1:], stdout, stderr)
	case "recover":
		return cardRecover(home, asJSON, args[1:], stdout, stderr)
	case "merged":
		return cardMerged(home, asJSON, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown card verb %q\n", args[0])
		return 2
	}
}

func cardAdd(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("card add", "create a card. origin comes from --origin, or from CARDEX_ORIGIN when the flag is absent", "--json", stdout, stderr)
	id := fs.String("id", "", "card id")
	objective := fs.String("objective", "", "objective id")
	node := fs.String("node", "", "design node id")
	kind := fs.String("kind", string(model.KindDev), "card kind")
	title := fs.String("title", "", "title")
	body := fs.String("body", "", "body")
	tier := fs.String("tier", "", "tier")
	var requires, deps, acceptance, claims stringsFlag
	fs.Var(&requires, "require", "capability")
	fs.Var(&deps, "dep", "dependency card id")
	strictDeps := fs.Bool("strict-deps", false, "execution dependencies must be done or merged; depend on the merged subject, not a review card. The first review/repair/rebase/normalize dependency remains the subject or source. Unclassified cards use the kind default. Upgrade all schedulers and hosts before enabling")
	fs.Var(&acceptance, "acceptance", "acceptance command")
	fs.Var(&claims, "claim", "path or path=symbol")
	base := fs.String("base", "", "base commit")
	sandboxMode := fs.String("sandbox", "", "on or off; empty inherits the project default (on unless the project says off); fixed once the card exists")
	cardReview := fs.String("review", "", "review mode after a passed dev card: auto, off, check, review; empty inherits objective then project")
	strict := fs.Bool("strict-comparison", false, "run a standalone research comparison with no channel/model fallback")
	singleShotDuration := fs.Duration("single-shot-duration", 0, "wall-clock limit for one standalone manual spike with no retry or fallback")
	compareChannel := fs.String("channel", "", "explicit channel pin for this card")
	compareModel := fs.String("model", "", "explicit model pin for this card")
	speedFlag := fs.String("speed", "", "dispatch speed: fast")
	status := fs.String("status", string(model.CardReady), "status")
	originFlag := fs.String("origin", "", "origin session kind:id; a present flag wins over CARDEX_ORIGIN")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if refuseManagedCardWrite(stderr) {
		return 2
	}
	_ = originFlag
	origin := resolvedOrigin(args)
	if flagSeen(fs, "speed") && *strict {
		fmt.Fprintln(stderr, "--strict-comparison cannot be combined with --speed")
		return 2
	}
	speedVal := ""
	if flagSeen(fs, "speed") {
		normalized, err := model.NormalizeSpeed(*speedFlag)
		if err != nil || normalized == "" {
			fmt.Fprintln(stderr, "--speed requires fast")
			return 2
		}
		speedVal = normalized
	}
	if *objective == "" {
		fmt.Fprintln(stderr, "--objective is required")
		return 2
	}
	singleShot := flagSeen(fs, "single-shot-duration")
	if singleShot && (*strict || *singleShotDuration <= 0 || !flagSeen(fs, "kind") || *kind != string(model.KindSpike)) {
		fmt.Fprintln(stderr, "--single-shot-duration requires a positive duration and --kind spike; it cannot be combined with --strict-comparison")
		return 2
	}
	if slices.Contains(requires, model.RequireStrictComparison) {
		fmt.Fprintln(stderr, "use --strict-comparison --channel ID --model ID together for strict comparisons")
		return 2
	}
	if singleShot && (strings.TrimSpace(*compareChannel) == "" || strings.TrimSpace(*compareModel) == "") {
		fmt.Fprintln(stderr, "--single-shot-duration requires --channel and --model")
		return 2
	}
	if singleShot && speedVal != "" {
		fmt.Fprintln(stderr, "--single-shot-duration cannot be combined with --speed")
		return 2
	}
	if *strict {
		if !flagSeen(fs, "kind") {
			*kind = string(model.KindResearch)
		}
		if strings.TrimSpace(*compareChannel) == "" || strings.TrimSpace(*compareModel) == "" ||
			*node != "" || *kind != string(model.KindResearch) || len(requires) != 0 || *sandboxMode == "off" ||
			strings.TrimSpace(*body) == "" || len(*body) > model.ComparisonMaxQuestion || strings.ContainsRune(*body, '\x00') || len(acceptance) != 0 {
			fmt.Fprintln(stderr, "strict comparison requires --channel and --model and a bounded --body, standalone research, and no other capabilities, acceptance, or sandbox bypass")
			return 2
		}
		requires = append(requires, model.RequireStrictComparison)
	}
	kindVal, kindOK := normalizeKind(*kind)
	tierVal, tierOK := normalizeTier(*tier)
	statusVal, statusOK := normalizeStatus(*status)
	titleVal := *title
	var reasons []string
	if titleVal == "" {
		titleVal = "(needs input)"
		statusVal = model.CardNeedsInput
		reasons = append(reasons, "missing title")
	}
	if !kindOK {
		reasons = append(reasons, "kind "+*kind)
		statusVal = model.CardNeedsInput
	}
	if !tierOK {
		reasons = append(reasons, "tier "+*tier)
		statusVal = model.CardNeedsInput
	}
	if !statusOK {
		reasons = append(reasons, "status "+*status)
		statusVal = model.CardNeedsInput
	}
	if err := model.ValidateAcceptance(acceptance); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	c := model.Card{
		ID: *id, Objective: *objective, Node: *node, Kind: kindVal,
		Title: titleVal, Body: *body, Tier: tierVal, Requires: requires,
		Deps: deps, StrictDeps: *strictDeps, Acceptance: acceptance, Base: *base, Status: statusVal,
		WaitReason: strings.Join(reasons, "; "), Sandbox: *sandboxMode, Review: *cardReview,
		Channel: strings.TrimSpace(*compareChannel), Model: strings.TrimSpace(*compareModel),
	}
	if !*strict && (c.Channel != "" || c.Model != "") {
		c.ManualChannel, c.ManualModel = c.Channel, c.Model
	}
	if c.ID == "" {
		gen, err := newID("c")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		c.ID = gen
	}
	for _, raw := range claims {
		path, symbol, _ := stringsCut(raw, "=")
		if path == "" {
			continue
		}
		c.Claims = append(c.Claims, model.Claim{Card: c.ID, Path: path, Symbol: symbol})
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	if err := reviewAddCheck(ctx, db, c, stderr); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		var err error
		if singleShot {
			err = db.CreateSingleShotCard(ctx, &c, *singleShotDuration)
		} else {
			err = db.CreateCard(ctx, &c)
		}
		if err != nil {
			return err
		}
		if speedVal != "" {
			if err := db.SetCardSpeed(ctx, c.ID, speedVal); err != nil {
				return err
			}
			c.Speed = speedVal
		}
		return saveCardOrigin(ctx, db, c.ID, origin)
	}); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	line := c.ID + "\t" + c.Title
	if origin != "" {
		line += "\t" + origin
	}
	return emit(stdout, asJSON, cardView{Card: c, Origin: origin}, line)
}

// reviewAddCheck warns when an rv- review has no stored subject, and rejects
// every non-empty --dep that names no stored card. A blank --dep does not hide
// a later one. It does not change the card record.
func reviewAddCheck(ctx context.Context, db *store.Store, card model.Card, stderr io.Writer) error {
	if card.Kind != model.KindReview {
		return nil
	}
	for _, dep := range card.Deps {
		dep = strings.TrimSpace(dep)
		if dep == "" {
			continue
		}
		if _, err := db.GetCard(ctx, dep); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("review dependency %s does not exist", dep)
			}
			return err
		}
	}
	id, explicit := model.ReviewSubject(card)
	if explicit || id == card.ID {
		return nil
	}
	_, err := db.GetCard(ctx, id)
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		fmt.Fprintf(stderr, "review %s: card %s does not exist; this review will be treated as a standalone review. Pass --dep to name the card under review.\n", card.ID, id)
		return nil
	}
	return err
}

func cardUpdateAllowed(status model.CardStatus) bool {
	switch status {
	case model.CardReady, model.CardWaiting, model.CardPaused, model.CardNeedsInput, model.CardFailed:
		return true
	default:
		return false
	}
}

func cardUpdate(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("card update", "change channel, model, acceptance, tier, title, body, or speed on a stored card that is not in flight", "<id> --channel --model --clear-pin --acceptance --clear-acceptance --tier --title --body --speed --json", stdout, stderr)
	channel := fs.String("channel", "", "explicit channel pin for this card")
	modelName := fs.String("model", "", "explicit model pin for this card")
	clearPin := fs.Bool("clear-pin", false, "clear the card channel and model and restore automatic routing")
	var acceptance stringsFlag
	fs.Var(&acceptance, "acceptance", "replace card acceptance commands; repeat for multiple")
	clearAcceptance := fs.Bool("clear-acceptance", false, "clear card acceptance commands")
	tier := fs.String("tier", "", "tier T1, T2, or T3")
	title := fs.String("title", "", "title")
	body := fs.String("body", "", "body")
	speedFlag := fs.String("speed", "", "dispatch speed: fast or clear")
	if code, ok := parseSet(fs, hoistFlags(fs, args)); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "card update <id>")
		return 2
	}
	if refuseManagedCardWrite(stderr) {
		return 2
	}
	pinChange := flagSeen(fs, "channel") || flagSeen(fs, "model") || *clearPin
	acceptanceChange := flagSeen(fs, "acceptance") || *clearAcceptance
	if *clearPin && (flagSeen(fs, "channel") || flagSeen(fs, "model")) {
		fmt.Fprintln(stderr, "--clear-pin cannot be combined with --channel or --model")
		return 2
	}
	if *clearAcceptance && flagSeen(fs, "acceptance") {
		fmt.Fprintln(stderr, "--clear-acceptance cannot be combined with --acceptance")
		return 2
	}
	if flagSeen(fs, "acceptance") {
		if err := model.ValidateAcceptance(acceptance); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	var speedValue *string
	if flagSeen(fs, "speed") {
		raw := strings.TrimSpace(*speedFlag)
		switch {
		case strings.EqualFold(raw, "clear"):
			cleared := ""
			speedValue = &cleared
		default:
			normalized, err := model.NormalizeSpeed(raw)
			if err != nil || normalized == "" {
				fmt.Fprintln(stderr, "--speed requires fast or clear")
				return 2
			}
			speedValue = &normalized
		}
	}
	if !pinChange && !acceptanceChange && !flagSeen(fs, "tier") && !flagSeen(fs, "title") && !flagSeen(fs, "body") && speedValue == nil {
		fmt.Fprintln(stderr, "card update requires at least one of --channel, --model, --clear-pin, --acceptance, --clear-acceptance, --tier, --title, --body, or --speed")
		return 2
	}
	var tierVal model.Tier
	if flagSeen(fs, "tier") {
		var ok bool
		tierVal, ok = normalizeTier(*tier)
		if !ok {
			fmt.Fprintf(stderr, "unrecognized tier %s\n", *tier)
			return 2
		}
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	var c model.Card
	err = db.WithWriteTx(context.Background(), func(ctx context.Context) error {
		var err error
		c, err = db.GetCard(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		if !cardUpdateAllowed(c.Status) {
			return fmt.Errorf("card %s is %s; card update is allowed only for ready, waiting, paused, needs_input, or failed cards", c.ID, c.Status)
		}
		if speedValue != nil && c.StrictComparison() {
			return errSpeedOnStrict
		}
		if speedValue != nil {
			shot, err := db.SingleShot(ctx, c.ID)
			if err != nil {
				return err
			}
			if shot.Enabled() {
				return errSingleShotSpeed
			}
		}
		changed := map[string]any{}
		if *clearPin {
			c.Channel, c.Model = "", ""
			c.ManualChannel, c.ManualModel = "", ""
			changed["channel"] = ""
			changed["model"] = ""
			changed["clear_pin"] = true
		} else {
			if flagSeen(fs, "channel") {
				c.Channel = strings.TrimSpace(*channel)
				changed["channel"] = c.Channel
			}
			if flagSeen(fs, "model") {
				c.Model = strings.TrimSpace(*modelName)
				changed["model"] = c.Model
			}
			if pinChange {
				c.ManualChannel, c.ManualModel = c.Channel, c.Model
			}
		}
		if *clearAcceptance {
			c.Acceptance = []string{}
			changed["acceptance"] = c.Acceptance
			changed["clear_acceptance"] = true
		} else if flagSeen(fs, "acceptance") {
			c.Acceptance = append([]string{}, acceptance...)
			changed["acceptance"] = c.Acceptance
		}
		if flagSeen(fs, "tier") {
			c.Tier = tierVal
			changed["tier"] = string(c.Tier)
		}
		if flagSeen(fs, "title") {
			c.Title = *title
			changed["title"] = c.Title
		}
		if flagSeen(fs, "body") {
			c.Body = *body
			changed["body"] = c.Body
		}
		if err := db.UpdateCard(ctx, &c); err != nil {
			return err
		}
		if pinChange {
			if err := db.SetManualPin(ctx, &c); err != nil {
				return err
			}
		}
		if speedValue != nil {
			if err := db.SetCardSpeed(ctx, c.ID, *speedValue); err != nil {
				return err
			}
			c.Speed = *speedValue
			changed["speed"] = *speedValue
		}
		raw, err := json.Marshal(changed)
		if err != nil {
			return err
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:" + c.ID,
			Type:   "card_updated",
			Data:   raw,
			TS:     time.Now().UTC(),
		}); err != nil {
			return err
		}
		c, err = db.GetCard(ctx, c.ID)
		return err
	})
	if err != nil {
		if errors.Is(err, errSpeedOnStrict) || errors.Is(err, errSingleShotSpeed) {
			fmt.Fprintln(stderr, err.Error())
			return 2
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	origin, err := loadCardOrigin(context.Background(), db, c.ID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	line := c.ID + "\t" + c.Title
	if origin != "" {
		line += "\t" + origin
	}
	return emit(stdout, asJSON, cardView{Card: c, Origin: origin}, line)
}

func cardList(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("card list", "list stored cards, optionally for one objective", "--objective --changed-since <RFC3339> --fields <name> --origin --json", stdout, stderr)
	objective := fs.String("objective", "", "objective id")
	changedSince := fs.String("changed-since", "", "RFC3339 time; list cards created or with a status or attempt change after it")
	var fieldFlags stringsFlag
	fs.Var(&fieldFlags, "fields", "card fields to print, comma-separated: "+strings.Join(cardListFields(), ","))
	acceptOrigin(fs)
	if code, ok := parseSet(fs, hoistFlags(fs, args)); !ok {
		return code
	}
	var since *time.Time
	if flagSeen(fs, "changed-since") {
		parsed, err := parseChangedSince(*changedSince)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		since = &parsed
	}
	var fields []string
	if len(fieldFlags) > 0 {
		parsed, err := parseCardFields(fieldFlags)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		fields = parsed
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	var items []model.Card
	if since == nil {
		items, err = db.ListCards(ctx, *objective)
	} else {
		items, err = db.ListCardsChangedSince(ctx, *objective, *since)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if origin := readOrigin(fs); origin != "" {
		ids := make([]string, 0, len(items))
		for _, card := range items {
			ids = append(ids, card.ID)
		}
		noteReads(db, origin, "card-list", ids)
	}
	if len(fields) > 0 {
		if asJSON {
			return writeJSON(stdout, projectCards(items, fields))
		}
		fmt.Fprint(stdout, formatCardFields(items, fields))
		return 0
	}
	if asJSON {
		return writeJSON(stdout, items)
	}
	for _, c := range items {
		fmt.Fprintf(stdout, "%s\t%s\n", c.ID, c.Title)
	}
	return 0
}

func cardShow(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("card show", "show one stored card, including the origin recorded for it", "<id> --origin --json --brief --claims --attempts all --summary --review-progress\n  <id> --retry-handoff-preview --json\n  <id>... --receipt --json\n  <id>... --receipt --evidence --json", stdout, stderr)
	brief := fs.Bool("brief", false, "short status: id, objective, status, wait reason, tier, rework count, current attempt, latest event, pending question, commit")
	showClaims := fs.Bool("claims", false, "with --brief, include the claim list; the default brief prints claims_count only")
	attemptsMode := fs.String("attempts", "", "with --brief, pass all to list every attempt; the default brief keeps the latest 3")
	acceptOrigin(fs)
	summaryOnly := fs.Bool("summary", false, "print only the structured result summary")
	reviewOnly := fs.Bool("review-progress", false, "print only the current review projection")
	receipt := fs.Bool("receipt", false, "print compact JSON receipts in input order")
	evidence := fs.Bool("evidence", false, "with --receipt, add the newest attempt, candidate, acceptance, verify result, review freshness, and attention")
	retryPreview := fs.Bool("retry-handoff-preview", false, "read-only re-dispatch summary; does not write tasks, events, card state, or the next prompt")
	if code, ok := parseSet(fs, hoistFlags(fs, args)); !ok {
		return code
	}
	if *retryPreview {
		if !asJSON || fs.NArg() != 1 || *brief || *summaryOnly || *reviewOnly || *receipt || *evidence || *showClaims || *attemptsMode != "" {
			fmt.Fprintln(stderr, "card show <id> --retry-handoff-preview --json")
			return 2
		}
		return showRetryHandoffPreview(home, fs.Arg(0), stdout, stderr)
	}
	if *receipt {
		if !asJSON || fs.NArg() == 0 || *brief || *summaryOnly || *reviewOnly || *showClaims || *attemptsMode != "" {
			fmt.Fprintln(stderr, "card show <id>... --receipt --json (without other output selectors)")
			return 2
		}
		return showCardReceipts(home, fs.Args(), *evidence, stdout, stderr)
	}
	if *evidence {
		fmt.Fprintln(stderr, "card show <id>... --receipt --evidence --json")
		return 2
	}
	if *brief && *summaryOnly {
		fmt.Fprintln(stderr, "--brief and --summary select different output formats")
		return 2
	}
	if *reviewOnly && (*brief || *summaryOnly || *showClaims || *attemptsMode != "") {
		fmt.Fprintln(stderr, "--review-progress is a distinct output format")
		return 2
	}
	allAttempts, err := parseAttemptsMode(*attemptsMode)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "card show <id>")
		return 2
	}
	dir, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	db, err := store.Open(filepath.Join(dir, "cardex.db"))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.GetCard(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	noteReads(db, readOrigin(fs), "card-show", []string{c.ID})
	if *reviewOnly {
		progress, err := db.ReviewProgress(ctx, c.ID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return emit(stdout, asJSON, progress, progress.Line())
	}
	if *brief || *summaryOnly {
		attempts, err := db.ListAttempts(ctx, c.ID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if *summaryOnly {
			sum, ok, err := latestSummary(dir, attempts)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if !ok {
				fmt.Fprintf(stderr, "no summary for %s\n", c.ID)
				return 1
			}
			if asJSON {
				return writeJSON(stdout, sum)
			}
			fmt.Fprint(stdout, harvest.FormatSummary(sum))
			return 0
		}
		events, err := db.ListEvents(ctx, "card:"+c.ID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		question, err := pendingBriefQuestion(ctx, db, c.ID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		view := buildCardBrief(c, attempts, events, question, *showClaims, allAttempts)
		view.DependencyBlocker, err = strictDependencyBlocker(ctx, db, c)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return emitCardBrief(stdout, asJSON, view)
	}
	var view struct {
		cardView
		ReviewProgress store.ReviewProgress `json:"review_progress"`
	}
	err = db.WithTx(ctx, func(ctx context.Context) error {
		var err error
		c, err = db.GetCard(ctx, c.ID)
		if err != nil {
			return err
		}
		view.Card = c
		view.DependencyBlocker, err = strictDependencyBlocker(ctx, db, c)
		if err != nil {
			return err
		}
		view.Origin, err = loadCardOrigin(ctx, db, c.ID)
		if err != nil || !asJSON {
			return err
		}
		view.History, err = cardShowHistory(ctx, db, c.ID)
		if err != nil {
			return err
		}
		view.Attempts, err = cardShowAttempts(ctx, db, dir, c.ID)
		if err != nil {
			return err
		}
		view.ReviewProgress, err = db.ReviewProgress(ctx, c.ID)
		return err
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	line := c.ID + "\t" + c.Title
	if c.Speed != "" {
		line += "\tspeed=" + c.Speed
	}
	if view.Origin != "" {
		line += "\t" + view.Origin
	}
	if useColor(stdout, asJSON) {
		line += "\t" + colorStatus(string(c.Status))
	}
	if view.DependencyBlocker != "" {
		line += "\t" + view.DependencyBlocker
	}
	return emit(stdout, asJSON, view, line)
}

// A dependency is a potential dispatch blocker only while the card is queued
// or waiting. Don't report a strict prerequisite on a closed or active card.
func strictDependencyBlocker(ctx context.Context, db *store.Store, c model.Card) (string, error) {
	if !c.StrictDeps || (c.Status != model.CardReady && c.Status != model.CardWaiting) {
		return "", nil
	}
	reason, err := db.ExecutionDependencyBlocker(ctx, c)
	return clipBriefText(reason), err
}

type cardHistoryItem struct {
	TS   string          `json:"ts"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type cardAttemptView struct {
	ID       string   `json:"id"`
	Evidence []string `json:"evidence"`
}

func latestSummary(home string, attempts []model.Attempt) (harvest.Summary, bool, error) {
	best := -1
	var bestPath string
	for i, attempt := range attempts {
		if !cardSafeID(attempt.ID) {
			continue
		}
		path := harvest.SummaryPath(home, attempt)
		_, err := os.Stat(path)
		if os.IsNotExist(err) {
			// Earlier versions always wrote summaries under home.
			path = filepath.Join(home, "attempts", attempt.ID, "summary.json")
			_, err = os.Stat(path)
		}
		if err != nil {
			continue
		}
		if best < 0 || attempt.Index > attempts[best].Index || (attempt.Index == attempts[best].Index && attempt.EndedAt.After(attempts[best].EndedAt)) {
			best = i
			bestPath = path
		}
	}
	if best < 0 {
		return harvest.Summary{}, false, nil
	}
	sum, err := harvest.LoadSummary(bestPath)
	if err != nil {
		return harvest.Summary{}, false, err
	}
	return sum, true, nil
}

func cardShowHistory(ctx context.Context, db *store.Store, id string) ([]cardHistoryItem, error) {
	events, err := db.ListEvents(ctx, "card:"+id)
	if err != nil {
		return nil, err
	}
	out := []cardHistoryItem{}
	for _, event := range events {
		if event.Type != "review_verdict" && event.Type != "rework" {
			continue
		}
		ts := ""
		if !event.TS.IsZero() {
			ts = event.TS.UTC().Format(time.RFC3339Nano)
		}
		out = append(out, cardHistoryItem{TS: ts, Type: event.Type, Data: cardEventData(event.Data)})
	}
	return out, nil
}

func cardShowAttempts(ctx context.Context, db *store.Store, home, cardID string) ([]cardAttemptView, error) {
	attempts, err := db.ListAttempts(ctx, cardID)
	if err != nil {
		return nil, err
	}
	out := []cardAttemptView{}
	for _, attempt := range attempts {
		out = append(out, cardAttemptView{
			ID:       attempt.ID,
			Evidence: roots.EvidenceRefs(home, attempt.ID, attempt.PromptPath),
		})
	}
	return out, nil
}

func cardSafeID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\\`)
}

func cardEventData(data json.RawMessage) json.RawMessage {
	if len(data) == 0 {
		return json.RawMessage(`{}`)
	}
	if json.Valid(data) {
		return data
	}
	encoded, err := json.Marshal(string(data))
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return encoded
}

func emit(stdout io.Writer, asJSON bool, v any, line string) int {
	if asJSON {
		return writeJSON(stdout, v)
	}
	fmt.Fprintln(stdout, line)
	return 0
}

func normalizeKind(raw string) (model.CardKind, bool) {
	if raw == "" {
		return model.KindDev, true
	}
	folded := strings.ToLower(raw)
	for _, k := range model.AllCardKinds() {
		if string(k) == folded {
			return k, true
		}
	}
	return model.KindDev, false
}

func normalizeTier(raw string) (model.Tier, bool) {
	switch strings.ToLower(raw) {
	case "":
		return model.TierNone, true
	case "t1":
		return model.TierT1, true
	case "t2":
		return model.TierT2, true
	case "t3":
		return model.TierT3, true
	default:
		return model.TierNone, false
	}
}

func normalizeObjectiveMode(raw string) (model.ObjectiveMode, bool) {
	if raw == "" {
		return model.ModeAuto, true
	}
	folded := strings.ToLower(raw)
	for _, m := range model.AllObjectiveModes() {
		if string(m) == folded {
			return m, true
		}
	}
	return model.ModeAuto, false
}

func normalizeFreezeMode(raw string) (model.FreezeMode, bool) {
	if raw == "" {
		return model.FreezeSafe, true
	}
	folded := strings.ToLower(raw)
	for _, m := range model.AllFreezeModes() {
		if string(m) == folded {
			return m, true
		}
	}
	return model.FreezeSafe, false
}

func normalizeObjectiveStatus(raw string) (model.ObjectiveStatus, bool) {
	if raw == "" {
		return model.ObjectiveActive, true
	}
	folded := strings.ToLower(raw)
	for _, s := range model.AllObjectiveStatuses() {
		if string(s) == folded {
			return s, true
		}
	}
	return model.ObjectivePaused, false
}

func normalizeStatus(raw string) (model.CardStatus, bool) {
	if raw == "" {
		return model.CardReady, true
	}
	folded := strings.ToLower(raw)
	for _, s := range model.AllCardStatuses() {
		if strings.ToLower(string(s)) == folded {
			return s, true
		}
	}
	return model.CardNeedsInput, false
}

func stringsCut(s, sep string) (string, string, bool) {
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i:i+len(sep)] == sep {
			return s[:i], s[i+len(sep):], true
		}
	}
	return s, "", false
}
