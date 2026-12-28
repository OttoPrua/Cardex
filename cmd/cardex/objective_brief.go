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
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

const objectiveResumeLimit = 3
const objectivePendingMergedLimit = 10

type objectiveResumeView struct {
	ID               string                  `json:"id"`
	Title            string                  `json:"title"`
	Project          string                  `json:"project"`
	Status           model.ObjectiveStatus   `json:"status"`
	Phase            string                  `json:"phase"`
	Scope            []objectiveResumeNode   `json:"approved_scope"`
	ScopeTotal       int                     `json:"approved_scope_total"`
	Pending          []objectiveResumeAnswer `json:"pending_approvals"`
	PendingTotal     int                     `json:"pending_approvals_total"`
	Recent           []objectiveResumeAnswer `json:"recent_decisions"`
	DecisionTotal    int                     `json:"decisions_total"`
	UndatedDecisions int                     `json:"undated_decisions"`
	NodeTree         *[]objectiveBriefNode   `json:"node_tree,omitempty"`
}

type objectiveResumeNode struct {
	ID    string      `json:"id"`
	Layer model.Layer `json:"layer"`
	Doc   string      `json:"doc,omitempty"`
}

type objectiveResumeAnswer struct {
	ID     string             `json:"id"`
	Scope  string             `json:"scope,omitempty"`
	Kind   model.QuestionKind `json:"kind"`
	Text   string             `json:"text"`
	Answer string             `json:"answer,omitempty"`
}

type objectivePendingView struct {
	ID                    string                     `json:"id"`
	Title                 string                     `json:"title"`
	Project               string                     `json:"project"`
	Status                model.ObjectiveStatus      `json:"status"`
	PendingQuestions      []objectivePendingQuestion `json:"pending_questions"`
	PendingQuestionsTotal int                        `json:"pending_questions_total"`
	BlockedCards          []objectivePendingCard     `json:"blocked_cards"`
	BlockedCardsTotal     int                        `json:"blocked_cards_total"`
	RecentMerged          []objectivePendingCard     `json:"recent_merged"`
	RecentMergedTotal     int                        `json:"recent_merged_total"`
}

type objectivePendingQuestion struct {
	ID      string             `json:"id"`
	Scope   string             `json:"scope,omitempty"`
	Kind    model.QuestionKind `json:"kind"`
	Text    string             `json:"text"`
	Options []string           `json:"options"`
}

type objectivePendingCard struct {
	ID         string           `json:"id"`
	Title      string           `json:"title"`
	Kind       model.CardKind   `json:"kind"`
	Status     model.CardStatus `json:"status"`
	Summary    string           `json:"summary,omitempty"`
	WaitReason string           `json:"wait_reason,omitempty"`
}

