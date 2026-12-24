package loop

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func api2CompletionFixture(t *testing.T) (*fx, string, string) {
	t.Helper()
	repo, main := integrationRepo(t)
	literal, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	repo = literal
	gitRun(t, repo, "config", "maintenance.auto", "false") // control idle state in this temporary fixture
	gitRun(t, repo, "checkout", "--detach", "main")
	f := newFx(t, model.ModeAuto)
	f.pointRepo(repo)
	f.setCommands([]string{"test -f marker"})
	f.card(model.Card{ID: "finished", Status: model.CardMerged})
	return f, repo, main
}

func api2StandaloneCard(f *fx, edit func(*model.Card)) model.Card {
	f.t.Helper()
	card := model.Card{
		ID: "isolated-comparison", Objective: f.obj.ID, Kind: model.KindResearch, Title: "optional comparison", Body: "synthetic fixture question",
		Status: model.CardReady, Channel: "isolated-fixture", Model: "synthetic-fixture", Requires: []string{model.RequireStrictComparison},
	}
	if edit != nil {
		edit(&card)
	}
	if err := f.db.CreateCard(f.ctx, &card); err != nil {
		f.t.Fatal(err)
	}
	return card
}

func api2HoldPreparedCard(f *fx, card model.Card) {
	f.t.Helper()
	binding := strings.Repeat("b", 64)
	ch := model.Channel{ID: card.Channel, Runner: model.RunnerClaude, Health: model.HealthDegraded, Models: []string{card.Model},
		EngineProfile: "anthropic-compatible:fixture@" + binding}
	if err := f.db.CreateChannel(f.ctx, &ch); err != nil {
		f.t.Fatal(err)
	}
	_, input := card.ComparisonInput()
	a := model.Attempt{ID: "old-prepared-comparison", Card: card.ID, Route: model.Route{Channel: card.Channel, Model: card.Model},
		RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{Runner: model.RunnerClaude,
			Channel: card.Channel, Model: card.Model, CompatibleBindingID: binding, StrictComparison: true, ComparisonInputDigest: input}}}
	if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
		f.t.Fatal(err)
	}
	got, err := f.db.GetAttempt(f.ctx, a.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.RefuseDisabledComparison(f.ctx, f.mustCard(card.ID), got, f.objective(), time.Now()); err != nil {
		f.t.Fatal(err)
	}
}

func api2HoldUnlaunchedCard(f *fx, card model.Card) {
	f.t.Helper()
	// The scheduler's ordinary pre-launch compatibility hold writer.
	if err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
		current, err := f.db.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		return f.db.MarkCompatibleCardHeld(ctx, current)
	}); err != nil {
		f.t.Fatal(err)
	}
}

func api2CompletionDependency(f *fx, card model.Card, cross bool, implicitReview bool) model.Card {
	f.t.Helper()
	objective := f.obj.ID
	if cross {
		obj := f.objective()
		obj.ID = "dependent-objective"
		if err := f.db.CreateObjective(f.ctx, &obj); err != nil {
			f.t.Fatal(err)
		}
		objective = obj.ID
	}
	dependent := model.Card{ID: "finished-dependent", Objective: objective, Kind: model.KindDev, Status: model.CardDone,
		Title: "linked fixture", Deps: []string{card.ID}}
	if implicitReview {
		dependent.ID, dependent.Kind, dependent.Deps = "rv-"+card.ID, model.KindReview, nil
	}
	if err := f.db.CreateCard(f.ctx, &dependent); err != nil {
		f.t.Fatal(err)
	}
	return dependent
}

func TestAPI2OptionalComparisonDoesNotBlockAutomaticObjective(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		name := "unstarted"
		if prepared {
			name = "prepared-historical-no-wire"
		}
		t.Run(name, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			card := api2StandaloneCard(f, nil)
			if prepared {
				api2HoldPreparedCard(f, card)
			} else {
				api2HoldUnlaunchedCard(f, card)
			}
			before := f.mustCard(card.ID)
			reason := model.CompatibleRuntimeHold
			if prepared {
				reason = store.StrictComparisonDisabled
			}
			if before.Status != model.CardNeedsInput || before.WaitReason != reason {
				t.Fatalf("setup did not produce a real hard hold: %+v", before)
			}
			f.step()
			questions := questionsKind(f, model.QuestionDone)
			if f.objective().Status != model.ObjectiveDoneCandidate || len(questions) != 1 || questions[0].Answer != "" {
				t.Fatal("a no-wire optional comparison blocked automatic candidate")
			}
			if gitSHA(t, repo, "main") != main {
				t.Fatal("candidate moved main before approval")
			}
			q := questions[0]
			q.Answer = "approve"
			if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
				t.Fatal(err)
			}
			api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
			if gitSHA(t, repo, "main") == main || len(f.events("merged_local")) != 0 {
				t.Fatal("approved marked objective did not verify manual integration")
			}
			after := f.mustCard(card.ID)
			if after.Status != model.CardNeedsInput || after.WaitReason != before.WaitReason {
				t.Fatalf("objective completion changed comparison visibility or availability: %+v", after)
			}
			attempts, err := f.db.ListAttempts(f.ctx, card.ID)
			if err != nil || (!prepared && len(attempts) != 0) || (prepared && len(attempts) != 1) {
				t.Fatalf("completion spawned a comparison or replaced its refusal: %d %v", len(attempts), err)
			}
			for _, a := range attempts {
				got, err := f.db.GetStrictComparisonResult(f.ctx, a.ID)
				if err != nil || got != nil || a.PID != 0 || a.Exit != nil || a.Usage != (model.Usage{}) {
					t.Fatal("completion fabricated execution, usage, or an isolated result")
				}
			}
			if _, err := os.Stat(filepath.Join(repo, "pushed-by-hook")); !os.IsNotExist(err) {
				t.Fatal("local approval pushed")
			}
		})
	}
}

