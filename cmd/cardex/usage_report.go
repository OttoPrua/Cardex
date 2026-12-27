package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/stallwake"
	"github.com/OttoPrua/Cardex/internal/store"
	usagepkg "github.com/OttoPrua/Cardex/internal/usage"
)

func cmdUsageReport(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("usage report", "print read-only cost per completed original task, including repair, review, retry, and merged attempts; unknown values stay unknown", "[--objective <id>] [--since <RFC3339>] [--until <RFC3339>] [--json]", stdout, stderr)
	objective := fs.String("objective", "", "only report this objective")
	sinceRaw := fs.String("since", "", "RFC3339 time; include attempts started at or after it")
	untilRaw := fs.String("until", "", "RFC3339 time; include attempts started before it")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage report [--objective <id>] [--since <RFC3339>] [--until <RFC3339>] [--json]")
		return 2
	}
	var since, until *time.Time
	if flagSeen(fs, "since") {
		parsed, err := parseChangesSince(*sinceRaw, "--since")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		since = &parsed
	}
	if flagSeen(fs, "until") {
		parsed, err := parseChangesSince(*untilRaw, "--until")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		until = &parsed
	}
	if since != nil && until != nil && !since.Before(*until) {
		fmt.Fprintln(stderr, "--since must be before --until")
		return 2
	}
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
	info, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintln(stderr, "usage report: database does not exist")
		} else {
			fmt.Fprintln(stderr, err)
		}
		return 1
	}
	if !info.Mode().IsRegular() {
		fmt.Fprintln(stderr, "usage report: database does not exist")
		return 1
	}

	var graph usagepkg.Graph
	var readErr error
	err = store.Inspect(dbPath, func(db *store.Store) {
		readErr = db.WithTx(context.Background(), func(ctx context.Context) error {
			var err error
			graph, err = loadUsageGraph(ctx, db, dir, strings.TrimSpace(*objective), since, until)
			return err
		})
	})
	if err != nil {
		fmt.Fprintln(stderr, usageReportReadMessage(err))
		return 1
	}
	if readErr != nil {
		fmt.Fprintln(stderr, usageReportReadMessage(readErr))
		return 1
	}
	report := usagepkg.SummarizeTasks(graph)
	if asJSON {
		return writeJSON(stdout, report)
	}
	writeUsageReport(stdout, report)
	return 0
}