func objectiveResumeBrief(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("objective brief", "recover the current objective in one screen", "<id> [--pending | --node-tree] --json", stdout, stderr)
	pending := fs.Bool("pending", false, "list unanswered questions with options, failed and needs_input cards, and recent merges")
	nodeTree := fs.Bool("node-tree", false, "include the design node tree and current blockers")
	if code, ok := parseSet(fs, hoistFlags(fs, args)); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "objective brief <id> [--pending]")
		return 2
	}
	if *pending && *nodeTree {
		fmt.Fprintln(stderr, "--pending and --node-tree select different output formats")
		return 2
	}
	if *pending {
		return objectivePendingBrief(home, asJSON, fs.Arg(0), stdout, stderr)
	}
	var view objectiveResumeView
	read := func(db *store.Store) error {
		return db.WithTx(context.Background(), func(ctx context.Context) error {
			o, err := db.GetObjective(ctx, fs.Arg(0))
			if err != nil {
				return err
			}
			nodes, err := db.ListNodes(ctx, o.ID)
			if err != nil {
				return err
			}
			var cards []model.Card
			if *nodeTree {
				cards, err = db.ListCards(ctx, o.ID)
			} else {
				cards, err = db.ListCardWaitStates(ctx, o.ID)
			}
			if err != nil {
				return err
			}
			qs, err := db.ListQuestions(ctx, o.ID)
			if err != nil {
				return err
			}
			events, err := db.ListEvents(ctx, "objective:"+o.ID)
			if err != nil {
				return err
			}
			var visible []model.Question
			for _, q := range qs {
				projected := loop.PresentManualQuestion(ctx, db, q)
				if projected.Kind == model.QuestionManualIntegration &&
					(projected.Answer == model.OptionalManualHeld || projected.Answer == model.OptionalManualRetired) {
					continue
				}
				visible = append(visible, projected)
			}
			view = buildObjectiveResume(o, nodes, cards, visible, events)
			if *nodeTree {
				tree, err := loadObjectiveNodeTree(ctx, db, o, nodes, cards, visible)
				if err != nil {
					return err
				}
				view.NodeTree = &tree
			}
			return nil
		})
	}
	var err error
	if *nodeTree {
		dir, pathErr := homePath(home)
		if pathErr == nil {
			pathErr = homeguard.Check(dir)
		}
		if pathErr != nil {
			err = pathErr
		} else {
			var readErr error
			err = store.Inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) { readErr = read(db) })
			if err == nil {
				err = readErr
			}
		}
	} else {
		db, openErr := openStore(home)
		err = openErr
		if err == nil {
			defer db.Close()
			err = read(db)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, view)
	}
	fmt.Fprintf(stdout, "%s\t%s\nproject\t%s\nphase\t%s\t(status: %s)\n", view.ID, view.Title, view.Project, view.Phase, view.Status)
	fmt.Fprintf(stdout, "approved scope (frozen)\t%d\n", view.ScopeTotal)
	for _, n := range view.Scope {
		fmt.Fprintf(stdout, "  %s\t%s\t%s\n", n.ID, n.Layer, n.Doc)
	}
	fmt.Fprintf(stdout, "pending approvals\t%d\n", view.PendingTotal)
	for _, q := range view.Pending {
		fmt.Fprintf(stdout, "  %s\t%s\t%s\t%s\n", q.ID, q.Kind, q.Scope, q.Text)
	}
	fmt.Fprintf(stdout, "recent decisions\t%d dated / %d total\n", view.DecisionTotal-view.UndatedDecisions, view.DecisionTotal)
	for _, q := range view.Recent {
		fmt.Fprintf(stdout, "  %s\t%s → %s\n", q.ID, q.Text, q.Answer)
	}
	if view.NodeTree != nil {
		printObjectiveNodeTree(stdout, *view.NodeTree)
	}
	return 0
}

func buildObjectiveResume(o model.Objective, nodes []model.DesignNode, cards []model.Card, qs []model.Question, events []model.Event) objectiveResumeView {
	v := objectiveResumeView{
		ID: clipBriefText(o.ID), Title: clipBriefText(o.Title), Project: clipBriefText(o.Project), Status: o.Status,
		Phase: string(o.Status), Scope: []objectiveResumeNode{}, Pending: []objectiveResumeAnswer{}, Recent: []objectiveResumeAnswer{},
	}
	frozen := 0
	for _, n := range nodes {
		if n.Status != model.NodeFrozen {
			continue
		}
		frozen++
		if len(v.Scope) < objectiveResumeLimit {
			v.Scope = append(v.Scope, objectiveResumeNode{clipBriefText(n.ID), n.Layer, clipBriefText(n.DocPath)})
		}
	}
	v.ScopeTotal = frozen
	answered := make(map[string]objectiveResumeAnswer)
	for _, q := range qs {
		row := objectiveResumeAnswer{clipBriefText(q.ID), clipBriefText(q.Scope), q.Kind, clipBriefText(q.Text), clipBriefText(q.Answer)}
		if strings.TrimSpace(q.Answer) == "" {
			v.PendingTotal++
			if len(v.Pending) < objectiveResumeLimit {
				v.Pending = append(v.Pending, row)
			}
		} else {
			answered[q.ID] = row
		}
	}
	v.DecisionTotal = len(answered)
	decided := make(map[string]bool)
	slices.SortFunc(events, func(a, b model.Event) int {
		if eventNewer(a, b) {
			return -1
		}
		if eventNewer(b, a) {
			return 1
		}
		return 0
	})
	for _, e := range events {
		if e.Type != model.EventObjectiveDecision {
			continue
		}
		var body struct {
			Question string `json:"question"`
		}
		if json.Unmarshal(e.Data, &body) != nil || decided[body.Question] {
			continue
		}
		row, ok := answered[body.Question]
		if !ok {
			continue
		}
		decided[body.Question] = true
		if len(v.Recent) < objectiveResumeLimit {
			v.Recent = append(v.Recent, row)
		}
	}
	v.UndatedDecisions = len(answered) - len(decided)
	if o.Status == model.ObjectiveActive {
		switch {
		case v.PendingTotal > 0:
			v.Phase = "awaiting_approval"
		case hasObjectiveWork(cards):
			v.Phase = "execution"
		case o.Mode == model.ModeManual:
			v.Phase = "manual"
		case len(nodes) == 0 || frozen < len(nodes):
			v.Phase = "design"
		default:
			v.Phase = "planning"
		}
	}
	return v
}