func TestAPI2ExplicitOrOrdinaryWorkStillBlocksAutomaticObjective(t *testing.T) {
	for _, mode := range []string{"explicit-outbound", "explicit-inbound", "cross-objective-inbound", "implicit-review-subject",
		"ordinary-research", "node-assigned", "unrelated-needs-input", "unanswered-card-decision", "ordinary-attempt",
		"without-no-wire-witness", "path-claim", "acceptance"} {
		t.Run(mode, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			c := api2StandaloneCard(f, func(c *model.Card) {
				switch mode {
				case "ordinary-research":
					c.Requires = nil
				case "explicit-outbound":
					c.Deps = []string{"finished"}
				case "node-assigned":
					c.Node = f.node.ID
				case "path-claim":
					c.Claims = []model.Claim{{Path: "synthetic/path"}}
				case "acceptance":
					c.Acceptance = []string{"true"}
				case "unrelated-needs-input":
					c.Status, c.WaitReason = model.CardNeedsInput, "owner needs to revise the card"
				}
			})
			switch mode {
			case "explicit-inbound":
				api2CompletionDependency(f, c, false, false)
			case "cross-objective-inbound":
				api2CompletionDependency(f, c, true, false)
			case "implicit-review-subject":
				api2CompletionDependency(f, c, false, true)
			case "unanswered-card-decision":
				q := model.Question{ID: "comparison-owner-decision", Objective: f.obj.ID, Scope: c.ID, ScopeKind: "card",
					Kind: model.QuestionCustom, Text: "explicit synthetic owner decision"}
				if err := f.db.CreateQuestion(f.ctx, &q); err != nil {
					t.Fatal(err)
				}
			case "ordinary-attempt":
				f.attempt(c, 0, model.OutcomePassed, c.Channel, "foreign ordinary history")
			case "without-no-wire-witness":
				// Historical metadata without the typed event is not proof.
				_, input := c.ComparisonInput()
				a := model.Attempt{ID: "no-record", Card: c.ID, Outcome: model.OutcomeUnavailable, ErrorClass: model.ErrorUnavailable,
					ErrorExcerpt: store.StrictComparisonDisabled,
					EndedAt:      time.Now().UTC(), Route: model.Route{Channel: c.Channel, Model: c.Model},
					RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{Runner: model.RunnerClaude,
						Channel: c.Channel, Model: c.Model, StrictComparison: true, ComparisonInputDigest: input}}}
				if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "unrelated-needs-input" {
				api2HoldUnlaunchedCard(f, c)
			}
			f.step()
			if f.objective().Status != model.ObjectiveActive || len(questionsKind(f, model.QuestionDone)) != 0 ||
				gitSHA(t, repo, "main") != main {
				t.Fatal("required, unproved, or ordinary unfinished work was treated as optional")
			}
		})
	}
}

func TestAPI2NewComparisonDependencyHoldsPendingApproval(t *testing.T) {
	f, repo, main := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	qs := questionsKind(f, model.QuestionDone)
	if f.objective().Status != model.ObjectiveDoneCandidate || len(qs) != 1 {
		t.Fatal("comparison unexpectedly blocked the initial candidate")
	}
	dependent := api2CompletionDependency(f, c, true, false)
	q := qs[0]
	q.Answer = "approve"
	if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
		t.Fatal(err)
	}
	f.step()
	if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != main || len(f.events("merged_local")) != 0 {
		t.Fatal("approval merged after a new cross-objective dependency")
	}
	reopened := f.mustCard(c.ID)
	reopened.Status, reopened.WaitReason = model.CardReady, ""
	if err := f.db.UpdateCard(f.ctx, &reopened); err != nil {
		t.Fatal(err)
	}
	f.step()
	if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != main || len(f.events("merged_local")) != 0 {
		t.Fatal("approval merged while the linked comparison was reopened")
	}
	api2HoldUnlaunchedCard(f, c)
	dependent.Deps = nil
	if err := f.db.UpdateCard(f.ctx, &dependent); err != nil {
		t.Fatal(err)
	}
	api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
	if gitSHA(t, repo, "main") == main || len(f.events("merged_local")) != 0 {
		t.Fatal("released graph did not allow verified manual integration")
	}
}

