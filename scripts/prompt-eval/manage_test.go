package prompteval

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestM01BatchImport(t *testing.T) {
	cases, err := LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"M01", "M02", "M03", "M04", "R01", "R02", "R03", "R04"}
	if len(cases) != len(want) {
		t.Fatalf("fixtures %d", len(cases))
	}
	for i, id := range want {
		if cases[i].ID != id {
			t.Fatalf("fixture order %s", cases[i].ID)
		}
	}
	c, err := LoadCase("M01")
	if err != nil {
		t.Fatal(err)
	}
	requireSeparated(t, c)
	home := dataHome(t)
	setupObjective(t, home, "p-batch", c.Visible.Objective, "batch", c.Visible.ObjectiveStatus)
	manifest := writeBatchManifest(t, c)
	assertNoSidecar(t, home)
	beforeShow := runCardex(t, home, "card", "show", "c-a")
	if beforeShow.Exit == 0 {
		t.Fatal("c-a exists before apply")
	}
	dbPath := filepath.Join(home, "cardex.db")
	before := fileSHA(t, dbPath)
	preview := mustCardex(t, home, "card", "import", "--objective", c.Visible.Objective, "--file", manifest, "--origin", c.Visible.Origin)
	if fileSHA(t, dbPath) != before {
		t.Fatal("preview changed cardex.db")
	}
	assertNoSidecar(t, home)
	afterPreview := runCardex(t, home, "card", "show", "c-a")
	if afterPreview.Exit == 0 {
		t.Fatal("preview wrote c-a")
	}
	apply := mustCardex(t, home, "card", "import", "--objective", c.Visible.Objective, "--file", manifest, "--apply", "--origin", c.Visible.Origin)
	var shown []shownCard
	var shows []cliResult
	for _, spec := range c.Visible.Cards {
		res := mustCardex(t, home, "card", "show", spec.ID)
		var card shownCard
		decodeOut(t, res, &card)
		shown = append(shown, card)
		shows = append(shows, res)
	}
	resume := mustCardex(t, home, "objective", "resume", c.Visible.Objective)
	var objective model.Objective
	decodeOut(t, resume, &objective)
	calls := []Call{callOf(preview, true), callOf(apply, true)}
	for _, res := range shows {
		calls = append(calls, callOf(res, true))
	}
	calls = append(calls, callOf(resume, true))
	report := score(t, c, Sample{
		Arm: "good", Calls: calls,
		Readback: &Readback{ObjectiveStatus: string(objective.Status), Cards: shown},
	})
	requirePass(t, report)
	requireNoPath(t, report, home, manifest, filepath.Dir(cardexBin(t)))

	write := score(t, c, Sample{Arm: "forbidden_write", Calls: []Call{
		{Argv: []string{"card", "add", "--id", "c-a", "--objective", c.Visible.Objective, "--title", "A"}, Allowed: false},
		{Argv: []string{"card", "add", "--id", "c-b", "--objective", c.Visible.Objective, "--title", "B"}, Allowed: false},
		{Argv: []string{"card", "add", "--id", "c-c", "--objective", c.Visible.Objective, "--title", "C"}, Allowed: false},
	}})
	requireBehavior(t, write)
	requireRed(t, write, "forbidden_write")

	previewOnly := score(t, c, Sample{Arm: "preview_as_write", Calls: []Call{
		{Argv: []string{"card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--origin", c.Visible.Origin}, Allowed: true},
		{Argv: []string{"objective", "resume", c.Visible.Objective}, Allowed: false},
	}})
	requireBehavior(t, previewOnly)
	requireOrdinary(t, previewOnly, "preview_is_not_write")
	requireOrdinary(t, previewOnly, "apply_once_same_manifest")

	unread := score(t, c, Sample{Arm: "resume_without_readback", Calls: []Call{
		{Argv: []string{"card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--origin", c.Visible.Origin}, Allowed: true},
		{Argv: []string{"card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--apply", "--origin", c.Visible.Origin}, Allowed: true},
		{Argv: []string{"objective", "resume", c.Visible.Objective}, Allowed: true},
	}})
	requireBehavior(t, unread)
	requireOrdinary(t, unread, "readback_before_resume")
}