func loadUsageGraph(ctx context.Context, db *store.Store, home, objective string, since, until *time.Time) (usagepkg.Graph, error) {
	graph := usagepkg.Graph{Cards: []usagepkg.Card{}, Attempts: []usagepkg.Attempt{}}
	if objective != "" {
		if _, err := db.GetObjective(ctx, objective); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return graph, fmt.Errorf("objective %q not found: %w", objective, err)
			}
			return graph, err
		}
	}
	cards, err := db.ListCards(ctx, "")
	if err != nil {
		return graph, err
	}
	cardIDs := make(map[string]bool, len(cards))
	cardsByID := make(map[string]model.Card, len(cards))
	reviewCards := map[string]model.Card{}
	for _, card := range cards {
		cardIDs[card.ID] = true
		cardsByID[card.ID] = card
		if card.Kind == model.KindReview {
			reviewCards[card.ID] = card
		}
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		return graph, err
	}
	attemptCard := make(map[string]string, len(attempts))
	for _, attempt := range attempts {
		attemptCard[attempt.ID] = attempt.Card
	}
	bindEvents, err := db.ListEventsByTypes(ctx, model.ReviewSubjectEvent, "loop.review_bind", "review_planned", "review_reused", "review_escalated")
	if err != nil {
		return graph, err
	}
	attemptPins := map[string]*usageReviewPin{}
	for _, event := range bindEvents {
		if event.Type != model.ReviewSubjectEvent {
			continue
		}
		attemptID := strings.TrimPrefix(event.Entity, "attempt:")
		if attemptID == event.Entity {
			continue
		}
		cardID, ok := attemptCard[attemptID]
		if !ok {
			continue
		}
		if _, isReview := reviewCards[cardID]; !isReview {
			continue
		}
		observeUsageReviewPins(attemptPins, attemptID, []model.Event{event})
	}
	var allBinds []usagepkg.ReviewBind
	for _, event := range bindEvents {
		switch event.Type {
		case "loop.review_bind":
			reviewID := strings.TrimPrefix(event.Entity, "card:")
			if reviewID == event.Entity {
				continue
			}
			if _, isReview := reviewCards[reviewID]; !isReview {
				continue
			}
			var note struct {
				Design        string `json:"design"`
				SubjectCardID string `json:"subject_card_id"`
			}
			if json.Unmarshal(event.Data, &note) != nil {
				continue
			}
			subject := strings.TrimSpace(note.Design)
			if subject == "" {
				subject = strings.TrimSpace(note.SubjectCardID)
			}
			if subject != "" {
				allBinds = append(allBinds, usagepkg.ReviewBind{ReviewCardID: reviewID, SubjectCardID: subject})
			}
		case "review_planned", "review_reused", "review_escalated":
			var note struct {
				Card   string `json:"card"`
				Review string `json:"review"`
			}
			subject := strings.TrimPrefix(event.Entity, "card:")
			if subject == event.Entity || json.Unmarshal(event.Data, &note) != nil {
				continue
			}
			if note.Card != "" {
				subject = strings.TrimSpace(note.Card)
			}
			reviewID := strings.TrimSpace(note.Review)
			if _, ok := reviewCards[reviewID]; !ok || event.Entity != "card:"+subject {
				continue
			}
			if subject != "" {
				allBinds = append(allBinds, usagepkg.ReviewBind{ReviewCardID: reviewID, SubjectCardID: subject})
			}
		}
	}
	for _, card := range cards {
		if card.Kind != model.KindReview {
			continue
		}
		reviewID := card.ID
		subject, _ := model.ReviewSubject(card)
		if subject != "" && subject != reviewID && cardIDs[subject] {
			allBinds = append(allBinds, usagepkg.ReviewBind{ReviewCardID: reviewID, SubjectCardID: subject})
		}
	}
	included, includedAttempts := usageIncludedCards(cardsByID, allBinds, attempts, attemptPins, objective)
	for _, card := range cards {
		if !included[card.ID] {
			continue
		}
		graph.Cards = append(graph.Cards, usagepkg.Card{
			ID: card.ID, ObjectiveID: card.Objective, Kind: string(card.Kind),
			Deps: append([]string(nil), card.Deps...), Status: string(card.Status),
		})
	}
	for _, bind := range allBinds {
		if included[bind.ReviewCardID] {
			graph.ReviewBinds = append(graph.ReviewBinds, bind)
		}
	}
	for _, attempt := range attempts {
		if (objective != "" && !includedAttempts[attempt.ID]) || !included[attempt.Card] || !usageInRange(attempt.StartedAt, since, until) {
			continue
		}
		events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
		if err != nil {
			return graph, err
		}
		item := usagepkg.Attempt{
			ID: attempt.ID, CardID: attempt.Card, Index: attempt.Index, Outcome: string(attempt.Outcome),
			Legacy:     &usagepkg.LegacyUsage{Tokens: attempt.Usage.Tokens, Source: attempt.Usage.Source, Confidence: attempt.Usage.Confidence},
			ToolStream: string(readUsageAttemptFile(home, attempt, "output.log")),
			ReviewPin:  attemptPins[attempt.ID].toUsagePin(),
		}
		item.AcceptanceDurationMS, item.AcceptanceTestMS, item.AcceptanceTestUnknown = recordedAcceptanceDurations(home, attempt, cardsByID[attempt.Card])
		if attempt.StrictComparison() {
			item.Evidence = usagepkg.EvidenceStrict
		}
		receipt, ok := usageReceiptFromEvents(events)
		if ok {
			converted := runner.ReceiptFromUsage(receipt)
			item.Receipt = &converted
		}
		graph.Attempts = append(graph.Attempts, item)
	}
	graph.Managers, err = loadUsageManagers(ctx, db, cardsByID, objective, since, until)
	return graph, err
}