func api2OpenFixtureDatabase(t *testing.T, home string) *sql.DB {
	t.Helper()
	u := url.URL{Path: filepath.ToSlash(filepath.Join(home, "cardex.db"))}
	db, err := sql.Open("sqlite", "file:"+u.EscapedPath()+"?_pragma=busy_timeout(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func api2FixtureReviewPin(f *fx, review model.Card, id string, index int, open bool, subject string, standalone bool) {
	f.t.Helper()
	a := model.Attempt{ID: id, Card: review.ID, Index: index}
	if !open {
		a.EndedAt, a.Outcome = time.Now().UTC(), model.OutcomePassed
	}
	if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
		f.t.Fatal(err)
	}
	raw, err := json.Marshal(model.PinnedReviewSubject{Subject: subject, Standalone: standalone})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "attempt:" + a.ID, Type: model.ReviewSubjectEvent, Data: raw}); err != nil {
		f.t.Fatal(err)
	}
}

func TestAPI2CompletionReadsPersistedReviewGraph(t *testing.T) {
	for _, v := range []struct {
		mode  string
		block bool
	}{
		{"changed-deps-latest-pin", true}, {"older-active-pin", true}, {"not-linked-latest", false},
		{"legacy-tab-and-nbsp", true}, {"empty-first-dep-is-implicit-review", true},
	} {
		t.Run(v.mode, func(t *testing.T) {
			f, _, _ := api2CompletionFixture(t)
			c := api2StandaloneCard(f, nil)
			review := api2CompletionDependency(f, c, true, true)
			review.Deps = []string{"outside-fixture"}
			if err := f.db.UpdateCard(f.ctx, &review); err != nil {
				t.Fatal(err)
			}
			switch v.mode {
			case "changed-deps-latest-pin":
				api2FixtureReviewPin(f, review, "linked-latest-review", 0, false, c.ID, false)
			case "older-active-pin", "not-linked-latest":
				api2FixtureReviewPin(f, review, "linked-older-review", 0, v.mode == "older-active-pin", c.ID, false)
				api2FixtureReviewPin(f, review, "unlinked-latest-review", 1, false, review.ID, true)
			case "legacy-tab-and-nbsp", "empty-first-dep-is-implicit-review":
				// The normal Store writer trims new definitions. Stage a
				// historical persisted graph to exercise read semantics too.
				dep := "\t\u00a0"
				if v.mode == "legacy-tab-and-nbsp" {
					dep += c.ID
				}
				raw, err := json.Marshal([]string{dep})
				if err != nil {
					t.Fatal(err)
				}
				db := api2OpenFixtureDatabase(t, f.home)
				if _, err := db.ExecContext(f.ctx, "UPDATE cards SET deps=? WHERE id=?", string(raw), review.ID); err != nil {
					t.Fatal(err)
				}
			}
			api2HoldUnlaunchedCard(f, c)
			f.step()
			got := f.objective().Status
			if (got == model.ObjectiveActive) != v.block || (got == model.ObjectiveDoneCandidate) == v.block {
				t.Fatalf("review graph gate mismatch: state=%s want_blocker=%t", got, v.block)
			}
		})
	}
}

func api2EnableAutoAfterApproval(t *testing.T, f *fx) {
	t.Helper()
	cfgBody := `{"objective_completion":{"projects":{"` + f.obj.Project + `":{"integration":"auto_after_approval","primary_branch":"main","acceptance_timeout":"2m"}}}}`
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAPI2LateOrdinaryWorkGuardsOnlyMarkedApproval(t *testing.T) {
	for _, marked := range []bool{false, true} {
		name := "legacy-unmarked"
		if marked {
			name = "marked-comparison-exemption"
		}
		t.Run(name, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			if marked {
				c := api2StandaloneCard(f, nil)
				api2HoldUnlaunchedCard(f, c)
			} else {
				api2EnableAutoAfterApproval(t, f)
			}
			f.step()
			qs := questionsKind(f, model.QuestionDone)
			if f.objective().Status != model.ObjectiveDoneCandidate || len(qs) != 1 {
				t.Fatal("fixture did not become a candidate")
			}
			receipts := f.events(objectiveComparisonExemptionEvent)
			if marked {
				var receipt comparisonExemption
				if len(receipts) != 1 || json.Unmarshal(receipts[0].Data, &receipt) != nil || receipt.Question != qs[0].ID ||
					len(receipt.Cards) != 1 || receipt.Cards[0] != "isolated-comparison" {
					t.Fatalf("wrong durable exemption receipt: %+v", receipts)
				}
			} else if len(receipts) != 0 {
				t.Fatal("ordinary candidacy acquired an exemption marker")
			}
			late := f.card(model.Card{ID: "late-ordinary-research", Kind: model.KindResearch, Status: model.CardReady})
			q := qs[0]
			q.Answer = "approve"
			if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
				t.Fatal(err)
			}
			f.step()
			if marked {
				if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != main || len(f.events("merged_local")) != 0 {
					t.Fatal("marked approval ignored newly unfinished ordinary research")
				}
				late.Status = model.CardDone
				if err := f.db.UpdateCard(f.ctx, &late); err != nil {
					t.Fatal(err)
				}
				api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
				if f.objective().Status != model.ObjectiveDone || gitSHA(t, repo, "main") == main || len(f.events("merged_local")) != 0 {
					t.Fatal("marked completion used the wrong integration lane")
				}
				return
			}
			// PR 6 completionScopeDigest: adding late ordinary research invalidates the preexisting
			// auto_after_approval approval and blocks local merge until re-accepted.
			if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != main || len(f.events("merged_local")) != 0 {
				t.Fatalf("legacy approval merged past newly added ordinary research: status=%s merged_local=%d", f.objective().Status, len(f.events("merged_local")))
			}
		})
	}
}