func hasObjectiveWork(cards []model.Card) bool {
	for _, c := range cards {
		switch c.Status {
		case model.CardReady, model.CardWaiting, model.CardRunning, model.CardHarvesting, model.CardReviewing, model.CardMergeQueued, model.CardNeedsInput, model.CardFailed:
			return true
		}
	}
	return false
}

func readOnlyObjectiveBrief(rest []string) bool {
	if len(rest) < 2 || rest[0] != "objective" || rest[1] != "brief" {
		return false
	}
	return briefBoolFlagOn(rest[2:], "pending") || briefBoolFlagOn(rest[2:], "node-tree")
}

func briefBoolFlagOn(args []string, flag string) bool {
	on := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if name != flag {
			continue
		}
		if !hasValue {
			on = true
			continue
		}
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			on = true
			continue
		}
		on = parsed
	}
	return on
}

func objectivePendingBrief(home string, asJSON bool, id string, stdout, stderr io.Writer) int {
	dir, err := homePath(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := homeguard.Check(dir); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	dbPath := filepath.Join(dir, "cardex.db")
	info, statErr := os.Stat(dbPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			fmt.Fprintln(stderr, "objective brief: database does not exist")
			return 1
		}
		fmt.Fprintln(stderr, statErr)
		return 1
	}
	if !info.Mode().IsRegular() {
		fmt.Fprintln(stderr, "objective brief: database does not exist")
		return 1
	}
	var view objectivePendingView
	var readErr error
	// Inspect reads a committed WAL when the shared-memory file is already
	// there. It does not migrate, checkpoint, or create sidecars, and it
	// uses immutable mode only when no WAL is present.
	err = store.Inspect(dbPath, func(db *store.Store) {
		view, readErr = loadObjectivePending(db, dir, id)
	})
	if err != nil {
		fmt.Fprintln(stderr, pendingReadMessage(err))
		return 1
	}
	if readErr != nil {
		fmt.Fprintln(stderr, pendingReadMessage(readErr))
		return 1
	}
	if asJSON {
		return writeJSON(stdout, view)
	}
	writeObjectivePending(stdout, view)
	return 0
}