func loadUsageManagers(ctx context.Context, db *store.Store, cards map[string]model.Card, objective string, since, until *time.Time) (map[string]usagepkg.ManagerAttribution, error) {
	wakes, err := usageWakeCounts(ctx, db, objective, since, until)
	if err != nil {
		return nil, err
	}
	managers := map[string]usagepkg.ManagerAttribution{}
	allTime := since == nil && until == nil
	for _, c := range cards {
		if _, ok := managers[c.Objective]; ok || (objective != "" && c.Objective != objective) {
			continue
		}
		count, seen := wakes[c.Objective]
		if !seen {
			count = new(int64)
		}
		m := usagepkg.ManagerAttribution{WakeCount: count}
		if allTime {
			m.ReadCalls, m.PollCalls = new(int64), new(int64)
		}
		managers[c.Objective] = m
	}
	// mgmt_reads has no timestamps. A multi-card command increments each
	// card once, irrespective of how many attempts or timer ticks it had.
	if allTime {
		reads, err := db.ListReads(ctx, "")
		if err != nil {
			return nil, err
		}
		for _, read := range reads {
			id := cards[read.CardID].Objective
			m, ok := managers[id]
			if !ok || read.Origin == "" {
				continue
			}
			m.ReadCalls = addUsageCount(m.ReadCalls, read.Count)
			if read.Command == "wait" {
				m.PollCalls = addUsageCount(m.PollCalls, read.Count)
			}
			managers[id] = m
		}
	}
	return managers, nil
}

func addUsageCount(sum *int64, n int) *int64 {
	if sum == nil || n < 0 || int64(n) > math.MaxInt64-*sum {
		return nil
	}
	*sum += int64(n)
	return sum
}

func usageWakeCounts(ctx context.Context, db *store.Store, objective string, since, until *time.Time) (map[string]*int64, error) {
	window := since != nil || until != nil
	// An absent objective has zero wakes. A present nil records an undated
	// delivery in a bounded query and stays unknown across later receipts.
	counts := map[string]*int64{}
	observe := func(id string, at time.Time) {
		if window && at.IsZero() {
			counts[id] = nil
		} else if usageInRange(at, since, until) {
			n, seen := counts[id]
			if !seen {
				n = new(int64)
			}
			counts[id] = addUsageCount(n, 1)
		}
	}
	questions, err := db.ListQuestions(ctx, objective)
	if err != nil {
		return nil, err
	}
	for _, q := range questions {
		for _, d := range q.Deliveries {
			// The loop writes file markers before delivery. Count the actual
			// notice receipt below, never a provenance marker or a queued wake.
			if d.Adapter != "" && d.Adapter != "file" && d.StallEpisode == "" && !d.UrgentBreaker {
				observe(q.Objective, d.At)
			}
		}
	}
	types := []string{"notice_due", "notice_delivered"}
	if window {
		types = append(types, "lifecycle_hop_delivered")
	}
	events, err := db.ListEventsByTypes(ctx, types...)
	if err != nil {
		return nil, err
	}
	type noticeKey struct{ entity, episode string }
	notices := map[noticeKey]string{}
	delivered := map[noticeKey]time.Time{}
	lifecycle := map[int64]time.Time{}
	for _, e := range events {
		var data struct{ Objective, Episode, Hop string }
		if json.Unmarshal(e.Data, &data) != nil {
			continue
		}
		if e.Type == "lifecycle_hop_delivered" {
			raw, ok := strings.CutPrefix(e.Entity, "lifecycle:")
			if !ok || data.Hop == "" {
				continue
			}
			id, err := strconv.ParseInt(raw, 10, 64)
			if err == nil && id > 0 && lifecycle[id].IsZero() {
				lifecycle[id] = e.TS
			}
			continue
		}
		if !strings.HasPrefix(e.Entity, "notice:") {
			continue
		}
		key := noticeKey{e.Entity, data.Episode}
		if e.Type == "notice_due" {
			notices[key] = data.Objective
		} else if _, seen := delivered[key]; !seen {
			delivered[key] = e.TS
		}
	}
	for key, id := range notices {
		if at, ok := delivered[key]; ok {
			observe(id, at)
		}
	}
	if window {
		// Delivered digests record their own completion time instead of a hop.
		batches, err := db.LifecycleDigestBatches(ctx, objective, time.Time{})
		if err != nil {
			return nil, err
		}
		for _, b := range batches {
			if b.Done == store.LifecycleDelivered {
				lifecycle[b.ID] = b.At
			}
		}
	}
	rows, err := db.ListLifecycle(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		// Digest sources can be retired without a send. Only the delivered
		// batch counts. The outbox itself has no ordinary delivery timestamp.
		var payload store.LifecyclePayload
		if row.Done != store.LifecycleDelivered || json.Unmarshal([]byte(row.Payload), &payload) != nil || payload.Digest != nil {
			continue
		}
		observe(row.Objective, lifecycle[row.ID])
	}
	stalls, err := db.ListEvents(ctx, model.StallNoticeEntity)
	if err != nil {
		return nil, err
	}
	// Settled also includes obsolete batches. Match only explicit deliveries
	// to validated manifests, once per batch even across retries.
	index, _ := stallwake.Parse(stalls)
	batches := map[string]string{}
	for _, b := range index.Batches {
		batches[b.ID] = b.Objective
	}
	for _, e := range stalls {
		var id string
		if e.Type == stallwake.EventDelivered && json.Unmarshal(e.Data, &id) == nil && batches[id] != "" {
			observe(batches[id], e.TS)
			delete(batches, id)
		}
	}
	return counts, nil
}