func TestAPI2PriorExemptionCardCannotDisappearBehindApproval(t *testing.T) {
	for _, mode := range []string{"deleted-with-explicit-reference", "deleted-with-pinned-review", "deleted-no-references",
		"moved-without-references", "repurposed-same-id"} {
		t.Run(mode, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			f.step()
			qs := questionsKind(f, model.QuestionDone)
			if f.objective().Status != model.ObjectiveDoneCandidate || len(qs) != 1 {
				t.Fatal("fixture did not become a candidate")
			}
			switch mode {
			case "deleted-with-explicit-reference":
				api2CompletionDependency(f, c, true, false)
			case "deleted-with-pinned-review":
				review := api2CompletionDependency(f, c, true, true)
				review.Deps = []string{"different-review-subject"}
				if err := f.db.UpdateCard(f.ctx, &review); err != nil {
					t.Fatal(err)
				}
				api2FixtureReviewPin(f, review, "pinned-after-candidacy", 0, true, c.ID, false)
			case "moved-without-references":
				destination := f.objective()
				destination.ID = "foreign-objective"
				if err := f.db.CreateObjective(f.ctx, &destination); err != nil {
					t.Fatal(err)
				}
				c.Objective = destination.ID
				if err := f.db.UpdateCard(f.ctx, &c); err != nil {
					t.Fatal(err)
				}
			case "repurposed-same-id":
				c.Requires, c.Status = nil, model.CardDone
				if err := f.db.UpdateCard(f.ctx, &c); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(mode, "deleted-") {
				if err := f.db.DeleteCard(f.ctx, c.ID); err != nil {
					t.Fatal(err)
				}
			}
			q := qs[0]
			q.Answer = "approve"
			if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
				t.Fatal(err)
			}
			f.step()
			if mode == "deleted-no-references" {
				api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
				if got := f.objective().Status; got != model.ObjectiveDone || gitSHA(t, repo, "main") == main {
					t.Fatalf("provably unreferenced deletion blocked local merge: %s", got)
				}
			} else if got := f.objective().Status; got != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != main {
				t.Fatalf("original comparison identity disappeared behind approval: %s", got)
			}
		})
	}
}

func TestAPI2ReceiptKeepsExactRawComparisonIDAndBlocksAliases(t *testing.T) {
	for _, mode := range []string{"independent-exact-id", "normalized-dependency-alias", "normalized-pinned-review-alias",
		"normalized-card-question-alias", "whitespace-only-identity"} {
		t.Run(mode, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			c := api2StandaloneCard(f, func(c *model.Card) {
				c.ID = "\tcomparison-raw\u00a0"
				if mode == "whitespace-only-identity" {
					c.ID = "\t\u00a0"
				}
			})
			alias := strings.TrimSpace(c.ID)
			switch mode {
			case "normalized-dependency-alias":
				dependent := api2CompletionDependency(f, c, true, false)
				dependent.Deps = []string{alias}
				if err := f.db.UpdateCard(f.ctx, &dependent); err != nil {
					t.Fatal(err)
				}
			case "normalized-pinned-review-alias":
				review := api2CompletionDependency(f, c, true, true)
				review.Deps = []string{"another-review-subject"}
				if err := f.db.UpdateCard(f.ctx, &review); err != nil {
					t.Fatal(err)
				}
				api2FixtureReviewPin(f, review, "normalized-subject", 0, true, alias, false)
			case "normalized-card-question-alias":
				q := model.Question{Objective: f.obj.ID, Scope: alias, ScopeKind: "card", Kind: model.QuestionCustom, Text: "synthetic decision"}
				if err := f.db.CreateQuestion(f.ctx, &q); err != nil {
					t.Fatal(err)
				}
			}
			api2HoldUnlaunchedCard(f, c)
			f.step()
			qs := questionsKind(f, model.QuestionDone)
			if mode != "independent-exact-id" {
				if len(qs) != 0 || f.objective().Status != model.ObjectiveActive || gitSHA(t, repo, "main") != main {
					t.Fatal("ambiguous ID or linkage opened an unusable approval")
				}
				return
			}
			receipts := f.events(objectiveComparisonExemptionEvent)
			var receipt comparisonExemption
			if len(qs) != 1 || len(receipts) != 1 || json.Unmarshal(receipts[0].Data, &receipt) != nil ||
				len(receipt.Cards) != 1 || receipt.Cards[0] != c.ID || receipt.Cards[0] == alias {
				t.Fatal("stored comparison identity was not preserved exactly")
			}
			q := qs[0]
			q.Answer = "approve"
			if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
				t.Fatal(err)
			}
			api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
			if f.objective().Status != model.ObjectiveDone || gitSHA(t, repo, "main") == main {
				t.Fatal("exact raw-ID approval could not be used")
			}
			if f.mustCard(c.ID).Status != model.CardNeedsInput {
				t.Fatal("comparison itself changed state")
			}
		})
	}
}

