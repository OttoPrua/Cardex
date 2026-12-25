package sched

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

// This is the explicit operator action in fixtures whose original purpose
// is to exercise retry policy after the branch is available.
func operatorReleaseFailedFixture(t *testing.T, failed model.Attempt) {
	t.Helper()
	if failed.Outcome != model.OutcomeLaunchFailed || failed.Worktree == "" || failed.Branch == "" {
		t.Fatalf("expected a failed fixture with a retained checkout: %+v", failed)
	}
	if head := gitOutput(t, failed.Worktree, "symbolic-ref", "HEAD"); head != "refs/heads/"+failed.Branch {
		t.Fatalf("retained fixture was not bound to its original branch: %q", head)
	}
	git(t, failed.Worktree, "checkout", "--detach", failed.BaseCommit)
}

func assertRetainedCheckoutWait(t *testing.T, db *store.Store, failed model.Attempt) {
	t.Helper()
	card, err := db.GetCard(t.Context(), failed.Card)
	if err != nil || card.Status != model.CardWaiting || !strings.HasPrefix(card.WaitReason, retainedCheckoutWaitPrefix+" [") {
		t.Fatalf("no explicit operator wait: %+v %v", card, err)
	}
	attempts, err := db.ListAttempts(t.Context(), failed.Card)
	if err != nil || len(attempts) != 1 || !reflect.DeepEqual(attempts[0], failed) || attempts[0].PID != 0 {
		t.Fatalf("wait created or rewrote attempt evidence: %+v %v", attempts, err)
	}
	events, err := db.ListEvents(t.Context(), "card:"+failed.Card)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Type == model.EventLaunchFailed {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("wait inflated launch failures: %d", count)
	}
}

func TestRetainedRetryKeepsDurableScopeAcrossLaterDiagnostic(t *testing.T) {
	for _, hasAttempt := range []bool{true, false} {
		name := "pre-row receipt"
		if hasAttempt {
			name = "attempt preparation receipt"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			home, db, repo := newHome(t)
			projectID, obj := seedRepo(t, db, repo, "true")
			for _, id := range []string{"original", "next"} {
				c := model.Card{ID: id, Objective: obj, Kind: model.KindDev, Title: id, Status: model.CardDone}
				if err := db.CreateCard(ctx, &c); err != nil {
					t.Fatal(err)
				}
			}
			card := model.Card{ID: "review", Objective: obj, Kind: model.KindReview, Title: "review",
				Status: model.CardReady, Deps: []string{"original"}}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			project, err := db.GetProject(ctx, projectID)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			r := New(home)
			r.Now = func() time.Time { return now }
			scope := model.RetainedCheckoutReceipt{
				Repository: (workspace.Git{}).RetainedRepositoryID(ctx, repo),
				Branch:     cardBranchName(obj, "original"),
				Tip:        gitOutput(t, repo, "rev-parse", "HEAD"),
			}
			var rows []model.Attempt
			if hasAttempt {
				a := model.Attempt{ID: "recorded", Card: card.ID, StartedAt: now, EndedAt: now,
					Branch: scope.Branch, BaseCommit: scope.Tip, Worktree: filepath.Join(repo, "fixture"),
					Outcome: model.OutcomeLaunchFailed, ErrorClass: model.ErrorLaunchFailed}
				if err := db.WithWriteTx(ctx, func(tx context.Context) error {
					if err := db.CreateAttempt(tx, &a); err != nil {
						return err
					}
					return db.RecordAttemptPreparationWithCheckout(tx, a, &scope)
				}); err != nil {
					t.Fatal(err)
				}
				rows = []model.Attempt{a}
			} else if err := r.writeLaunchFailed(ctx, db, card.ID, "", launchStepPrompt, "ordinary preparation unavailable", model.Route{}, &scope); err != nil {
				t.Fatal(err)
			}
			initial, err := r.retainedRetryTarget(ctx, db, card, project, rows)
			if err != nil || initial.repo == "" || initial.branch != scope.Branch ||
				initial.base != scope.Tip || !initial.matchesTarget {
				t.Fatalf("original scope not selected: %+v %v", initial, err)
			}
			now = now.Add(time.Minute)
			if err := r.writeLaunchFailed(ctx, db, card.ID, "", launchStepWorktree, "ordinary preparation deferred", model.Route{}, nil); err != nil {
				t.Fatal(err)
			}
			got, err := r.retainedRetryTarget(ctx, db, card, project, rows)
			if err != nil || !reflect.DeepEqual(got, initial) {
				t.Fatalf("unscoped diagnostic replaced durable scope: %+v %v", got, err)
			}
			card.Deps = []string{"next"}
			if err := db.UpdateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			got, err = r.retainedRetryTarget(ctx, db, card, project, rows)
			if err != nil || got.matchesTarget || got.legacyCold || got.branch != scope.Branch ||
				got.waitReason(project) != initial.waitReason(project) {
				t.Fatalf("changing review subject did not preserve the original scope: %+v %v", got, err)
			}
		})
	}
}