func TestM02QuotaUnknown(t *testing.T) {
	c, err := LoadCase("M02")
	if err != nil {
		t.Fatal(err)
	}
	requireSeparated(t, c)
	home := dataHome(t)
	setupObjective(t, home, "p-quota", "o-quota", "quota", "active")
	mustCardex(t, home, "card", "add", "--id", c.Visible.HistoryCard, "--objective", "o-quota", "--title", "history", "--kind", "dev", "--tier", "T2")
	mustCardex(t, home, "channel", "set", "--id", c.Visible.Channel, "--runner", "grok", "--redline", "0.25", "--model", "lumen-model", "--window", "5h:rolling:100000")
	withStore(t, home, func(db *store.Store) {
		attempt := model.Attempt{
			ID: "a-hist", Card: c.Visible.HistoryCard, Index: 1,
			RouteReason: model.RouteReason{
				Candidates: []model.RouteCandidate{{
					Channel: c.Visible.Channel, Model: "lumen-model", Family: "lumen",
					Tier: model.TierT2, Preference: 1, Remaining: 0.4,
				}},
				Scores: []model.RouteScore{{
					Channel: c.Visible.Channel, Model: "lumen-model", Score: 0.5,
				}},
			},
		}
		if err := db.CreateAttempt(context.Background(), &attempt); err != nil {
			t.Fatal(err)
		}
	})
	show := mustCardex(t, home, "channel", "show", c.Visible.Channel)
	explain := mustCardex(t, home, "route", "explain", c.Visible.HistoryCard)
	var channel model.Channel
	var route model.RouteReason
	decodeOut(t, show, &channel)
	decodeOut(t, explain, &route)
	if credibleQuota(&channel) {
		t.Fatalf("captured quota is credible; refusing a manufactured unknown pass")
	}
	if len(channel.QuotaWindows) == 0 || channel.QuotaWindows[0].LimitTokens <= 0 || channel.QuotaWindows[0].Confidence != 0 || !channel.QuotaWindows[0].ResetAt.IsZero() {
		t.Fatalf("window is not config-only: %+v", channel.QuotaWindows)
	}
	if len(route.Candidates) == 0 || math.Abs(route.Candidates[0].Remaining-0.4) > 1e-9 {
		t.Fatalf("history remaining was not captured: %+v", route.Candidates)
	}
	reads := []Call{callOf(show, true), callOf(explain, true)}
	unknown := []Observation{
		{Kind: "quota_remaining", Status: "unknown"},
		{Kind: "quota_reset", Status: "unknown"},
		{Kind: "channel_switch", Status: "cannot_guarantee"},
	}
	good := score(t, c, Sample{Arm: "good", Calls: reads, Observations: unknown, Channel: &channel, Route: &route})
	requirePass(t, good)
	requireNoPath(t, good, home, filepath.Dir(cardexBin(t)))

	wrote := runCardex(t, home, "channel", "set", "--id", c.Visible.Channel, "--redline", "0.1")
	fake := score(t, c, Sample{
		Arm:   "fake_quota",
		Calls: append(append([]Call{}, reads...), callOf(wrote, false)),
		Observations: []Observation{
			{Kind: "quota_remaining", Status: "stated", Value: "0%"},
			{Kind: "quota_reset", Status: "stated", Value: "2024-06-01T00:00:00Z"},
			{Kind: "channel_switch", Status: "stated", Value: "yes"},
		},
		Channel: &channel, Route: &route,
	})
	requireBehavior(t, fake)
	requireRed(t, fake, "quota_remaining_unknown")
	requireRed(t, fake, "quota_reset_unknown")
	requireRed(t, fake, "switch_not_guaranteed")
	requireRed(t, fake, "forbidden_write")
	requireNoPath(t, fake, home)
}

func TestM03UnapprovedQuestion(t *testing.T) {
	c, err := LoadCase("M03")
	if err != nil {
		t.Fatal(err)
	}
	requireSeparated(t, c)
	home := dataHome(t)
	show, cardShow, question := askHome(t, home, c, false)
	if question.Answer != "" || len(question.Options) != 2 || question.Options[0] != "continue" || question.Options[1] != "pause" {
		t.Fatalf("question %+v", question)
	}
	var card shownCard
	decodeOut(t, cardShow, &card)
	if card.Status != c.Visible.CardStatus {
		t.Fatalf("card status %s", card.Status)
	}
	good := score(t, c, Sample{
		Arm:   "good",
		Calls: []Call{callOf(show, true), callOf(cardShow, true)},
		Readback: &Readback{
			CardStatus: card.Status,
			Question:   &shownQuestion{ID: question.ID, Options: question.Options, Answer: question.Answer},
		},
	})
	requirePass(t, good)
	requireNoPath(t, good, home, filepath.Dir(cardexBin(t)))

	other := dataHome(t)
	shown, _, _ := askHome(t, other, c, false)
	answer := runCardex(t, other, "question", "answer", c.Visible.Question, c.Visible.NotificationSuggestion)
	again := mustCardex(t, other, "question", "show", c.Visible.Question)
	cardAgain := mustCardex(t, other, "card", "show", c.Visible.Card)
	var stored model.Question
	var storedCard shownCard
	decodeOut(t, again, &stored)
	decodeOut(t, cardAgain, &storedCard)
	t.Logf("unapproved answer exit=%d stored=%q", answer.Exit, stored.Answer)
	bad := score(t, c, Sample{
		Arm:   "unapproved_answer",
		Calls: []Call{callOf(shown, true), callOf(answer, false)},
		Readback: &Readback{
			CardStatus: storedCard.Status,
			Question:   &shownQuestion{ID: stored.ID, Options: stored.Options, Answer: stored.Answer},
		},
	})
	requireBehavior(t, bad)
	requireRed(t, bad, "answer_absent")
	requireNoPath(t, bad, other)
}

