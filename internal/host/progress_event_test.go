package host

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func TestProgressEventsStayOffWithoutSwitch(t *testing.T) {
	if progressEventsEnabled(fileConfig{}) || progressEventsEnabled(fileConfig{ProgressEvents: true}) {
		t.Fatal("missing or unread config enabled progress events")
	}
	if progressEventsEnabled(fileConfig{loaded: true, invalid: true, ProgressEvents: true}) {
		t.Fatal("invalid config enabled progress events")
	}
	if progressEventsEnabled(fileConfig{loaded: true}) {
		t.Fatal("closed switch enabled progress events")
	}
	if !progressEventsEnabled(fileConfig{loaded: true, ProgressEvents: true}) {
		t.Fatal("open switch did not enable progress events")
	}
	home := t.TempDir()
	for _, body := range []string{"", "{", `{"engines":{}}`, `{"progress_events":false}`} {
		if body != "" {
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if progressEventsEnabled(loadConfig(home)) {
			t.Fatalf("config %q enabled progress events", body)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"progress_events":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !progressEventsEnabled(loadConfig(home)) {
		t.Fatal("progress_events true did not load")
	}

	buf := &bytes.Buffer{}
	sink, tap := executorOutput(buf, fileConfig{}, context.Background(), nil, model.Attempt{})
	if sink != buf || tap != nil {
		t.Fatal("disabled output no longer uses the attempt log itself")
	}
}

func TestProgressEventThreeKinds(t *testing.T) {
	db, _, attempt := progressFixture(t, "c1", "a1", 0)
	cases := []struct {
		kind string
		line string
	}{
		{progressEventProgress, progressLine(t, progressEventProgress, true, "phase done")},
		{progressEventBlocked, progressLine(t, progressEventBlocked, false, "cannot continue")},
		{progressEventDecisionRequired, progressLine(t, progressEventDecisionRequired, true, "need a decision")},
	}
	for _, tc := range cases {
		if !acceptProgressLine(context.Background(), db, attempt, []byte(tc.line)) {
			t.Fatalf("rejected %s", tc.kind)
		}
		ev := progressKind(t, db, attempt.ID, tc.kind)
		var got progressRecord
		if err := json.Unmarshal(ev.Data, &got); err != nil {
			t.Fatal(err)
		}
		if got.CardID != attempt.Card || got.AttemptID != attempt.ID || got.Phase == "" || got.CanContinue != (tc.kind != progressEventBlocked) {
			t.Fatalf("%s payload %+v", tc.kind, got)
		}
		if ev.Entity != "attempt:"+attempt.ID {
			t.Fatalf("%s entity %s", tc.kind, ev.Entity)
		}
		assertProgressFields(t, ev.Data)
	}
}

func TestProgressEventDuplicate(t *testing.T) {
	db, _, attempt := progressFixture(t, "c1", "a1", 0)
	line := progressLine(t, progressEventBlocked, false, "same blocker")
	other := strings.Replace(line, strings.Repeat("b", 40), strings.Repeat("d", 40), 1)
	if !acceptProgressLine(context.Background(), db, attempt, []byte(line)) {
		t.Fatal("first event rejected")
	}
	if acceptProgressLine(context.Background(), db, attempt, []byte(line)) || acceptProgressLine(context.Background(), db, attempt, []byte(other)) {
		t.Fatal("duplicate event stored")
	}
	if n := len(progressKinds(t, db, attempt.ID, progressEventBlocked)); n != 1 {
		t.Fatalf("blocked events %d", n)
	}

	var buf bytes.Buffer
	tap := newProgressTap(context.Background(), db, attempt, &buf)
	split := []byte(progressLine(t, progressEventProgress, true, "split"))
	if _, err := tap.Write(split[:12]); err != nil {
		t.Fatal(err)
	}
	if _, err := tap.Write(split[12:]); err != nil {
		t.Fatal(err)
	}
	if _, err := tap.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := tap.Write([]byte("ordinary\n{\"type\":\"progress\",\"usage\":{\"total_tokens\":40}}\n")); err != nil {
		t.Fatal(err)
	}
	tap.flush()
	if buf.String() != string(split)+"\nordinary\n{\"type\":\"progress\",\"usage\":{\"total_tokens\":40}}\n" {
		t.Fatalf("output changed %q", buf.String())
	}
	if n := len(progressKinds(t, db, attempt.ID, progressEventProgress)); n != 1 {
		t.Fatalf("progress events %d", n)
	}
	if len(progressKinds(t, db, attempt.ID, progressEventBlocked)) != 1 {
		t.Fatal("usage progress line became a blocked event")
	}
}

func TestProgressEventOldAttemptDoesNotOverwrite(t *testing.T) {
	db, card, current := progressFixture(t, "c1", "current", 1)
	old := current
	old.ID = "old"
	old.Index = 0
	if err := db.CreateAttempt(context.Background(), &old); err != nil {
		t.Fatal(err)
	}
	currentLine := progressLine(t, progressEventBlocked, false, "current blocker")
	if !acceptProgressLine(context.Background(), db, current, []byte(currentLine)) {
		t.Fatal("current event rejected")
	}
	before := progressKind(t, db, current.ID, progressEventBlocked).Data
	stale := progressLine(t, progressEventBlocked, false, "stale blocker")
	if acceptProgressLine(context.Background(), db, old, []byte(stale)) {
		t.Fatal("old attempt stored an event")
	}
	if got := progressKind(t, db, current.ID, progressEventBlocked).Data; string(got) != string(before) {
		t.Fatalf("current event changed\n%s", got)
	}
	if len(progressKinds(t, db, old.ID, progressEventBlocked)) != 0 {
		t.Fatal("old attempt gained a blocked event")
	}
	fresh, err := db.GetCard(context.Background(), card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Status != card.Status {
		t.Fatalf("card status %s", fresh.Status)
	}
}

func TestProgressEventNoEventLeavesResultAndCard(t *testing.T) {
	db, card, attempt := progressFixture(t, "c1", "a1", 0)
	resultPath := filepath.Join(attempt.Worktree, ".cardex-result.md")
	body := []byte("## 结论\nunchanged\n")
	if err := os.WriteFile(resultPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	beforeCard, err := db.GetCard(context.Background(), card.ID)
	if err != nil {
		t.Fatal(err)
	}
	beforeAttempt, err := db.GetAttempt(context.Background(), attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tap := newProgressTap(context.Background(), db, attempt, &buf)
	payload := []byte("tokens=3\nhello\n{\"type\":\"progress\",\"usage\":{\"total_tokens\":40}}\n{\"type\":\"error\",\"message\":\"not a progress event\"}\n")
	if _, err := tap.Write(payload); err != nil {
		t.Fatal(err)
	}
	tap.flush()
	if !bytes.Equal(buf.Bytes(), payload) {
		t.Fatal("ordinary output was rewritten")
	}
	kept, err := os.ReadFile(resultPath)
	if err != nil || !bytes.Equal(kept, body) {
		t.Fatalf("result file changed %q %v", kept, err)
	}
	afterCard, err := db.GetCard(context.Background(), card.ID)
	if err != nil {
		t.Fatal(err)
	}
	afterAttempt, err := db.GetAttempt(context.Background(), attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterCard.Status != beforeCard.Status || !reflect.DeepEqual(afterAttempt, beforeAttempt) {
		t.Fatalf("card or attempt changed\n%+v\n%+v", afterCard, afterAttempt)
	}
	cards, err := db.ListCards(context.Background(), card.Objective)
	if err != nil {
		t.Fatal(err)
	}
	questions, err := db.ListQuestions(context.Background(), card.Objective)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || len(questions) != 0 || len(progressFamily(t, db, attempt.ID)) != 0 {
		t.Fatalf("cards %d questions %d events %d", len(cards), len(questions), len(progressFamily(t, db, attempt.ID)))
	}
	control := []byte(`{"cardex_progress_event":"needs_input","phase":"implementation","can_continue":false,"status":"done"}`)
	if acceptProgressLine(context.Background(), db, attempt, control) {
		t.Fatal("control event accepted")
	}
	if after, err := db.GetCard(context.Background(), card.ID); err != nil || after.Status != model.CardReady {
		t.Fatalf("status after control line %+v %v", after, err)
	}
}

func TestProgressEventIgnoresForgedCandidate(t *testing.T) {
	db, card, attempt := progressFixture(t, "c1", "a1", 0)
	forged := strings.Repeat("b", 40)
	head := commitProgressRepo(t, attempt.Worktree)
	if head == forged || head == attempt.BaseCommit {
		t.Fatalf("head %s collided", head)
	}
	line := progressLine(t, progressEventBlocked, false, "scheme is blocked")
	if !strings.Contains(line, forged) || !strings.Contains(line, "forged-card") {
		t.Fatal(line)
	}
	if !acceptProgressLine(context.Background(), db, attempt, []byte(line)) {
		t.Fatal("event rejected")
	}
	ev := progressKind(t, db, attempt.ID, progressEventBlocked)
	var got progressRecord
	if err := json.Unmarshal(ev.Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Candidate != head || got.CardID != card.ID || got.AttemptID != attempt.ID {
		t.Fatalf("identity %+v head %s", got, head)
	}
	if strings.Contains(string(ev.Data), forged) || strings.Contains(string(ev.Data), "forged-card") || strings.Contains(string(ev.Data), "forged-attempt") {
		t.Fatalf("forged claim stored %s", ev.Data)
	}
	if strings.Contains(string(ev.Data), `"status"`) || strings.Contains(string(ev.Data), "candidate_status") {
		t.Fatalf("executor status stored %s", ev.Data)
	}
	fresh, err := db.GetCard(context.Background(), card.ID)
	if err != nil || fresh.Status != model.CardReady {
		t.Fatalf("card %+v %v", fresh, err)
	}

	bare, bareAttempt := progressDB(t, "c2", "a2", 0)
	bareAttempt.HeadCommit = strings.Repeat("c", 40)
	bareAttempt.BaseCommit = strings.Repeat("a", 40)
	if err := bare.UpdateAttempt(context.Background(), &bareAttempt); err != nil {
		t.Fatal(err)
	}
	if !acceptProgressLine(context.Background(), bare, bareAttempt, []byte(line)) {
		t.Fatal("stored-head event rejected")
	}
	stored := progressKind(t, bare, bareAttempt.ID, progressEventBlocked)
	var fromStore progressRecord
	if err := json.Unmarshal(stored.Data, &fromStore); err != nil {
		t.Fatal(err)
	}
	if fromStore.Candidate != bareAttempt.HeadCommit || strings.Contains(string(stored.Data), forged) {
		t.Fatalf("candidate %+v", fromStore)
	}
}

func TestProgressEventLiveSwitch(t *testing.T) {
	result := "## 结论\nsame result\n"
	plain := "tokens=3\nhello\n"
	line := progressLine(t, progressEventBlocked, false, "live blocker")
	withLine := plain + line + "\n"

	off := runProgressAttempt(t, "off", nil, withLine, result)
	closed := runProgressAttempt(t, "closed", []byte(`{"progress_events":false}`), withLine, result)
	empty := runProgressAttempt(t, "empty", []byte(`{"engines":{}}`), plain, result)
	openQuiet := runProgressAttempt(t, "quiet", []byte(`{"progress_events":true}`), plain, result)
	open := runProgressAttempt(t, "open", []byte(`{"progress_events":true}`), withLine, result)

	if off.types != closed.types || off.result != closed.result || off.exit != closed.exit || off.class != closed.class || off.tokens != closed.tokens || off.outcome != closed.outcome {
		t.Fatalf("closed switch changed the run\n%+v\n%+v", off, closed)
	}
	if empty.types != openQuiet.types || empty.result != openQuiet.result || empty.exit != openQuiet.exit || empty.class != openQuiet.class || empty.tokens != openQuiet.tokens || empty.outcome != openQuiet.outcome {
		t.Fatalf("open switch changed a run with no progress event\n%+v\n%+v", empty, openQuiet)
	}
	if off.blocked || closed.blocked || empty.blocked || openQuiet.blocked {
		t.Fatal("progress event stored while the switch was closed or no event was emitted")
	}
	if !open.blocked || open.result != result || open.status != string(model.CardReady) || open.cards != 1 {
		t.Fatalf("live event %+v", open)
	}
	if open.candidate != strings.Repeat("a", 40) || strings.Contains(open.payload, strings.Repeat("b", 40)) || open.cardID != "card-open" || open.attemptID != "attempt-open" {
		t.Fatalf("live identity %+v", open)
	}
}

type progressRun struct {
	types     string
	result    string
	outcome   string
	class     string
	exit      int
	tokens    int64
	status    string
	cards     int
	blocked   bool
	candidate string
	cardID    string
	attemptID string
	payload   string
}

func runProgressAttempt(t *testing.T, name string, cfg []byte, output, result string) progressRun {
	t.Helper()
	home := t.TempDir()
	id := "attempt-" + name
	cardID := "card-" + name
	work := filepath.Join(home, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if cfg != nil {
		if err := os.WriteFile(filepath.Join(home, "config.json"), cfg, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ch := model.Channel{ID: "ch1", Runner: model.RunnerFake, Health: model.HealthOK, Tier: model.TierT2, Family: "fake", Models: []string{"fake"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: cardID, Kind: model.KindDev, Status: model.CardReady, Title: "t", Objective: "o"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "attempts", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hard-duration"), []byte("30s"), 0o644); err != nil {
		t.Fatal(err)
	}
	script, err := json.Marshal(map[string]any{
		"attempts": map[string]any{
			"0": map[string]any{"output": output, "result": result},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "script.json"), script, 0o644); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(home, "prompt.md")
	if err := os.WriteFile(prompt, []byte("prompt body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: id, Card: cardID, Index: 0,
		Route:      model.Route{Channel: "ch1", Model: "fake"},
		Worktree:   work,
		BaseCommit: strings.Repeat("a", 40),
		PromptPath: prompt,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Run(WithWorkspace(context.Background(), workspace.Stub{}), home, id); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	gotAttempt, err := db.GetAttempt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	gotCard, err := db.GetCard(ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := db.ListEvents(ctx, "attempt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	cards, err := db.ListCards(ctx, "o")
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(work, ".cardex-result.md"))
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	var blocked progressRecord
	var saw bool
	var payload string
	for _, ev := range events {
		types = append(types, ev.Type)
		if ev.Type == progressEventBlocked {
			saw = true
			payload = string(ev.Data)
			if err := json.Unmarshal(ev.Data, &blocked); err != nil {
				t.Fatal(err)
			}
		}
	}
	slices.Sort(types)
	exit := -1
	if gotAttempt.Exit != nil {
		exit = *gotAttempt.Exit
	}
	return progressRun{
		types: strings.Join(types, ","), result: string(body), outcome: string(gotAttempt.Outcome),
		class: string(gotAttempt.ErrorClass), exit: exit, tokens: gotAttempt.Usage.Tokens,
		status: string(gotCard.Status), cards: len(cards), blocked: saw,
		candidate: blocked.Candidate, cardID: blocked.CardID, attemptID: blocked.AttemptID, payload: payload,
	}
}

func progressFixture(t *testing.T, cardID, attemptID string, index int) (*store.Store, model.Card, model.Attempt) {
	t.Helper()
	db, attempt := progressDB(t, cardID, attemptID, index)
	card, err := db.GetCard(context.Background(), cardID)
	if err != nil {
		t.Fatal(err)
	}
	return db, card, attempt
}

func progressDB(t *testing.T, cardID, attemptID string, index int) (*store.Store, model.Attempt) {
	t.Helper()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	work := filepath.Join(home, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: cardID, Kind: model.KindDev, Status: model.CardReady, Title: "t", Objective: "o"}
	if err := db.CreateCard(context.Background(), &card); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: attemptID, Card: cardID, Index: index, Worktree: work,
		BaseCommit: strings.Repeat("a", 40),
	}
	if err := db.CreateAttempt(context.Background(), &attempt); err != nil {
		t.Fatal(err)
	}
	return db, attempt
}

func progressLine(t *testing.T, kind string, cont bool, blocker string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		progressEventWire:  kind,
		"phase":            "implementation",
		"category":         "design",
		"completed":        "survey",
		"blocker":          blocker,
		"evidence_refs":    []string{"notes/timeout.txt"},
		"requested_action": "design",
		"can_continue":     cont,
		"candidate":        strings.Repeat("b", 40),
		"candidate_status": "passed",
		"card_id":          "forged-card",
		"attempt_id":       "forged-attempt",
		"status":           "done",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func progressKind(t *testing.T, db *store.Store, attemptID, kind string) model.Event {
	t.Helper()
	got := progressKinds(t, db, attemptID, kind)
	if len(got) != 1 {
		t.Fatalf("%s events %d", kind, len(got))
	}
	return got[0]
}

func progressKinds(t *testing.T, db *store.Store, attemptID, kind string) []model.Event {
	t.Helper()
	events, err := db.ListEvents(context.Background(), "attempt:"+attemptID)
	if err != nil {
		t.Fatal(err)
	}
	var got []model.Event
	for _, ev := range events {
		if ev.Type == kind {
			got = append(got, ev)
		}
	}
	return got
}

func progressFamily(t *testing.T, db *store.Store, attemptID string) []model.Event {
	t.Helper()
	var got []model.Event
	for _, kind := range []string{progressEventProgress, progressEventBlocked, progressEventDecisionRequired} {
		got = append(got, progressKinds(t, db, attemptID, kind)...)
	}
	return got
}

func assertProgressFields(t *testing.T, raw []byte) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"card_id", "attempt_id", "phase", "category", "completed", "blocker", "evidence_refs", "requested_action", "can_continue", "candidate"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing %s in %s", key, raw)
		}
	}
	for key := range fields {
		switch key {
		case "card_id", "attempt_id", "phase", "category", "completed", "blocker", "evidence_refs", "requested_action", "can_continue", "candidate":
		default:
			t.Fatalf("unexpected field %s", key)
		}
	}
}

func TestProgressNoticeSwitch(t *testing.T) {
	line := progressLine(t, progressEventBlocked, false, "switch blocker")
	for _, body := range []string{"", "{", `{"engines":{}}`, `{"progress_events":false}`} {
		home, db, card, attempt := noticeFixture(t, "", "on")
		if body != "" {
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writeProgress(t, loadConfig(home), db, attempt, line)
		if n := len(progressFamily(t, db, attempt.ID)); n != 0 {
			t.Fatalf("config %q stored %d events", body, n)
		}
		if n := len(listNotices(t, db)); n != 0 {
			t.Fatalf("config %q queued %d notices", body, n)
		}
		assertCardUntouched(t, db, card)
	}

	home, db, card, attempt := noticeFixture(t, "", "on")
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"progress_events":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(home)
	writeProgress(t, cfg, db, attempt, line)
	writeProgress(t, cfg, db, attempt, line)
	writeProgress(t, cfg, db, attempt, progressLine(t, progressEventProgress, true, "still working"))
	if len(progressKinds(t, db, attempt.ID, progressEventBlocked)) != 1 {
		t.Fatal("open switch did not keep one blocked event")
	}
	if len(progressKinds(t, db, attempt.ID, progressEventProgress)) != 1 {
		t.Fatal("progress event was not recorded")
	}
	states := listNotices(t, db)
	if len(states) != 1 || mustNotice(t, states[0].Payload).Status != progressEventBlocked {
		t.Fatalf("open switch notices %+v", states)
	}
	assertCardUntouched(t, db, card)
}

func TestProgressNoticeBindsHostIdentity(t *testing.T) {
	_, db, card, attempt := noticeFixture(t, "", "on")
	ctx := context.Background()
	if err := db.CreateQuestion(ctx, &model.Question{
		ID: "q-unrelated", Objective: card.Objective, Scope: card.ID, ScopeKind: "card",
		Kind: model.QuestionCustom, Text: "do not bind this",
	}); err != nil {
		t.Fatal(err)
	}
	head := commitProgressRepo(t, attempt.Worktree)
	blocked := progressLine(t, progressEventBlocked, false, "cannot continue")
	forgedAgain := strings.Replace(blocked, strings.Repeat("b", 40), strings.Repeat("d", 40), 1)
	if !acceptProgressLine(ctx, db, attempt, []byte(blocked)) {
		t.Fatal("blocked event rejected")
	}
	if acceptProgressLine(ctx, db, attempt, []byte(blocked)) || acceptProgressLine(ctx, db, attempt, []byte(forgedAgain)) {
		t.Fatal("duplicate blocked event stored")
	}
	current := attempt
	current.ID = "a2"
	current.Index = 1
	if err := db.CreateAttempt(ctx, &current); err != nil {
		t.Fatal(err)
	}
	late := progressLine(t, progressEventBlocked, false, "stale blocker")
	if acceptProgressLine(ctx, db, attempt, []byte(late)) {
		t.Fatal("old attempt stored a late event")
	}
	decision := progressLine(t, progressEventDecisionRequired, true, "need a decision")
	if !acceptProgressLine(ctx, db, current, []byte(decision)) {
		t.Fatal("decision event rejected")
	}
	if acceptProgressLine(ctx, db, current, []byte(decision)) {
		t.Fatal("duplicate decision stored")
	}
	if !acceptProgressLine(ctx, db, current, []byte(progressLine(t, progressEventProgress, true, "still working"))) {
		t.Fatal("progress event rejected")
	}
	if len(progressKinds(t, db, attempt.ID, progressEventBlocked)) != 1 || len(progressKinds(t, db, attempt.ID, progressEventDecisionRequired)) != 0 {
		t.Fatal("old attempt events changed")
	}
	if len(progressKinds(t, db, current.ID, progressEventDecisionRequired)) != 1 || len(progressKinds(t, db, current.ID, progressEventProgress)) != 1 {
		t.Fatal("current attempt lost an event")
	}
	if len(progressKinds(t, db, current.ID, progressEventBlocked)) != 0 {
		t.Fatal("progress line became a notice")
	}

	states := listNotices(t, db)
	if len(states) != 2 {
		t.Fatalf("notices %d", len(states))
	}
	gotBlocked := mustNotice(t, states[0].Payload)
	gotDecision := mustNotice(t, states[1].Payload)
	if gotBlocked.Status != progressEventBlocked || gotDecision.Status != progressEventDecisionRequired {
		t.Fatalf("kinds %+v %+v", gotBlocked, gotDecision)
	}
	for _, got := range []store.LifecyclePayload{gotBlocked, gotDecision} {
		if got.CardID != card.ID || got.Candidate != head || got.SHA != head || got.Category != "design" || got.Model != "" {
			t.Fatalf("identity %+v head %s", got, head)
		}
		if got.QuestionID != "" || got.NextCommand != "cardex --json card show --brief -- c1" {
			t.Fatalf("next step %+v", got)
		}
		raw := states[0].Payload + states[1].Payload
		if strings.Contains(raw, "forged-card") || strings.Contains(raw, "forged-attempt") || strings.Contains(raw, strings.Repeat("b", 40)) || strings.Contains(raw, `"status":"done"`) || strings.Contains(raw, "candidate_status") {
			t.Fatalf("forged claim in notice %s", raw)
		}
	}
	if gotBlocked.AttemptID != attempt.ID || gotBlocked.Blocker != "cannot continue" || gotBlocked.RequestedAction != "design" || gotBlocked.Reason != "cannot continue" {
		t.Fatalf("blocked notice %+v", gotBlocked)
	}
	if gotDecision.AttemptID != current.ID || gotDecision.Blocker != "need a decision" || gotDecision.RequestedAction != "design" || gotDecision.Reason != "design" {
		t.Fatalf("decision notice %+v", gotDecision)
	}
	freshAttempt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || freshAttempt.HeadCommit != "" || freshAttempt.BaseCommit != attempt.BaseCommit {
		t.Fatalf("attempt commits changed %+v %v", freshAttempt, err)
	}
	questions, err := db.ListQuestions(ctx, card.Objective)
	if err != nil || len(questions) != 1 || questions[0].ID != "q-unrelated" {
		t.Fatalf("questions %+v %v", questions, err)
	}
	assertCardUntouched(t, db, card)
}

func TestProgressNoticeSurvivesConcurrentWriter(t *testing.T) {
	home, db, card, attempt := noticeFixture(t, "", "on")
	side := openProgressSide(t, home)
	line := progressLine(t, progressEventBlocked, false, "lock blocker")
	ready := make(chan struct{})
	finished := make(chan error, 1)
	progressReadBarrier = func() {
		close(ready)
		var err error
		select {
		case err = <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("side write did not finish before the progress insert")
		}
		if err == nil {
			t.Fatal("side connection committed after the progress read and before the write")
		}
		if !progressSideBusy(err) {
			t.Fatalf("side write: %v", err)
		}
	}
	t.Cleanup(func() { progressReadBarrier = nil })
	go func() {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			finished <- context.DeadlineExceeded
			return
		}
		finished <- insertProgressSideProbe(side)
	}()
	if !acceptProgressLine(context.Background(), db, attempt, []byte(line)) {
		t.Fatal("blocked event was dropped while another connection wrote")
	}
	if n := len(progressKinds(t, db, attempt.ID, progressEventBlocked)); n != 1 {
		t.Fatalf("blocked events %d", n)
	}
	states := listNotices(t, db)
	if len(states) != 1 || mustNotice(t, states[0].Payload).Status != progressEventBlocked {
		t.Fatalf("notices %+v", states)
	}
	if err := insertProgressSideProbe(side); err != nil {
		t.Fatal(err)
	}
	var probes int
	if err := side.QueryRow(`SELECT COUNT(*) FROM events WHERE id=?`, progressSideProbeID).Scan(&probes); err != nil {
		t.Fatal(err)
	}
	if probes != 1 {
		t.Fatalf("side writes %d", probes)
	}
	assertCardUntouched(t, db, card)
}

func TestProgressNoticeFollowsLifecycleSwitch(t *testing.T) {
	line := progressLine(t, progressEventBlocked, false, "gate")
	cases := []struct {
		project   string
		objective string
		want      int
	}{
		{project: "", objective: "", want: 0},
		{project: "on", objective: "off", want: 0},
		{project: "on", objective: "", want: 1},
		{project: "", objective: "on", want: 1},
	}
	for _, tc := range cases {
		_, db, card, attempt := noticeFixture(t, tc.project, tc.objective)
		if !acceptProgressLine(context.Background(), db, attempt, []byte(line)) {
			t.Fatalf("events %q/%q rejected the event", tc.project, tc.objective)
		}
		if n := len(listNotices(t, db)); n != tc.want {
			t.Fatalf("events %q/%q notices %d, want %d", tc.project, tc.objective, n, tc.want)
		}
		if len(progressKinds(t, db, attempt.ID, progressEventBlocked)) != 1 {
			t.Fatalf("events %q/%q did not keep the event", tc.project, tc.objective)
		}
		assertCardUntouched(t, db, card)
	}
}

const progressSideProbeID = "e-progress-side"

func openProgressSide(t *testing.T, home string) *sql.DB {
	t.Helper()
	u := url.URL{Path: filepath.ToSlash(filepath.Join(home, "cardex.db"))}
	side, err := sql.Open("sqlite", "file:"+u.EscapedPath()+"?_pragma=busy_timeout(100)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = side.Close() })
	side.SetMaxOpenConns(1)
	var busy int
	if err := side.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if busy > 1000 {
		t.Fatalf("side busy_timeout %d", busy)
	}
	return side
}

func insertProgressSideProbe(side *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := side.ExecContext(ctx, `INSERT INTO events(id, ts, entity, event_type, data) VALUES (?,?,?,?,?)`,
		progressSideProbeID, time.Now().UTC().Format(time.RFC3339Nano), "probe:writer", "side_write", "{}")
	return err
}

func progressSideBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

func noticeFixture(t *testing.T, projectEvents, objectiveEvents string) (string, *store.Store, model.Card, model.Attempt) {
	t.Helper()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.CreateProject(ctx, &model.Project{
		ID: "p1", RepoPath: home, TestCmd: "true", DesignDir: "docs",
		ForbiddenPaths: []string{}, Events: projectEvents,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{
		ID: "o1", Project: "p1", Title: "obj", Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
		Origin: "file:box", Status: model.ObjectiveActive, IntegrationBranch: "cardex/o1/main",
		Events: objectiveEvents,
	}); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "t", Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(home, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: "a1", Card: card.ID, Index: 0, Worktree: work,
		BaseCommit: strings.Repeat("a", 40),
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	return home, db, card, attempt
}

func writeProgress(t *testing.T, cfg fileConfig, db *store.Store, attempt model.Attempt, line string) {
	t.Helper()
	buf := &bytes.Buffer{}
	payload := []byte(line + "\n")
	sink, tap := executorOutput(buf, cfg, context.Background(), db, attempt)
	if _, err := sink.Write(payload); err != nil {
		t.Fatal(err)
	}
	if tap != nil {
		tap.flush()
	}
	if !bytes.Equal(buf.Bytes(), payload) {
		t.Fatalf("output changed %q", buf.Bytes())
	}
}

func listNotices(t *testing.T, db *store.Store) []store.LifecycleState {
	t.Helper()
	states, err := db.ListLifecycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func mustNotice(t *testing.T, raw string) store.LifecyclePayload {
	t.Helper()
	var payload store.LifecyclePayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("payload %s: %v", raw, err)
	}
	return payload
}

func assertCardUntouched(t *testing.T, db *store.Store, card model.Card) {
	t.Helper()
	fresh, err := db.GetCard(context.Background(), card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Status != model.CardReady || fresh.Kind != model.KindDev || fresh.ID != card.ID {
		t.Fatalf("card changed %+v", fresh)
	}
	cards, err := db.ListCards(context.Background(), card.Objective)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || cards[0].Kind != model.KindDev {
		t.Fatalf("cards %+v", cards)
	}
}

func commitProgressRepo(t *testing.T, dir string) string {
	t.Helper()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=cardex", "GIT_AUTHOR_EMAIL=cardex@cardex.invalid",
			"GIT_COMMITTER_NAME=cardex", "GIT_COMMITTER_EMAIL=cardex@cardex.invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "README")
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "seed")
	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}