func loadObjectivePending(db *store.Store, home, id string) (objectivePendingView, error) {
	var view objectivePendingView
	err := db.WithTx(context.Background(), func(ctx context.Context) error {
		if _, err := db.SchemaVersion(ctx); err != nil {
			return err
		}
		o, err := db.GetObjective(ctx, id)
		if err != nil {
			return err
		}
		cards, err := db.ListCards(ctx, o.ID)
		if err != nil {
			return err
		}
		qs, err := db.ListQuestions(ctx, o.ID)
		if err != nil {
			return err
		}
		var visible []model.Question
		for _, q := range qs {
			projected := loop.PresentManualQuestion(ctx, db, q)
			if projected.Kind == model.QuestionManualIntegration &&
				(projected.Answer == model.OptionalManualHeld || projected.Answer == model.OptionalManualRetired) {
				continue
			}
			visible = append(visible, projected)
		}
		attempts := make(map[string][]model.Attempt, len(cards))
		for _, card := range cards {
			items, err := db.ListAttempts(ctx, card.ID)
			if err != nil {
				return err
			}
			attempts[card.ID] = items
		}
		view = buildObjectivePending(home, o, cards, visible, attempts)
		return nil
	})
	return view, err
}

func pendingReadMessage(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, sql.ErrNoRows) || os.IsNotExist(err) {
		if errors.Is(err, sql.ErrNoRows) {
			return "objective brief: objective not found"
		}
		return "objective brief: database does not exist"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") || strings.Contains(msg, "schema_migrations") || strings.Contains(msg, "not a database") {
		return "objective brief: database schema cannot be queried: " + err.Error()
	}
	return err.Error()
}

type pendingRankedCard struct {
	row objectivePendingCard
	id  string
	at  time.Time
}

func buildObjectivePending(home string, o model.Objective, cards []model.Card, qs []model.Question, attempts map[string][]model.Attempt) objectivePendingView {
	v := objectivePendingView{
		ID: clipBriefText(o.ID), Title: clipBriefText(o.Title), Project: clipBriefText(o.Project), Status: o.Status,
		PendingQuestions: []objectivePendingQuestion{}, BlockedCards: []objectivePendingCard{}, RecentMerged: []objectivePendingCard{},
	}
	for _, q := range qs {
		if strings.TrimSpace(q.Answer) != "" {
			continue
		}
		v.PendingQuestionsTotal++
		v.PendingQuestions = append(v.PendingQuestions, objectivePendingQuestion{
			ID: q.ID, Scope: clipBriefText(q.Scope), Kind: q.Kind, Text: clipBriefText(q.Text), Options: copyBriefOptions(q.Options),
		})
	}
	var blocked, merged []pendingRankedCard
	for _, card := range cards {
		row := objectivePendingCard{
			ID: clipBriefText(card.ID), Title: clipBriefText(card.Title), Kind: card.Kind, Status: card.Status,
			Summary: cardSummaryLine(home, card, attempts[card.ID]), WaitReason: clipBriefText(card.WaitReason),
		}
		item := pendingRankedCard{row: row, id: card.ID, at: cardRecency(attempts[card.ID])}
		switch card.Status {
		case model.CardFailed, model.CardNeedsInput:
			blocked = append(blocked, item)
		case model.CardMerged:
			merged = append(merged, item)
		}
	}
	slices.SortFunc(blocked, func(a, b pendingRankedCard) int {
		if n := blockedStatusRank(a.row.Status) - blockedStatusRank(b.row.Status); n != 0 {
			return n
		}
		return strings.Compare(a.id, b.id)
	})
	slices.SortFunc(merged, func(a, b pendingRankedCard) int {
		if a.at.After(b.at) {
			return -1
		}
		if b.at.After(a.at) {
			return 1
		}
		return strings.Compare(b.id, a.id)
	})
	v.BlockedCardsTotal = len(blocked)
	v.BlockedCards = rankedPendingCards(blocked)
	v.RecentMergedTotal = len(merged)
	if len(merged) > objectivePendingMergedLimit {
		merged = merged[:objectivePendingMergedLimit]
	}
	v.RecentMerged = rankedPendingCards(merged)
	return v
}

func rankedPendingCards(items []pendingRankedCard) []objectivePendingCard {
	if len(items) == 0 {
		return []objectivePendingCard{}
	}
	out := make([]objectivePendingCard, len(items))
	for i, item := range items {
		out[i] = item.row
	}
	return out
}

func copyBriefOptions(options []string) []string {
	if len(options) == 0 {
		return []string{}
	}
	out := make([]string, len(options))
	copy(out, options)
	return out
}