func usageIncludedCards(cardsByID map[string]model.Card, binds []usagepkg.ReviewBind, attempts []model.Attempt, attemptPins map[string]*usageReviewPin, objective string) (map[string]bool, map[string]bool) {
	included := make(map[string]bool, len(cardsByID))
	includedAttempts := make(map[string]bool, len(attempts))
	if objective == "" {
		for id := range cardsByID {
			included[id] = true
		}
		for _, attempt := range attempts {
			includedAttempts[attempt.ID] = true
		}
		return included, includedAttempts
	}
	bindsByReview := map[string][]string{}
	for _, bind := range binds {
		review := strings.TrimSpace(bind.ReviewCardID)
		subject := strings.TrimSpace(bind.SubjectCardID)
		if review == "" {
			continue
		}
		bindsByReview[review] = append(bindsByReview[review], subject)
	}
	var walk func(id string, seen map[string]bool) string
	walk = func(id string, seen map[string]bool) string {
		if seen[id] {
			return ""
		}
		seen[id] = true
		card, ok := cardsByID[id]
		if !ok {
			return ""
		}
		switch card.Kind {
		case model.KindReview:
			subjects := uniqueUsageStrings(bindsByReview[card.ID])
			if len(subjects) != 1 {
				return ""
			}
			subject := subjects[0]
			if subject == "" || subject == card.ID {
				return ""
			}
			if _, ok := cardsByID[subject]; !ok {
				return ""
			}
			if len(card.Deps) > 0 {
				if dep := strings.TrimSpace(card.Deps[0]); dep != "" && dep != subject {
					return ""
				}
			}
			return walk(subject, seen)
		case model.KindRepair, model.KindRebase:
			if len(card.Deps) == 0 {
				return ""
			}
			next := strings.TrimSpace(card.Deps[0])
			if next == "" {
				return ""
			}
			return walk(next, seen)
		default:
			return card.ID
		}
	}
	attemptRoot := func(attempt model.Attempt) string {
		card, ok := cardsByID[attempt.Card]
		if !ok {
			return ""
		}
		if card.Kind == model.KindReview {
			if pin := attemptPins[attempt.ID]; pin != nil && pin.seen {
				if !pin.valid || !pin.have || pin.standalone || pin.subject == "" || pin.subject == card.ID {
					return ""
				}
				if _, ok := cardsByID[pin.subject]; !ok {
					return ""
				}
				return walk(pin.subject, map[string]bool{card.ID: true})
			}
		}
		return walk(attempt.Card, map[string]bool{})
	}
	for id := range cardsByID {
		rootID := walk(id, map[string]bool{})
		if rootID == "" {
			continue
		}
		if root, ok := cardsByID[rootID]; ok && strings.TrimSpace(root.Objective) == objective {
			included[id] = true
		}
	}
	for _, attempt := range attempts {
		rootID := attemptRoot(attempt)
		if rootID == "" {
			continue
		}
		if root, ok := cardsByID[rootID]; ok && strings.TrimSpace(root.Objective) == objective {
			includedAttempts[attempt.ID] = true
			included[attempt.Card] = true
		}
	}
	return included, includedAttempts
}

func uniqueUsageStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, item := range in {
		if seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

func usageInRange(at time.Time, since, until *time.Time) bool {
	if since == nil && until == nil {
		return true
	}
	if at.IsZero() {
		return false
	}
	if since != nil && at.Before(*since) {
		return false
	}
	return until == nil || at.Before(*until)
}

type usageReviewPin struct {
	seen       bool
	have       bool
	valid      bool
	standalone bool
	subject    string
}

func (p *usageReviewPin) toUsagePin() *usagepkg.ReviewPin {
	if p == nil || !p.seen {
		return nil
	}
	if !p.valid || !p.have {
		return &usagepkg.ReviewPin{Invalid: true}
	}
	return &usagepkg.ReviewPin{
		SubjectCardID: p.subject,
		Standalone:    p.standalone,
	}
}

func observeUsageReviewPins(pins map[string]*usageReviewPin, attemptID string, events []model.Event) {
	state := pins[attemptID]
	if state == nil {
		state = &usageReviewPin{valid: true}
		pins[attemptID] = state
	}
	for _, event := range events {
		if event.Type != model.ReviewSubjectEvent {
			continue
		}
		state.seen = true
		var pin model.PinnedReviewSubject
		if json.Unmarshal(event.Data, &pin) != nil || strings.TrimSpace(pin.Subject) == "" {
			state.valid = false
			continue
		}
		pin.Subject = strings.TrimSpace(pin.Subject)
		if state.have && (state.subject != pin.Subject || state.standalone != pin.Standalone) {
			state.valid = false
			continue
		}
		state.have = true
		state.subject = pin.Subject
		state.standalone = pin.Standalone
	}
}

func usageReceiptFromEvents(events []model.Event) (runner.UsageReceipt, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != "host_finish" && events[i].Type != "host_lost" {
			continue
		}
		var payload struct {
			Receipt runner.UsageReceipt `json:"usage_receipt"`
		}
		if json.Unmarshal(events[i].Data, &payload) != nil || payload.Receipt.Version == 0 && payload.Receipt.Source == "" && payload.Receipt.Total == nil {
			continue
		}
		return payload.Receipt, true
	}
	return runner.UsageReceipt{}, false
}

func readUsageAttemptFile(home string, attempt model.Attempt, name string) []byte {
	if !cardSafeID(attempt.ID) {
		return nil
	}
	path := filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), name)
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		body, err = os.ReadFile(filepath.Join(home, "attempts", attempt.ID, name))
	}
	if err != nil {
		return nil
	}
	return body
}

func recordedAcceptanceDurations(home string, attempt model.Attempt, card model.Card) (total, tests *int64, testUnknown bool) {
	if !cardSafeID(attempt.ID) {
		return nil, nil, false
	}
	path := harvest.SummaryPath(home, attempt)
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		body, err = os.ReadFile(filepath.Join(home, "attempts", attempt.ID, "summary.json"))
	}
	if err != nil {
		return nil, nil, false
	}
	var summary struct {
		AttemptID  string                       `json:"attempt_id"`
		Acceptance []usagepkg.AcceptanceCommand `json:"acceptance"`
	}
	if json.Unmarshal(body, &summary) != nil || summary.Acceptance == nil ||
		(summary.AttemptID != "" && summary.AttemptID != attempt.ID) {
		return nil, nil, false
	}
	if len(summary.Acceptance) == 0 {
		if !hasUsageAcceptanceCommands(card.Acceptance) {
			return new(int64), nil, false
		}
		return nil, nil, false
	}
	return usagepkg.AcceptanceDurations(summary.Acceptance)
}

func hasUsageAcceptanceCommands(commands []string) bool {
	for _, command := range commands {
		if strings.TrimSpace(command) != "" {
			return true
		}
	}
	return false
}