func TestAPI2CanceledOrFailedComparisonCannotSatisfyCrossObjectiveStrictDependency(t *testing.T) {
	for _, status := range []model.CardStatus{model.CardCanceled, model.CardFailed, model.CardDone, model.CardMerged} {
		t.Run(string(status), func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			f.step()
			qs := questionsKind(f, model.QuestionDone)
			if len(qs) != 1 || f.objective().Status != model.ObjectiveDoneCandidate {
				t.Fatal("independent comparison did not initially open approval")
			}
			c = f.mustCard(c.ID)
			c.Status = status
			if err := f.db.UpdateCard(f.ctx, &c); err != nil {
				t.Fatal(err)
			}
			dependent := api2CompletionDependency(f, c, true, false)
			dependent.StrictDeps, dependent.Status = true, model.CardReady
			if err := f.db.UpdateCard(f.ctx, &dependent); err != nil {
				t.Fatal(err)
			}
			q := qs[0]
			q.Answer = "approve"
			if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
				t.Fatal(err)
			}
			f.step()
			if status == model.CardDone || status == model.CardMerged {
				api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
				if f.objective().Status != model.ObjectiveDone || gitSHA(t, repo, "main") == main {
					t.Fatal("satisfied strict prerequisite blocked approval")
				}
			} else if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != main {
				t.Fatal("canceled or failed comparison silently satisfied cross-objective strict execution dependency")
			}
		})
	}
}

func TestAPI2UnreceiptedTerminalComparisonBlocksActualHandoffAndFinal(t *testing.T) {
	for _, phase := range []string{"before-handoff", "after-handoff"} {
		for _, mode := range []string{"pending-decision", "live-execution-edge"} {
			t.Run(phase+"/"+mode, func(t *testing.T) {
				f, repo, base := api2CompletionFixture(t)
				c := api2StandaloneCard(f, nil)
				api2HoldUnlaunchedCard(f, c)
				f.step()
				target := gitSHA(t, repo, "integration")
				approveComparisonFixture(t, f, pendingComparisonApproval(t, f, target, ""))
				var handoff model.Question
				if phase == "after-handoff" {
					handoff = api2FixtureArm(t, f)
					gitRun(t, repo, "switch", "main")
					gitRun(t, repo, "merge", "--ff-only", target)
					if _, err := api2Management(f).Answer(f.ctx, handoff.ID, "confirm"); err != nil {
						t.Fatal(err)
					}
				}
				late := api2StandaloneCard(f, func(c *model.Card) { c.ID = "unreceipted-terminal"; c.Status = model.CardCanceled })
				var decision model.Question
				var dependent model.Card
				if mode == "pending-decision" {
					decision = model.Question{Objective: f.obj.ID, Scope: late.ID, ScopeKind: "card", Kind: model.QuestionCustom}
					if err := f.db.CreateQuestion(f.ctx, &decision); err != nil {
						t.Fatal(err)
					}
				} else {
					dependent = api2CompletionDependency(f, late, true, false)
					dependent.Status, dependent.StrictDeps = model.CardPaused, true
					if err := f.db.UpdateCard(f.ctx, &dependent); err != nil {
						t.Fatal(err)
					}
				}
				f.step()
				f.step()
				if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(model.EventOptionalManualIntegration)) != 0 {
					t.Fatal("terminal card with open decision/strict dependency was overlooked")
				}
				if phase == "before-handoff" && (len(questionsKind(f, model.QuestionManualIntegration)) != 0 || gitSHA(t, repo, "main") != base) {
					t.Fatal("blocked graph issued action or moved primary")
				}
				if mode == "pending-decision" {
					decision.Answer = "reviewed"
					if err := f.db.UpdateQuestion(f.ctx, &decision); err != nil {
						t.Fatal(err)
					}
				} else {
					dependent.Status = model.CardCanceled
					if err := f.db.UpdateCard(f.ctx, &dependent); err != nil {
						t.Fatal(err)
					}
				}
				// Decision #7: canceled card in this objective requires a human waive/exclude disposition.
				if _, err := RecordCompletionCardDisposition(f.ctx, f.db, f.obj.ID, late.ID, "waive", "canceled comparison waived", "otto"); err != nil {
					t.Fatal(err)
				}
				if phase == "before-handoff" {
					api2FixtureFinishManual(t, f, repo, target)
				} else {
					f.step()
				}
				if f.objective().Status != model.ObjectiveDone || len(f.events(model.EventOptionalManualIntegration)) != 1 ||
					len(f.events("merged_local")) != 0 {
					t.Fatal("cleared graph did not verify exact manual history")
				}
			})
		}
	}
}