func blockedStatusRank(status model.CardStatus) int {
	if status == model.CardNeedsInput {
		return 0
	}
	return 1
}

func cardRecency(attempts []model.Attempt) time.Time {
	var latest time.Time
	for _, a := range attempts {
		for _, ts := range []time.Time{a.EndedAt, a.StartedAt} {
			if ts.After(latest) {
				latest = ts
			}
		}
	}
	return latest
}

func clipBriefOptions(options []string) []string {
	if len(options) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(options))
	for _, option := range options {
		if clipped := clipBriefText(option); clipped != "" {
			out = append(out, clipped)
		}
	}
	if len(out) == 0 {
		return []string{}
	}
	return out
}

func cardSummaryLine(home string, card model.Card, attempts []model.Attempt) string {
	switch card.Status {
	case model.CardNeedsInput:
		if reason := clipBriefText(card.WaitReason); reason != "" {
			return reason
		}
	case model.CardFailed:
		// ListAttempts orders by ID. A later retry can sort before the
		// attempt that actually failed last, so the summary follows attemptNewer.
		if latest, ok := latestBriefAttempt(attempts); ok {
			if excerpt := clipBriefText(latest.ErrorExcerpt); excerpt != "" {
				return excerpt
			}
		}
	}
	if sum, ok, err := latestSummary(home, attempts); err == nil && ok {
		if line := clipBriefText(oneLineHarvestSummary(sum)); line != "" {
			return line
		}
	}
	return clipBriefText(card.Title)
}

func latestBriefAttempt(attempts []model.Attempt) (model.Attempt, bool) {
	var latest model.Attempt
	found := false
	for _, attempt := range attempts {
		if !found || attemptNewer(attempt, latest) {
			latest = attempt
			found = true
		}
	}
	return latest, found
}

func oneLineHarvestSummary(sum harvest.Summary) string {
	var parts []string
	if sum.Match {
		parts = append(parts, "match")
	}
	if head := clipBriefText(sum.HeadCommit); head != "" {
		parts = append(parts, "head="+head)
	}
	if n := len(sum.Files); n > 0 {
		parts = append(parts, fmt.Sprintf("files=%d", n))
	}
	if n := len(sum.Acceptance); n > 0 {
		failed := 0
		for _, cmd := range sum.Acceptance {
			if cmd.Exit != 0 || cmd.AllSkipped() {
				failed++
			}
		}
		parts = append(parts, fmt.Sprintf("acceptance=%d/%d", n-failed, n))
	}
	if sum.Review != nil && strings.TrimSpace(sum.Review.Verdict) != "" {
		parts = append(parts, "review="+clipBriefText(sum.Review.Verdict))
	}
	return strings.Join(parts, " ")
}

func writeObjectivePending(stdout io.Writer, view objectivePendingView) {
	fmt.Fprintf(stdout, "%s\t%s\nproject\t%s\nstatus\t%s\n", view.ID, view.Title, view.Project, view.Status)
	fmt.Fprintf(stdout, "pending questions\t%d\n", view.PendingQuestionsTotal)
	for _, q := range view.PendingQuestions {
		fmt.Fprintf(stdout, "  %s\t%s\t%s\t%s\t%s\n", clipBriefText(q.ID), q.Kind, q.Scope, q.Text, strings.Join(clipBriefOptions(q.Options), ","))
	}
	fmt.Fprintf(stdout, "blocked cards\t%d\n", view.BlockedCardsTotal)
	for _, card := range view.BlockedCards {
		fmt.Fprintf(stdout, "  %s\t%s\t%s\t%s\n", card.ID, card.Status, card.Title, card.Summary)
	}
	fmt.Fprintf(stdout, "recent merged\t%d shown / %d total\n", len(view.RecentMerged), view.RecentMergedTotal)
	for _, card := range view.RecentMerged {
		fmt.Fprintf(stdout, "  %s\t%s\t%s\n", card.ID, card.Title, card.Summary)
	}
}