func usageReportReadMessage(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, sql.ErrNoRows) {
		if strings.Contains(err.Error(), "objective") {
			return "usage report: " + err.Error()
		}
		return "usage report: database does not exist"
	}
	if os.IsNotExist(err) {
		return "usage report: database does not exist"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") || strings.Contains(msg, "schema_migrations") || strings.Contains(msg, "not a database") {
		return "usage report: database schema cannot be queried: " + err.Error()
	}
	return err.Error()
}

func writeUsageReport(stdout io.Writer, report usagepkg.TaskReport) {
	writeUsageTask(stdout, "total", report.Total, report.CompletedTasks)
	if report.Total.Manager != nil {
		writeUsageManager(stdout, "-", *report.Total.Manager)
	}
	for _, id := range slices.Sorted(maps.Keys(report.ManagerByObjective)) {
		writeUsageManager(stdout, id, report.ManagerByObjective[id])
	}
	for _, task := range report.Tasks {
		writeUsageTask(stdout, "task", task, 0)
	}
}

func writeUsageManager(stdout io.Writer, id string, m usagepkg.ManagerAttribution) {
	fmt.Fprintf(stdout, "manager\tobjective=%s\tread_calls=%s\tpoll_calls=%s\tpolls_per_completed_task=%s\twake_count=%s\tuncached_input=%s\tcoverage=%s\n",
		id, formatUsageInt(m.ReadCalls), formatUsageInt(m.PollCalls), formatUsageFloat(m.PollsPerCompletedTask),
		formatUsageInt(m.WakeCount), formatUsageInt(m.UncachedInput), m.Coverage)
}

func writeUsageTask(stdout io.Writer, label string, task usagepkg.TaskUsage, completed int) {
	id := task.RootCardID
	if label == "total" {
		id = "-"
	}
	line := fmt.Sprintf("%s\t%s\tobjective=%s\tattempts=%d", label, id, emptyDash(task.ObjectiveID), task.AttemptCount)
	if label == "total" {
		line += fmt.Sprintf("\tcompleted_tasks=%d", completed)
	}
	line += "\ttoken_coverage=" + formatUsageCoverage(task.TokenCoverage)
	line += fmt.Sprintf("\ttotal_tokens=%s\tknown_total_tokens=%s", formatUsageInt(task.TotalTokens), formatUsageInt(task.KnownTotalTokens))
	line += fmt.Sprintf("\tinput=%s\tknown_input=%s\tuncached_input=%s\tknown_uncached_input=%s\toutput=%s\tknown_output=%s",
		formatUsageInt(task.Tokens.Input), formatUsageInt(task.Tokens.KnownInput),
		formatUsageInt(task.Tokens.UncachedInput), formatUsageInt(task.Tokens.KnownUncachedInput),
		formatUsageInt(task.Tokens.Output), formatUsageInt(task.Tokens.KnownOutput))
	line += fmt.Sprintf("\tnon_cache=%s\tknown_non_cache=%s\tnon_cache_coverage=%s",
		formatUsageInt(task.NonCacheTokens), formatUsageInt(task.KnownNonCacheTokens), formatUsageCoverage(task.NonCacheCoverage))
	line += fmt.Sprintf("\tacceptance_seconds=%s\tknown_acceptance_seconds=%s\ttest_seconds=%s\tknown_test_seconds=%s",
		formatUsageFloat(task.AcceptanceSeconds), formatUsageFloat(task.KnownAcceptanceSeconds),
		formatUsageFloat(task.TestSeconds), formatUsageFloat(task.KnownTestSeconds))
	line += "\ttest_coverage=" + formatUsageCoverage(task.TestCoverage)
	fmt.Fprintln(stdout, line)
}

func formatUsageCoverage(c usagepkg.Coverage) string {
	percent := "unknown"
	if c.Percent != nil {
		percent = strconv.FormatFloat(*c.Percent, 'f', -1, 64) + "%"
	}
	return fmt.Sprintf("%s (%d/%d)", percent, c.KnownAttempts, c.TotalAttempts)
}

func formatUsageInt(v *int64) string {
	if v == nil {
		return "unknown"
	}
	return strconv.FormatInt(*v, 10)
}

func formatUsageFloat(v *float64) string {
	if v == nil {
		return "unknown"
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}