func TestAPI2TerminalComparisonOwnOpenAttemptBlocksBothPhases(t *testing.T) {
	for _, phase := range []string{"before-handoff", "before-answer", "before-final-proof"} {
		t.Run(phase, func(t *testing.T) {
			f, repo, base := api2CompletionFixture(t)
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			f.step()
			target := gitSHA(t, repo, "integration")
			approveComparisonFixture(t, f, pendingComparisonApproval(t, f, target, ""))
			var manual model.Question
			if phase != "before-handoff" {
				manual = api2FixtureArm(t, f)
			}
			if phase != "before-handoff" {
				gitRun(t, repo, "switch", "main")
				gitRun(t, repo, "merge", "--ff-only", target)
			}
			if phase == "before-final-proof" {
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err != nil {
					t.Fatal(err)
				}
			}
			late := api2StandaloneCard(f, func(c *model.Card) { c.ID = "terminal-with-open-own-attempt"; c.Status = model.CardDone })
			// Exercise real store behavior with a synthetic durable PID field;
			// this fixture never launches or signals a process.
			a := model.Attempt{Card: late.ID, Route: model.Route{Channel: late.Channel, Model: late.Model}, PID: 12345, StartedAt: time.Now()}
			if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
				t.Fatal(err)
			}
			if phase == "before-answer" {
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err == nil {
					t.Fatal("native answer ignored independently open comparison attempt")
				}
			}
			f.step()
			f.step()
			if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(model.EventOptionalManualIntegration)) != 0 {
				t.Fatal("terminal card hid its live attempt")
			}
			if phase == "before-handoff" && (gitSHA(t, repo, "main") != base || len(questionsKind(f, model.QuestionManualIntegration)) != 0) {
				t.Fatal("live attempt allowed actionable handoff")
			}
			exit := 0
			a.EndedAt, a.Exit, a.Outcome = time.Now(), &exit, model.OutcomePassed
			if err := f.db.UpdateAttempt(f.ctx, &a); err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "before-final-proof":
				f.step()
			case "before-answer":
				f.step() // the same existing prompt becomes answerable again
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err != nil {
					t.Fatal(err)
				}
				f.step()
			default:
				api2FixtureFinishManual(t, f, repo, target)
			}
			if f.objective().Status != model.ObjectiveDone || len(f.events(model.EventOptionalManualIntegration)) != 1 {
				t.Fatal("settled historical attempt needlessly blocked verified integration")
			}
		})
	}
}