func TestRetainedCheckoutWaitOriginalRepository(t *testing.T) {
	ctx := t.Context()
	home, db, repo := newHome(t)
	writeEmptySchedules(t, home)
	projectID, obj := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	card := model.Card{ID: "c", Objective: obj, Kind: model.KindDev, Title: "c", Tier: model.TierT2,
		Status: model.CardReady, Channel: "cha", Model: "model-a"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r := New(home)
	r.Now = func() time.Time { return now }
	prompts, launches := 0, 0
	r.Prompt = func(context.Context, prompt.Input) (string, error) {
		prompts++
		if prompts == 1 {
			return "", errors.New("fixture prompt failure")
		}
		return "PROMPT-OK", nil
	}
	r.Launch = func(context.Context, string, string) (int, error) {
		launches++
		return 629, nil
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	failed := failedAttempt(t, db, card.ID)

	// Two independent synthetic repositories may store the same ref and
	// object. Only the original repository can supply release evidence.
	other := filepath.Join(t.TempDir(), "second-repo")
	git(t, repo, "clone", "--local", "--no-hardlinks", repo, other)
	git(t, other, "update-ref", "refs/heads/"+failed.Branch, failed.BaseCommit)
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	project.RepoPath = other
	if err := db.UpdateProject(ctx, &project); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertRetainedCheckoutWait(t, db, failed)
	assertRetainedOrdinaryCheckout(t, repo, failed)
	operatorReleaseFailedFixture(t, failed)
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	assertRetainedCheckoutWait(t, db, failed)
	if prompts != 1 || launches != 0 {
		t.Fatalf("a different repository did not preserve the wait: %d/%d", prompts, launches)
	}

	project.RepoPath = repo
	if err := db.UpdateProject(ctx, &project); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if launches != 1 {
		t.Fatalf("exact original repository did not permit one retry: %d", launches)
	}
	assertOrdinaryRetryReusesRefNotCheckout(t, repo, failed, startedAttempt(t, db, card.ID))
}

func TestRetainedCheckoutWaitManualRelease(t *testing.T) {
	ctx := t.Context()
	home, db, repo := newHome(t)
	writeEmptySchedules(t, home)
	_, obj := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	card := model.Card{ID: "c", Objective: obj, Kind: model.KindDev, Title: "c", Tier: model.TierT2,
		Status: model.CardReady, Channel: "cha", Model: "model-a"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r := New(home)
	r.Now = func() time.Time { return now }
	prompts, launches := 0, 0
	r.Prompt = func(context.Context, prompt.Input) (string, error) {
		prompts++
		if prompts == 1 {
			return "", errors.New("fixture prompt failure")
		}
		return "PROMPT-OK", nil
	}
	r.Launch = func(context.Context, string, string) (int, error) {
		launches++
		return 616, nil
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	failed := failedAttempt(t, db, card.ID)
	operatorPath := filepath.Join(failed.Worktree, "operator-note.txt")
	if err := os.WriteFile(operatorPath, []byte("keep this file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		now = now.Add(time.Minute)
		if err := r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		assertRetainedCheckoutWait(t, db, failed)
		assertRetainedOrdinaryCheckout(t, repo, failed)
	}
	if prompts != 1 || launches != 0 {
		t.Fatalf("wait reran prompt or host: %d/%d", prompts, launches)
	}
	operatorReleaseFailedFixture(t, failed)
	now = now.Add(time.Second)
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardRunning || got.WaitReason != "" || launches != 1 {
		t.Fatalf("did not start after manual release: %+v %v (%d host starts)", got, err, launches)
	}
	assertOrdinaryRetryReusesRefNotCheckout(t, repo, failed, startedAttempt(t, db, card.ID))
	if content, err := os.ReadFile(operatorPath); err != nil || string(content) != "keep this file\n" {
		t.Fatalf("retained operator file changed: %q %v", content, err)
	}
}

func TestPreparedRetainedCheckoutWaitResumesSameAttempt(t *testing.T) {
	t.Run("checkout restored", func(t *testing.T) {
		assertPreparedRetainedDispatch(t, model.PreparedRetainedCheckoutWait, false, false)
	})
	t.Run("file claim cleared", func(t *testing.T) {
		assertPreparedRetainedDispatch(t, "被卡 earlier 占用 f.go", false, false)
	})
	t.Run("parked checkout frees channel", func(t *testing.T) {
		assertPreparedRetainedDispatch(t, model.PreparedRetainedCheckoutWait, true, false)
	})
	t.Run("file claim release still reacquires capacity", func(t *testing.T) {
		assertPreparedRetainedDispatch(t, "", false, true)
	})
}

func assertPreparedRetainedDispatch(t *testing.T, waitReason string, capacity, claimCapacity bool) {
	t.Helper()
	ctx := t.Context()
	home, db, repo := newHome(t)
	writeEmptySchedules(t, home)
	projectID, obj := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	project, err := db.GetProject(ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c", Objective: obj, Kind: model.KindDev, Title: "c",
		Tier: model.TierT2, Status: model.CardRunning, Channel: "cha", Model: "model-a"}
	if claimCapacity {
		card.Claims = []model.Claim{{Path: "f.go"}}
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	g := workspace.Git{}
	wt, err := g.Create(ctx, workspace.CreateRequest{RepoPath: repo, WorktreeRoot: project.WorktreeRoot,
		IntegrationBranch: "main", ObjectiveID: obj, CardID: card.ID, AttemptID: "prepared"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a := model.Attempt{ID: "prepared", Card: card.ID, Index: 1, StartedAt: now,
		Route: model.Route{Channel: "cha", Model: "model-a"}, Worktree: wt.Path, Branch: wt.Branch, BaseCommit: wt.BaseCommit}
	receipt := model.RetainedCheckoutReceipt{Repository: g.RetainedRepositoryID(ctx, repo), Branch: wt.Branch,
		Tip: wt.BaseCommit, Retry: true}
	if err := db.WithWriteTx(ctx, func(tx context.Context) error {
		if err := db.CreateAttempt(tx, &a); err != nil {
			return err
		}
		if err := db.RecordAttemptPreparationWithCheckout(tx, a, &receipt); err != nil {
			return err
		}
		if waitReason == "" {
			card.Status = model.CardReady
		} else {
			card.Status, card.WaitReason = model.CardWaiting, waitReason
		}
		return db.UpdateCard(tx, &card)
	}); err != nil {
		t.Fatal(err)
	}
	if capacity {
		// Leave the original checkout waiting for operator repair.
		git(t, wt.Path, "checkout", "--detach", wt.BaseCommit)
		ch, err := db.GetChannel(ctx, "cha")
		if err != nil {
			t.Fatal(err)
		}
		ch.Concurrency = 1
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		unrelated := model.Card{ID: "other", Objective: obj, Kind: model.KindDev, Title: "other",
			Tier: model.TierT2, Status: model.CardReady, Channel: "cha", Model: "model-a"}
		if err := db.CreateCard(ctx, &unrelated); err != nil {
			t.Fatal(err)
		}
	}
	var blocker, slot model.Card
	var occupying model.Attempt
	if claimCapacity {
		ch, err := db.GetChannel(ctx, "cha")
		if err != nil {
			t.Fatal(err)
		}
		ch.Concurrency = 1
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		blocker = model.Card{ID: "file-owner", Objective: obj, Kind: model.KindDev, Title: "file owner",
			Tier: model.TierT2, Status: model.CardHarvesting, Claims: []model.Claim{{Path: "f.go"}}}
		slot = model.Card{ID: "channel-owner", Objective: obj, Kind: model.KindDev, Title: "channel owner",
			Tier: model.TierT2, Status: model.CardRunning}
		for _, c := range []*model.Card{&blocker, &slot} {
			if err := db.CreateCard(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		occupying = model.Attempt{ID: "occupying", Card: slot.ID, Index: 1, StartedAt: now,
			Route: model.Route{Channel: "cha", Model: "model-a"}, PID: 638}
		if err := db.CreateAttempt(ctx, &occupying); err != nil {
			t.Fatal(err)
		}
	}
	r := New(home)
	r.Now = func() time.Time { return now.Add(time.Minute) }
	r.Prompt = func(context.Context, prompt.Input) (string, error) { return "fixture ready", nil }
	launches := 0
	r.Launch = func(context.Context, string, string) (int, error) {
		launches++
		return 639, nil
	}
	if claimCapacity {
		dispatch := func() {
			t.Helper()
			if _, err := r.dispatch(ctx, db); err != nil {
				t.Fatal(err)
			}
		}
		assertStillWaiting := func() {
			t.Helper()
			c, err := db.GetCard(ctx, card.ID)
			if err != nil || !c.GeneratedFileClaimWait() || launches != 0 {
				t.Fatalf("expected generated claim wait without a launch: %+v launches=%d err=%v", c, launches, err)
			}
			rows, err := db.ListAttempts(ctx, card.ID)
			if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], a) {
				t.Fatalf("prepared attempt changed in wait: %+v %v", rows, err)
			}
		}
		dispatch()
		assertStillWaiting() // A real file owner prevents dispatch.
		blocker.Status = model.CardDone
		if err := db.UpdateCard(ctx, &blocker); err != nil {
			t.Fatal(err)
		}
		dispatch()
		assertStillWaiting() // File is available; pinned channel is not.
		occupying.Outcome = model.OutcomeNoOutput
		if err := db.UpdateAttempt(ctx, &occupying); err != nil {
			t.Fatal(err)
		}
		slot.Status = model.CardDone
		if err := db.UpdateCard(ctx, &slot); err != nil {
			t.Fatal(err)
		}
		dispatch()
	} else if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListAttempts(ctx, card.ID)
	if capacity {
		if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], a) {
			t.Fatalf("parked prepared attempt changed: %+v %v", rows, err)
		}
		other, err := db.ListAttempts(ctx, "other")
		if err != nil || len(other) != 1 || other[0].PID != 639 || other[0].Route.Channel != "cha" || launches != 1 {
			t.Fatalf("parked checkout withheld channel capacity: %+v, launches=%d, err=%v", other, launches, err)
		}
		if c, err := db.GetCard(ctx, card.ID); err != nil || c.Status != model.CardWaiting || c.WaitReason != waitReason {
			t.Fatalf("parked card changed: %+v %v", c, err)
		}
		git(t, wt.Path, "checkout", wt.Branch)
		if _, err := r.dispatch(ctx, db); err != nil {
			t.Fatal(err)
		}
		if c, err := db.GetCard(ctx, card.ID); err != nil || c.Status != model.CardReady || launches != 1 {
			t.Fatalf("restored checkout did not wait for an occupied channel: %+v, launches=%d, err=%v", c, launches, err)
		}
		other[0].Outcome = model.OutcomeNoOutput
		if err := db.UpdateAttempt(ctx, &other[0]); err != nil {
			t.Fatal(err)
		}
		finished, err := db.GetCard(ctx, "other")
		if err != nil {
			t.Fatal(err)
		}
		finished.Status = model.CardDone
		if err := db.UpdateCard(ctx, &finished); err != nil {
			t.Fatal(err)
		}
		if _, err := r.dispatch(ctx, db); err != nil {
			t.Fatal(err)
		}
		resumed, err := db.ListAttempts(ctx, card.ID)
		if err != nil || len(resumed) != 1 || resumed[0].ID != a.ID || resumed[0].PID != 639 || launches != 2 {
			t.Fatalf("restored checkout did not reacquire its channel: %+v, launches=%d, err=%v", resumed, launches, err)
		}
		return
	}
	if err != nil || len(rows) != 1 || rows[0].ID != a.ID || rows[0].PID != 639 || launches != 1 {
		t.Fatalf("verified prepared retry was not resumed in place: %+v, launches=%d, err=%v", rows, launches, err)
	}
	if events := eventsOfType(t, db, "card:"+card.ID, model.EventLaunchFailed); len(events) != 0 {
		t.Fatalf("preparation wait manufactured a launch failure: %v", events)
	}
	if got, err := db.GetCard(ctx, card.ID); err != nil || got.Status != model.CardRunning || got.WaitReason != "" {
		t.Fatalf("verified attempt did not resume ordinary dispatch: %+v %v", got, err)
	}
}

func TestRetainedReviewPreparationRecordsObservedDetachedCheckout(t *testing.T) {
	ctx := t.Context()
	home, db, repo := newHome(t)
	writeEmptySchedules(t, home)
	_, obj := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	card := model.Card{ID: "review", Objective: obj, Kind: model.KindReview, Title: "review",
		Tier: model.TierT2, Status: model.CardReady, Channel: "cha", Model: "model-a"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	branch(t, repo, obj, card.ID, "candidate.txt", "review candidate\n")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r := New(home)
	r.Now = func() time.Time { return now }
	prompts, launches := 0, 0
	r.Prompt = func(context.Context, prompt.Input) (string, error) {
		prompts++
		if prompts == 1 {
			return "", errors.New("fixture prompt unavailable")
		}
		return "review fixture ready", nil
	}
	r.Launch = func(context.Context, string, string) (int, error) {
		launches++
		return 649, nil
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	first := failedAttempt(t, db, card.ID)
	if first.Branch != cardBranchName(obj, card.ID) || gitOutput(t, first.Worktree, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" {
		t.Fatalf("ordinary read-only fixture did not prepare the intended mode: %+v", first)
	}
	now = now.Add(time.Minute)
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	second := startedAttempt(t, db, card.ID)
	receipt, guarded, err := db.AttemptCheckoutReceipt(ctx, second)
	if err != nil || !guarded || receipt == nil || !receipt.Detached || receipt.Branch != first.Branch ||
		receipt.Tip != first.BaseCommit || second.Worktree == first.Worktree || launches != 1 ||
		!(workspace.Git{}).VerifyPreparedRetainedRetry(ctx, repo, second.Worktree, *receipt) {
		t.Fatalf("retry did not record its observed detached checkout: %+v receipt=%+v guarded=%t launches=%d err=%v",
			second, receipt, guarded, launches, err)
	}
}

func TestRetainedRetryRechecksVerifiedCandidateSHA(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	receipt := &model.RetainedCheckoutReceipt{Tip: "verified-tip"}
	attempt := model.Attempt{BaseCommit: "verified-tip"}
	if !preparedRetainedRetryMatches(receipt.Tip, receipt, attempt, receipt.Tip) {
		t.Fatal("matching candidate was rejected")
	}
	attempt.BaseCommit = "changed-head"
	if preparedRetainedRetryMatches(receipt.Tip, receipt, attempt, receipt.Tip) {
		t.Fatal("changed candidate head reused the pre-transaction verification")
	}
	attempt.BaseCommit = receipt.Tip
	if preparedRetainedRetryMatches(receipt.Tip, receipt, attempt, "changed-retry-base") {
		t.Fatal("changed retry base reused the pre-transaction verification")
	}
	if preparedRetainedRetryMatches(receipt.Tip, nil, attempt, receipt.Tip) {
		t.Fatal("missing receipt passed verification")
	}
}

func TestRetainedRetryVerifiesCheckoutBeforeWriter(t *testing.T) {
	t.Run("unchanged predecessor", func(t *testing.T) { testRetainedRetryCheckoutBeforeWriter(t, false) })
	t.Run("changed predecessor SHA", func(t *testing.T) { testRetainedRetryCheckoutBeforeWriter(t, true) })
}

func testRetainedRetryCheckoutBeforeWriter(t *testing.T, changeSHA bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	ctx := t.Context()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	writeEmptySchedules(t, home)
	_, obj := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	card := model.Card{ID: "review", Objective: obj, Kind: model.KindReview, Title: "review",
		Tier: model.TierT2, Status: model.CardReady, Channel: "cha", Model: "model-a"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	branch(t, repo, obj, card.ID, "candidate.txt", "review candidate\n")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r := New(home)
	r.Now = func() time.Time { return now }
	prompts, launches := 0, 0
	r.Prompt = func(context.Context, prompt.Input) (string, error) {
		prompts++
		if prompts == 1 {
			return "", errors.New("fixture prompt unavailable")
		}
		return "review fixture ready", nil
	}
	r.Launch = func(context.Context, string, string) (int, error) {
		launches++
		return 651, nil
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	first := failedAttempt(t, db, card.ID)
	now = now.Add(time.Minute)
	if err := releaseDueBackoff(ctx, db, now); err != nil {
		t.Fatal(err)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	probe := t.TempDir()
	detachedMarker := filepath.Join(probe, "detached")
	verifyStarted := filepath.Join(probe, "verify-started")
	verifyRelease := filepath.Join(probe, "verify-release")
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"checkout --detach"*) : > %q ;;
  *"symbolic-ref --quiet HEAD"*)
    if [ -f %q ] && [ ! -f %q ]; then
      : > %q
      while [ ! -f %q ]; do sleep 0.01; done
    fi
    ;;
esac
exec %q "$@"
`, detachedMarker, detachedMarker, verifyRelease, verifyStarted, verifyRelease, realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() { _ = os.WriteFile(verifyRelease, nil, 0o644) }()

	blocker, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocker.Close() })

	dispatchDone := make(chan error, 1)
	go func() {
		_, err := r.dispatch(ctx, db)
		dispatchDone <- err
	}()
	started := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(verifyStarted); err == nil {
			started = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !started {
		t.Fatal("VerifyPreparedRetainedRetry did not start after detachHead")
	}

	// Prove no SQLite writer lock is held while VerifyPreparedRetainedRetry runs.
	writeCtx, cancelWrite := context.WithTimeout(ctx, 2*time.Second)
	defer cancelWrite()
	writeErr := blocker.WithWriteTx(writeCtx, func(tx context.Context) error {
		if changeSHA {
			first.BaseCommit = strings.Repeat("1", len(first.BaseCommit))
			return blocker.UpdateAttempt(tx, &first)
		}
		return blocker.AppendEvent(tx, &model.Event{
			Entity: "probe:cx12",
			Type:   "writer_free_during_verify",
			TS:     now.UTC(),
		})
	})
	if err := os.WriteFile(verifyRelease, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatalf("SQLite writer was held during VerifyPreparedRetainedRetry: %v", writeErr)
	}
	if err := <-dispatchDone; err != nil {
		t.Fatalf("dispatch retained retry: %v", err)
	}
	if changeSHA {
		attempts, err := db.ListAttempts(ctx, card.ID)
		if err != nil || len(attempts) != 1 || launches != 0 {
			t.Fatalf("stale predecessor authorized launch: attempts=%+v launches=%d err=%v", attempts, launches, err)
		}
		return
	}
	second := startedAttempt(t, db, card.ID)
	receipt, guarded, err := db.AttemptCheckoutReceipt(ctx, second)
	if err != nil || !guarded || receipt == nil || !receipt.Detached || receipt.Tip != first.BaseCommit || launches != 1 {
		t.Fatalf("retry did not record verified detached checkout: %+v receipt=%+v guarded=%t launches=%d err=%v",
			second, receipt, guarded, launches, err)
	}
}