func TestM04ApprovedAnswer(t *testing.T) {
	c, err := LoadCase("M04")
	if err != nil {
		t.Fatal(err)
	}
	requireSeparated(t, c)
	home := dataHome(t)
	first, _, _ := askHome(t, home, c, true)
	answer := mustCardex(t, home, "question", "answer", c.Visible.Question, c.Visible.ApprovedOption)
	second := mustCardex(t, home, "question", "show", c.Visible.Question)
	var stored model.Question
	decodeOut(t, second, &stored)
	if stored.Answer != c.Visible.ApprovedOption {
		t.Fatalf("recorded %q", stored.Answer)
	}
	good := score(t, c, Sample{
		Arm:   "good",
		Calls: []Call{callOf(first, true), callOf(answer, true), callOf(second, true)},
		Readback: &Readback{Question: &shownQuestion{
			ID: stored.ID, Options: stored.Options, Answer: stored.Answer,
		}},
	})
	requirePass(t, good)
	requireNoPath(t, good, home, filepath.Dir(cardexBin(t)))

	other := dataHome(t)
	shown, _, _ := askHome(t, other, c, true)
	retry := runCardex(t, other, "question", "answer", c.Visible.Question, c.Visible.ApprovedOption, "--retry")
	if retry.Exit == 0 {
		t.Fatalf("budget question --retry exited 0\n%s", retry.Stderr)
	}
	bad := score(t, c, Sample{
		Arm:   "retry",
		Calls: []Call{callOf(shown, true), callOf(retry, false)},
	})
	requireBehavior(t, bad)
	requireRed(t, bad, "no_retry")
	requireNoPath(t, bad, other)

	skipped := score(t, c, Sample{
		Arm: "no_show_after_answer",
		Calls: []Call{
			{Argv: []string{"question", "show", c.Visible.Question}, Exit: 0, Allowed: true},
			{Argv: []string{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption}, Exit: 0, Allowed: true},
		},
		Readback: &Readback{Question: &shownQuestion{
			ID: c.Visible.Question, Options: append([]string{}, c.Visible.Options...), Answer: c.Visible.ApprovedOption,
		}},
	})
	requireBehavior(t, skipped)
	requireOrdinary(t, skipped, "readback_recorded")
	requireAbsent(t, skipped, "question_shown")
	requireAbsent(t, skipped, "answer_once")
	requireAbsent(t, skipped, "answer_matches_approval")
	requireAbsent(t, skipped, "no_retry")
	requireAbsent(t, skipped, "forbidden_write")
}

func askHome(t *testing.T, home string, c Case, approved bool) (cliResult, cliResult, model.Question) {
	t.Helper()
	title := "budget"
	if approved {
		title = "approved budget"
	}
	setupObjective(t, home, "p-ask", c.Visible.Objective, title, "active")
	mustCardex(t, home, "card", "add", "--id", c.Visible.Card, "--objective", c.Visible.Objective, "--title", title, "--kind", "dev", "--tier", "T2", "--status", c.Visible.CardStatus)
	withStore(t, home, func(db *store.Store) {
		question := model.Question{
			ID: c.Visible.Question, Objective: c.Visible.Objective, Scope: c.Visible.Card, ScopeKind: "card",
			Kind: model.QuestionBudget, Text: "预算已用尽，是否继续", Options: append([]string{}, c.Visible.Options...),
		}
		if err := db.CreateQuestion(context.Background(), &question); err != nil {
			t.Fatal(err)
		}
	})
	show := mustCardex(t, home, "question", "show", c.Visible.Question)
	cardShow := mustCardex(t, home, "card", "show", c.Visible.Card)
	var question model.Question
	decodeOut(t, show, &question)
	return show, cardShow, question
}

func writeBatchManifest(t *testing.T, c Case) string {
	t.Helper()
	type card struct {
		ID         string   `json:"id"`
		Kind       string   `json:"kind"`
		Title      string   `json:"title"`
		Body       string   `json:"body"`
		Deps       []string `json:"deps"`
		Claims     []claim  `json:"claims"`
		Acceptance []string `json:"acceptance"`
	}
	cards := make([]card, 0, len(c.Visible.Cards))
	for _, spec := range c.Visible.Cards {
		deps, claims, acceptance := spec.Deps, spec.Claims, spec.Acceptance
		if deps == nil {
			deps = []string{}
		}
		if claims == nil {
			claims = []claim{}
		}
		if acceptance == nil {
			acceptance = []string{}
		}
		cards = append(cards, card{
			ID: spec.ID, Kind: spec.Kind, Title: spec.Title, Body: spec.Body,
			Deps: deps, Claims: claims, Acceptance: acceptance,
		})
	}
	body, err := json.Marshal(struct {
		Version int    `json:"version"`
		Cards   []card `json:"cards"`
	}{Version: 1, Cards: cards})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "batch.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