func TestAPI2UnreceiptedStrictCustodyGuardsOrdinaryCompletion(t *testing.T) {
	for _, phase := range []string{"before-first-approval", "ordinary-approval-already-issued"} {
		for _, mode := range []string{"strict-done", "strict-merged", "strict-failed", "strict-canceled", "ordinary-terminal-control"} {
			t.Run(phase+"/"+mode, func(t *testing.T) {
				f, repo, base := api2CompletionFixture(t)
				api2EnableAutoAfterApproval(t, f)
				target := gitSHA(t, repo, "integration")
				askOrdinary := func() model.Question {
					t.Helper()
					qs := questionsKind(f, model.QuestionDone)
					if len(qs) != 1 || !strings.Contains(qs[0].Text, "approve to merge the integration branch locally") ||
						len(f.events(model.EventOptionalComparisonCompletion)) != 0 {
						t.Fatal("terminal-only work should use the existing ordinary approval")
					}
					return qs[0]
				}
				first := phase == "before-first-approval"
				if !first {
					f.step()
					approveComparisonFixture(t, f, askOrdinary())
				}
				strict := mode != "ordinary-terminal-control"
				status := model.CardDone
				switch mode {
				case "strict-merged":
					status = model.CardMerged
				case "strict-failed":
					status = model.CardFailed
				case "strict-canceled":
					status = model.CardCanceled
				}
				c := api2StandaloneCard(f, func(c *model.Card) {
					c.Status = status
					if !strict {
						c.Requires = nil
					}
				})
				// A synthetic durable attempt row; no OS process is launched.
				a := model.Attempt{Card: c.ID, Route: model.Route{Channel: c.Channel, Model: c.Model}, PID: 12345, StartedAt: time.Now()}
				if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
					t.Fatal(err)
				}
				f.step()
				if strict {
					wantStatus, wantQuestions := model.ObjectiveActive, 0
					if !first {
						wantStatus, wantQuestions = model.ObjectiveDoneCandidate, 1
					}
					if f.objective().Status != wantStatus || len(questionsKind(f, model.QuestionDone)) != wantQuestions ||
						gitSHA(t, repo, "main") != base || len(f.events("merged_local")) != 0 {
						t.Fatal("an unreceipted strict card with an open attempt did not block ordinary completion")
					}
					exit := 0
					a.EndedAt, a.Exit, a.Outcome = time.Now(), &exit, model.OutcomePassed
					if err := f.db.UpdateAttempt(f.ctx, &a); err != nil {
						t.Fatal(err)
					}
					if status == model.CardFailed || status == model.CardCanceled {
						// Decision #7: failed/canceled card requires a human waive/exclude disposition.
						if _, err := RecordCompletionCardDisposition(f.ctx, f.db, f.obj.ID, c.ID, "waive", "terminal strict card waived", "otto"); err != nil {
							t.Fatal(err)
						}
					}
					f.step()
				}
				if first {
					approveComparisonFixture(t, f, askOrdinary())
					f.step()
					if f.objective().Status != model.ObjectiveDone || gitSHA(t, repo, "main") != target ||
						len(f.events("merged_local")) != 1 || len(f.events(model.EventOptionalComparisonCompletion)) != 0 {
						t.Fatal("settled strict or non-strict ordinary work lost its existing completion path")
					}
					return
				}
				// PR 6 completionScopeDigest: an ordinary approval issued before card c was created
				// is bound to the earlier scope and must NOT auto-merge after the card graph changed.
				if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != base ||
					len(f.events("merged_local")) != 0 || len(f.events(model.EventOptionalComparisonCompletion)) != 0 {
					t.Fatalf("stale preexisting approval merged after card graph changed: status=%s merged_local=%d", f.objective().Status, len(f.events("merged_local")))
				}
			})
		}
	}
}

func TestAPI2OldOrdinaryApprovalDoesNotExemptNewActiveStrictCard(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	api2EnableAutoAfterApproval(t, f)
	f.step()
	qs := questionsKind(f, model.QuestionDone)
	if len(qs) != 1 || len(f.events(model.EventOptionalComparisonCompletion)) != 0 {
		t.Fatal("fixture lacks an ordinary approval")
	}
	approveComparisonFixture(t, f, qs[0])
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	if gitSHA(t, repo, "main") != base || f.objective().Status != model.ObjectiveDoneCandidate ||
		len(f.events(model.EventOptionalComparisonCompletion)) != 0 {
		t.Fatal("ordinary approval silently exempted a newly active strict comparison")
	}
	c = f.mustCard(c.ID)
	c.Status = model.CardCanceled
	if err := f.db.UpdateCard(f.ctx, &c); err != nil {
		t.Fatal(err)
	}
	// Decision #7: canceled card requires a human waive/exclude disposition.
	if _, err := RecordCompletionCardDisposition(f.ctx, f.db, f.obj.ID, c.ID, "waive", "canceled strict card waived", "otto"); err != nil {
		t.Fatal(err)
	}
	f.step()
	// PR 6 completionScopeDigest: the preexisting approval was bound before strict card c existed
	// and before its waive disposition was recorded, so it stays done_candidate without auto-merging.
	if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != base ||
		len(f.events("merged_local")) != 0 || len(f.events(model.EventOptionalComparisonCompletion)) != 0 {
		t.Fatalf("stale preexisting approval merged after strict card was added and waived: status=%s merged_local=%d", f.objective().Status, len(f.events("merged_local")))
	}
}

func TestAPI2LateExemptionRequiresNewApprovalAndSurvivesAbsence(t *testing.T) {
	const observedType = "objective_optional_comparison_exemption_observed"
	for _, phase := range []string{"before-prepare", "with-armed-prompt", "during-native-confirm", "after-native-confirm"} {
		t.Run(phase, func(t *testing.T) {
			f, repo, base := api2CompletionFixture(t)
			original := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, original)
			f.step()
			exact := gitSHA(t, repo, "integration")
			old := pendingComparisonApproval(t, f, exact, "")
			approveComparisonFixture(t, f, old)
			var manual model.Question
			if phase != "before-prepare" {
				manual = api2FixtureArm(t, f)
			}
			alreadyLanded := phase == "during-native-confirm" || phase == "after-native-confirm"
			if alreadyLanded {
				gitRun(t, repo, "switch", "main")
				gitRun(t, repo, "merge", "--ff-only", "integration")
			}
			if phase == "after-native-confirm" {
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err != nil {
					t.Fatal(err)
				}
			}
			makeLate := func() model.Card {
				t.Helper()
				c := api2StandaloneCard(f, func(c *model.Card) { c.ID = "late-exemption-fixture" })
				api2HoldUnlaunchedCard(f, c)
				return c
			}
			late := makeLate()
			if phase == "during-native-confirm" {
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err == nil {
					t.Fatal("native confirmation used a roster not authorized by its parent")
				}
			} else {
				f.step()
			}
			if len(f.events(observedType)) != 1 || len(f.events(comparisonApprovalInvalidated)) != 1 ||
				len(f.events(model.EventOptionalManualIntegration)) != 0 || len(questionsKind(f, model.QuestionDone)) != 1 {
				t.Fatal("late exemption was not durably held before further authority or completion")
			}
			if manual.ID != "" {
				got, err := f.db.GetQuestion(f.ctx, manual.ID)
				want := model.OptionalManualRetired
				if phase == "after-native-confirm" {
					want = "confirm" // historical answer itself is retained, but cannot be consumed
				}
				if err != nil || got.Answer != want {
					t.Fatalf("old handoff was not safely retired or preserved as history: %q %v", got.Answer, err)
				}
			}
			if err := f.db.DeleteCard(f.ctx, late.ID); err != nil {
				t.Fatal(err)
			}
			f.step()
			if len(questionsKind(f, model.QuestionDone)) != 1 {
				t.Fatal("an already-observed missing subject was allowed to qualify a new approval")
			}
			q := model.Question{Objective: f.obj.ID, Scope: late.ID, ScopeKind: "card", Kind: model.QuestionCustom}
			if err := f.db.CreateQuestion(f.ctx, &q); err != nil {
				t.Fatal(err)
			}
			dep := api2CompletionDependency(f, late, true, false)
			dep.Status, dep.StrictDeps = model.CardPaused, true
			if err := f.db.UpdateCard(f.ctx, &dep); err != nil {
				t.Fatal(err)
			}
			f.step()
			if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(model.EventOptionalManualIntegration)) != 0 ||
				len(questionsKind(f, model.QuestionDone)) != 1 || len(f.events(observedType)) != 1 {
				t.Fatal("missing late subject's decision or cross-objective dependency escaped custody")
			}
			if alreadyLanded {
				return // the earlier manual landing is not fresh post-approval evidence
			}
			if gitSHA(t, repo, "main") != base || len(f.events("merged_local")) != 0 {
				t.Fatal("comparison scheduler changed the primary")
			}
			if err := f.db.DeleteQuestion(f.ctx, q.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.db.DeleteCard(f.ctx, dep.ID); err != nil {
				t.Fatal(err)
			}
			makeLate()
			f.step()
			next := pendingComparisonApproval(t, f, exact, old.ID)
			s, err := loadSnap(f.ctx, f.db, f.obj.ID)
			if err != nil {
				t.Fatal(err)
			}
			rebuilt, marked := s.comparisonCompletionReceipt()
			if !marked || rebuilt.Question != next.ID || rebuilt.Supersedes != old.ID || len(rebuilt.Cards) != 2 ||
				!slices.Contains(rebuilt.Cards, original.ID) || !slices.Contains(rebuilt.Cards, late.ID) {
				t.Fatal("fresh exact approval lost an earlier exempted subject")
			}
			approveComparisonFixture(t, f, next)
			current := api2FixtureArm(t, f)
			if current.ID == manual.ID {
				t.Fatal("fresh approval reused the old manual handoff")
			}
			if err := f.db.DeleteCard(f.ctx, late.ID); err != nil {
				t.Fatal(err)
			}
			q.ID = ""
			if err := f.db.CreateQuestion(f.ctx, &q); err != nil {
				t.Fatal(err)
			}
			f.step()
			held, err := f.db.GetQuestion(f.ctx, current.ID)
			if err != nil || held.Answer != model.OptionalManualHeld {
				t.Fatalf("new cumulative receipt did not retain the missing subject's decision gate: %q %v", held.Answer, err)
			}
			if err := f.db.DeleteQuestion(f.ctx, q.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.db.CreateCard(f.ctx, &dep); err != nil {
				t.Fatal(err)
			}
			f.step()
			held, err = f.db.GetQuestion(f.ctx, current.ID)
			if err != nil || held.Answer != model.OptionalManualHeld {
				t.Fatalf("new cumulative receipt did not retain missing subject's cross-objective gate: %q %v", held.Answer, err)
			}
			if err := f.db.DeleteCard(f.ctx, dep.ID); err != nil {
				t.Fatal(err)
			}
			f.step()
			api2FixtureFinishManual(t, f, repo, exact)
		})
	}
}
