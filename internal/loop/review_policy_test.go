package loop

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

func TestReviewModeResolution(t *testing.T) {
	cases := []struct {
		card, obj, proj string
		want            model.ReviewMode
	}{
		{"", "", "", model.ReviewFull},
		{"", "", "check", model.ReviewCheck},
		{"", "off", "check", model.ReviewOff},
		{"review", "off", "check", model.ReviewFull},
		{"auto", "off", "check", model.ReviewFull},
	}
	for _, tc := range cases {
		got := reviewModeFor(model.Card{Review: tc.card}, model.Objective{Review: tc.obj}, model.Project{Review: tc.proj})
		if got != tc.want {
			t.Fatalf("%+v: got %s", tc, got)
		}
	}
}

func TestPlanReviewTier(t *testing.T) {
	dev := model.Card{Kind: model.KindDev, Tier: model.TierT2}
	proj := model.Project{ForbiddenPaths: []string{"deploy/"}}
	cases := []struct {
		name string
		card model.Card
		stat *diffStat
		mode model.ReviewMode
		tier model.Tier
	}{
		{"no diff", dev, nil, model.ReviewFull, model.TierT1},
		{"small", dev, &diffStat{Files: 2, Lines: 30, Paths: []string{"a.go", "b.go"}}, model.ReviewFull, model.TierT3},
		{"medium keeps author", dev, &diffStat{Files: 5, Lines: 200, Paths: []string{"a.go"}}, model.ReviewFull, model.TierT2},
		{"large", dev, &diffStat{Files: 30, Lines: 900, Paths: []string{"a.go"}}, model.ReviewFull, model.TierT1},
		{"risky small", dev, &diffStat{Files: 1, Lines: 5, Paths: []string{"internal/sandbox/profile.go"}}, model.ReviewFull, model.TierT1},
		{"forbidden", dev, &diffStat{Files: 1, Lines: 5, Paths: []string{"deploy/run.sh"}}, model.ReviewFull, model.TierT1},
		{"check", model.Card{Kind: model.KindDev, Review: "check"}, nil, model.ReviewCheck, model.TierT3},
		{"off", model.Card{Kind: model.KindDev, Review: "off"}, nil, model.ReviewOff, ""},
	}
	for _, tc := range cases {
		got := planReview(tc.card, model.Objective{}, proj, tc.stat)
		if got.Mode != tc.mode || got.Tier != tc.tier {
			t.Fatalf("%s: got %+v", tc.name, got)
		}
	}
}

func TestParseNumstat(t *testing.T) {
	stat := parseNumstat("10\t2\ta.go\n-\t-\timg.png\n\n")
	if stat.Files != 2 || stat.Lines != 112 || len(stat.Paths) != 2 {
		t.Fatalf("%+v", stat)
	}
}

func TestReviewOfNewVerdicts(t *testing.T) {
	cases := map[string]string{
		"## 复核结论\nblocked 环境起不来\n":   "blocked",
		"## 复核结论\nescalate 跨模块没把握\n": "escalate",
		"## 复核结论\nmissing 缺报告\n":     "rework",
	}
	for raw, want := range cases {
		got, _, ok := ReviewOf(raw)
		if !ok || got != want {
			t.Fatalf("%q: %s %v", raw, got, ok)
		}
	}
}

func TestPlannedReviewDropsOff(t *testing.T) {
	for in, want := range map[string]string{"check": "check", " Review ": "review", "off": "", "x": ""} {
		if got := plannedReview(in); got != want {
			t.Fatalf("%q: %q", in, got)
		}
	}
}

func disposePassedDev(t *testing.T, f *fx, id string) {
	t.Helper()
	exit := 0
	attempt := model.Attempt{ID: "a-" + id, Card: id, Worktree: f.home, Exit: &exit, EndedAt: time.Now().UTC(), Route: model.Route{Channel: "codex"}}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	card, _ := f.db.GetCard(f.ctx, id)
	ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), attempt.ID), f.db)
	if err := Dispose(ctx, &card, harvest.Result{Outcome: model.OutcomePassed}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewOffMergesWithoutReview(t *testing.T) {
	f := newFx(t, model.ModeManual)
	f.obj.Review = "off"
	if err := f.db.UpdateObjective(f.ctx, &f.obj); err != nil {
		t.Fatal(err)
	}
	mkCard(t, f, model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardRunning})
	disposePassedDev(t, f, "dev")
	if got := rvCardStatus(t, f, "dev"); got != model.CardMergeQueued {
		t.Fatalf("status %s, want merge_queued", got)
	}
	if n := len(reviewDeps(t, f, "dev")); n != 0 {
		t.Fatalf("%d review cards", n)
	}
	if !hasCardEvent(t, f, "dev", "review_skipped") {
		t.Fatal("missing review_skipped")
	}
}

func TestReviewCheckOpensT1Check(t *testing.T) {
	f := newFx(t, model.ModeManual)
	mkCard(t, f, model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardRunning, Review: "check"})
	disposePassedDev(t, f, "dev")
	reviews := reviewDeps(t, f, "dev")
	if len(reviews) != 1 {
		t.Fatalf("%d review cards", len(reviews))
	}
	rv := reviews[0]
	if rv.Tier != model.TierT3 || rv.Review != "check" {
		t.Fatalf("review %+v", rv)
	}
}

func TestReviewAutoWithoutDiffIsT3(t *testing.T) {
	f := newFx(t, model.ModeManual)
	mkCard(t, f, model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardRunning})
	disposePassedDev(t, f, "dev")
	reviews := reviewDeps(t, f, "dev")
	if len(reviews) != 1 {
		t.Fatalf("%d review cards", len(reviews))
	}
	rv := reviews[0]
	if rv.Tier != model.TierT1 || rv.Review != "review" {
		t.Fatalf("review %+v", rv)
	}
}

func disposeReviewText(t *testing.T, f *fx, id, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.home, ".cardex-result.md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	exit := 0
	attempt := model.Attempt{ID: "a-" + id, Card: id, Worktree: f.home, Exit: &exit, EndedAt: time.Now().UTC()}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	card, _ := f.db.GetCard(f.ctx, id)
	ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), attempt.ID), f.db)
	if err := Dispose(ctx, &card, harvest.Result{Outcome: model.OutcomePassed, ResultText: text}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewBlockedAsksWithoutRework(t *testing.T) {
	f := newFx(t, model.ModeManual)
	mkCard(t, f, model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardReviewing})
	mkCard(t, f, model.Card{ID: "rv", Kind: model.KindReview, Tier: model.TierT2, Status: model.CardRunning, Deps: []string{"dev"}})
	disposeReviewText(t, f, "rv", "## 复核结论\nblocked 测试环境起不来\n")
	dev, _ := f.db.GetCard(f.ctx, "dev")
	if dev.Status != model.CardNeedsInput || dev.ReworkCount != 0 {
		t.Fatalf("dev %s rework %d", dev.Status, dev.ReworkCount)
	}
	if got := rvCardStatus(t, f, "rv"); got != model.CardDone {
		t.Fatalf("review %s", got)
	}
}

func TestReviewEscalateOpensNextTier(t *testing.T) {
	f := newFx(t, model.ModeManual)
	mkCard(t, f, model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardReviewing})
	mkCard(t, f, model.Card{ID: "rv", Kind: model.KindReview, Tier: model.TierT3, Status: model.CardRunning, Deps: []string{"dev"}, Review: "review"})
	disposeReviewText(t, f, "rv", "## 复核结论\nescalate 并发部分没把握\n")
	dev, _ := f.db.GetCard(f.ctx, "dev")
	if dev.Status != model.CardReviewing || dev.ReworkCount != 0 {
		t.Fatalf("dev %s rework %d", dev.Status, dev.ReworkCount)
	}
	var next *model.Card
	for _, c := range reviewDeps(t, f, "dev") {
		if c.ID != "rv" {
			next = &c
		}
	}
	if next == nil || next.Tier != model.TierT2 || next.Status != model.CardReady {
		t.Fatalf("next review %+v", next)
	}
}

func TestAttemptDiffReadsGit(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=c", "-c", "user.email=c@c.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "base")
	base := run("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("commit", "-am", "head")
	head := run("rev-parse", "HEAD")
	stat := attemptDiff(context.Background(), model.Project{RepoPath: repo}, model.Attempt{BaseCommit: base, HeadCommit: head})
	if stat == nil || stat.Files != 1 || stat.Lines != 2 {
		t.Fatalf("stat %+v", stat)
	}
	plan := planReview(model.Card{Kind: model.KindDev, Tier: model.TierT2}, model.Objective{}, model.Project{}, stat)
	if plan.Tier != model.TierT3 {
		t.Fatalf("plan %+v", plan)
	}
	if attemptDiff(context.Background(), model.Project{RepoPath: repo}, model.Attempt{BaseCommit: "deadbeef", HeadCommit: head}) != nil {
		t.Fatal("bad base should be unreadable")
	}
}

const oldReviewOpinion = "SYNTHETIC-OLD-REVIEW-OPINION"

func TestReviewPolicySwitchDefaultsOff(t *testing.T) {
	home := t.TempDir()
	if incrementalReviewAdmissionEnabled("") || incrementalReviewAdmissionEnabled(home) {
		t.Fatal("missing config enabled admission")
	}
	path := filepath.Join(home, "config.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, body := range []string{
		"",
		" \n",
		"{}",
		`{"loop":{"rework_limit":2}}`,
		`{"incremental_review_admission":"off"}`,
		`{"incremental_review_admission":""}`,
		`{"incremental_review_admission":" on "}`,
		`{"incremental_review_admission":"ON"}`,
		`{"incremental_review_admission":true}`,
		`{"incremental_review_admission":false}`,
		`{"incremental_review_admission":null}`,
		`{"incremental_review_admission":1}`,
		"{",
	} {
		write(body)
		if incrementalReviewAdmissionEnabled(home) {
			t.Fatalf("disabled config enabled admission: %s", body)
		}
		if body == `{"loop":{"rework_limit":2}}` {
			cfg := LoadConfig(home)
			if cfg.ReworkLimit != 2 || len(cfg.Warnings) != 0 {
				t.Fatalf("empty switch changed config %+v", cfg)
			}
		}
	}
	write(`{"scratch_dir":"scratch","incremental_review_admission":"on"}`)
	if !incrementalReviewAdmissionEnabled(home) {
		t.Fatal(`"on" did not enable admission`)
	}
	cfg := LoadConfig(home)
	if strings.Contains(strings.Join(cfg.Warnings, "\n"), "unknown config key incremental_review_admission") {
		t.Fatalf("known switch warned: %s", cfg.Warnings)
	}
}

func TestReviewPolicyDecide(t *testing.T) {
	prev := strings.Repeat("ab", 20)
	cur := strings.Repeat("cd", 20)
	eligible := reviewAdmissionFacts{
		Enabled: true, SameTask: true, CoordinatesReliable: true, Ancestry: "ancestor",
		LimitedScope: true, ContractKnown: true, ContractUnchanged: true,
		PriorVerified: true, PriorVerdict: "rework",
		Previous: prev, Current: cur, Paths: []string{"note.txt"},
	}
	got := decideReviewAdmission(eligible)
	if got.Mode != reviewAdmissionIncremental || got.Reason != admissionReasonIncremental {
		t.Fatalf("eligible %+v", got)
	}
	for _, want := range []string{"复核范围：定向", prev, cur, "note.txt", "blocked 不能写成 pass", "不要把旧 pass 移到新的提交", "旧审核意见正文"} {
		if !strings.Contains(got.Note, want) {
			t.Fatalf("note missing %s\n%s", want, got.Note)
		}
	}
	if strings.Contains(got.Note, oldReviewOpinion) || got.Mode == "pass" {
		t.Fatalf("note carried a verdict or opinion\n%s", got.Note)
	}
	off := eligible
	off.Enabled = false
	if got := decideReviewAdmission(off); got.Mode != reviewAdmissionCurrent || got.Note != "" || got.Reason != "" {
		t.Fatalf("switch off %+v", got)
	}
	passed := eligible
	passed.PriorVerdict = "pass"
	if got := decideReviewAdmission(passed); got.Mode != reviewAdmissionIncremental {
		t.Fatalf("old pass became %s", got.Mode)
	}
	cases := []struct {
		name string
		edit func(*reviewAdmissionFacts)
		want string
	}{
		{"fork", func(f *reviewAdmissionFacts) { f.Ancestry = "fork" }, admissionReasonFork},
		{"rebase", func(f *reviewAdmissionFacts) { f.Ancestry = "rebase" }, admissionReasonRebase},
		{"unknown ancestry", func(f *reviewAdmissionFacts) { f.Ancestry = "unknown" }, admissionReasonAncestry},
		{"interface", func(f *reviewAdmissionFacts) { f.PublicInterfaceChanged = true }, admissionReasonInterface},
		{"description", func(f *reviewAdmissionFacts) { f.DescriptionChanged = true }, admissionReasonDescription},
		{"contract", func(f *reviewAdmissionFacts) { f.ContractUnchanged = false }, admissionReasonContract},
		{"missing contract", func(f *reviewAdmissionFacts) { f.ContractKnown = false }, admissionReasonContractMissing},
		{"scope", func(f *reviewAdmissionFacts) { f.LimitedScope = false }, admissionReasonScope},
		{"strong", func(f *reviewAdmissionFacts) { f.StrongReview = true }, admissionReasonStrong},
		{"escalation", func(f *reviewAdmissionFacts) { f.PriorVerdict = verdictEscalate }, admissionReasonEscalation},
		{"blocked", func(f *reviewAdmissionFacts) { f.PriorVerdict = verdictBlocked }, admissionReasonBlocked},
		{"unverified", func(f *reviewAdmissionFacts) { f.PriorVerified = false }, admissionReasonPrior},
		{"other task", func(f *reviewAdmissionFacts) { f.SameTask = false }, admissionReasonTask},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facts := eligible
			tc.edit(&facts)
			got := decideReviewAdmission(facts)
			if got.Mode != reviewAdmissionFull || got.Reason != tc.want || got.Note != "" {
				t.Fatalf("got %+v want %s", got, tc.want)
			}
			if got.Mode == "pass" || strings.Contains(got.Note, oldReviewOpinion) {
				t.Fatalf("fallback carried a verdict %+v", got)
			}
		})
	}
}

func TestReviewPolicyInterfaceDiff(t *testing.T) {
	signature := "diff --git a/shape.go b/shape.go\n--- a/shape.go\n+++ b/shape.go\n@@ -1 +1 @@\n-func Exported() int { return 1 }\n+func Exported() string { return \"x\" }\n"
	if !diffChangesPublicInterface(signature) {
		t.Fatal("exported signature change was not an interface change")
	}
	text := "diff --git a/note.txt b/note.txt\n--- a/note.txt\n+++ b/note.txt\n@@ -1 +1 @@\n-a\n+b\n"
	if diffChangesPublicInterface(text) {
		t.Fatal("text edit was treated as an interface change")
	}
	helper := "diff --git a/shape_test.go b/shape_test.go\n+++ b/shape_test.go\n+func Exported() int { return 1 }\n"
	if diffChangesPublicInterface(helper) {
		t.Fatal("test helper was treated as a public interface")
	}
	unexported := "diff --git a/shape.go b/shape.go\n+++ b/shape.go\n-func hidden() int { return 1 }\n+func hidden() string { return \"x\" }\n"
	if diffChangesPublicInterface(unexported) {
		t.Fatal("unexported signature was treated as a public interface")
	}
}

func TestReviewPolicyHoldSurvivesAdmission(t *testing.T) {
	body := AppendReviewHold("复核模式：review，档位 T1。", model.TierT1, "", "")
	note := formatIncrementalAdmission(strings.Repeat("ab", 20), strings.Repeat("cd", 20), []string{"note.txt"})
	tier, _, _, ok := ReviewHold(model.Card{Kind: model.KindReview, Body: body + note})
	if !ok || tier != model.TierT1 {
		t.Fatalf("hold %s %v", tier, ok)
	}
}

func TestIncrementalReviewAdmissionEligible(t *testing.T) {
	scene := newAdmissionScene(t, admissionSceneOpt{history: "linear", verdict: "rework", config: `{"incremental_review_admission":"on"}`})
	scene.step(t)
	fresh := readyReview(t, scene.f, "dev")
	mode, reason := scene.admission(t)
	if mode != reviewAdmissionIncremental || reason != admissionReasonIncremental {
		t.Fatalf("admission %s %s\n%s", mode, reason, fresh.Body)
	}
	for _, want := range []string{"复核范围：定向", scene.previous, scene.current, "note.txt", "blocked 不能写成 pass", "不要把旧 pass 移到新的提交", "旧审核意见正文"} {
		if !strings.Contains(fresh.Body, want) {
			t.Fatalf("body missing %s\n%s", want, fresh.Body)
		}
	}
	if strings.Contains(fresh.Body, oldReviewOpinion) {
		t.Fatalf("old opinion reached the new review\n%s", fresh.Body)
	}
	if fresh.Tier != model.TierT1 {
		t.Fatalf("tier lowered to %s", fresh.Tier)
	}
	floor, _, _, ok := ReviewHold(fresh)
	if !ok || floor != model.TierT1 {
		t.Fatalf("floor %s %v", floor, ok)
	}
	if scene.f.mustCard("dev").Status != model.CardReviewing {
		t.Fatalf("dev %s", scene.f.mustCard("dev").Status)
	}
}

func TestIncrementalReviewAdmissionInterfaceChange(t *testing.T) {
	scene := newAdmissionScene(t, admissionSceneOpt{history: "api", verdict: "rework", config: `{"incremental_review_admission":"on"}`})
	scene.step(t)
	scene.assertFull(t, admissionReasonInterface)
}

func TestIncrementalReviewAdmissionRebase(t *testing.T) {
	scene := newAdmissionScene(t, admissionSceneOpt{history: "rebase", verdict: "rework", config: `{"incremental_review_admission":"on"}`})
	ancestry, err := classifyReviewAncestry(context.Background(), scene.repo, scene.previous, scene.current, scene.previous)
	if err != nil || ancestry != "rebase" {
		t.Fatalf("ancestry %s %v", ancestry, err)
	}
	scene.step(t)
	scene.assertFull(t, admissionReasonRebase)
}

func TestIncrementalReviewAdmissionAcceptanceChange(t *testing.T) {
	scene := newAdmissionScene(t, admissionSceneOpt{history: "linear", verdict: "rework", config: `{"incremental_review_admission":"on"}`, changeDescription: true})
	scene.step(t)
	scene.assertFull(t, admissionReasonDescription)
}

func TestIncrementalReviewAdmissionSwitchOff(t *testing.T) {
	off := newAdmissionScene(t, admissionSceneOpt{history: "linear", verdict: "rework", config: `{"incremental_review_admission":"off"}`})
	absent := newAdmissionScene(t, admissionSceneOpt{history: "linear", verdict: "rework"})
	off.step(t)
	absent.step(t)
	offReview := readyReview(t, off.f, "dev")
	absentReview := readyReview(t, absent.f, "dev")
	if offReview.Body != absentReview.Body {
		t.Fatalf("closed switch changed the review body\n%s\nvs\n%s", offReview.Body, absentReview.Body)
	}
	for _, body := range []string{offReview.Body, absentReview.Body} {
		if strings.Contains(body, "复核范围：定向") || strings.Contains(body, "cardex-review-admission") || strings.Contains(body, off.previous) || strings.Contains(body, oldReviewOpinion) {
			t.Fatalf("closed switch changed admission\n%s", body)
		}
	}
	for _, scene := range []admissionScene{off, absent} {
		mode, reason := scene.admission(t)
		if mode != "" || reason != "" {
			t.Fatalf("closed switch recorded %s %s", mode, reason)
		}
		if scene.f.mustCard("dev").Status != model.CardReviewing || readyReview(t, scene.f, "dev").Tier != model.TierT1 {
			t.Fatal("closed switch changed review admission")
		}
	}
}

func TestReviewPolicyBlockedDoesNotBecomePass(t *testing.T) {
	scene := newAdmissionScene(t, admissionSceneOpt{history: "linear", verdict: verdictBlocked, config: `{"incremental_review_admission":"on"}`})
	scene.step(t)
	scene.assertFull(t, admissionReasonBlocked)
	if scene.f.mustCard("dev").Status != model.CardReviewing {
		t.Fatalf("blocked became %s", scene.f.mustCard("dev").Status)
	}
	for _, event := range scene.f.events("review_verdict") {
		if strings.Contains(string(event.Data), `"verdict":"pass"`) || strings.Contains(string(event.Data), scene.current) {
			t.Fatalf("blocked verdict moved: %s", event.Data)
		}
	}
}

func TestReviewPolicyDoesNotMigratePass(t *testing.T) {
	scene := newAdmissionScene(t, admissionSceneOpt{history: "linear", verdict: "pass", config: `{"incremental_review_admission":"on"}`})
	scene.step(t)
	fresh := readyReview(t, scene.f, "dev")
	mode, _ := scene.admission(t)
	if mode != reviewAdmissionIncremental {
		t.Fatalf("admitted review did not stay a new review: %s", mode)
	}
	if scene.f.mustCard("dev").Status != model.CardReviewing {
		t.Fatalf("old pass merged the new candidate: %s", scene.f.mustCard("dev").Status)
	}
	if strings.Contains(fresh.Body, oldReviewOpinion) {
		t.Fatal("old opinion was copied into the new review")
	}
	for _, event := range scene.f.events("review_verdict") {
		if strings.Contains(string(event.Data), scene.current) {
			t.Fatalf("old pass bound to the new sha: %s", event.Data)
		}
	}
}

type admissionSceneOpt struct {
	history           string
	verdict           string
	config            string
	changeDescription bool
}

type admissionScene struct {
	f                 *fx
	repo              string
	previous, current string
}

func newAdmissionScene(t *testing.T, opt admissionSceneOpt) admissionScene {
	t.Helper()
	f := newFx(t, model.ModeManual)
	if opt.config != "" {
		if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(opt.config), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	rev := func() string {
		t.Helper()
		cmd := exec.Command("git", "-C", repo, "rev-parse", "HEAD")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-b", "main")
	write("note.txt", "base\n")
	git("add", "note.txt")
	git("commit", "-m", "base")
	root := rev()
	var previous, current, currentBase string
	switch opt.history {
	case "rebase":
		git("checkout", "-b", "side")
		write("side.txt", "side\n")
		git("add", "side.txt")
		git("commit", "-m", "side")
		previous = rev()
		git("checkout", "main")
		write("other.txt", "other\n")
		git("add", "other.txt")
		git("commit", "-m", "other")
		current = rev()
		currentBase = previous
	default:
		write("note.txt", "base\nnext\n")
		git("add", "note.txt")
		git("commit", "-m", "previous")
		previous = rev()
		if opt.history == "api" {
			write("shape.go", "package p\n\nfunc Exported() int { return 1 }\n")
			git("add", "shape.go")
			git("commit", "-m", "api")
		} else {
			write("note.txt", "base\nnext\nfixed\n")
			git("add", "note.txt")
			git("commit", "-m", "fix")
		}
		current = rev()
		currentBase = previous
	}
	dev := f.card(model.Card{
		ID: "dev", Status: model.CardHarvesting, Tier: model.TierT2, Title: "dev",
		Acceptance: []string{"go test ./pkg"}, ReworkNote: oldReviewOpinion,
	})
	prev := f.attempt(dev, 0, model.OutcomePassed, "", "")
	cur := f.attempt(dev, 1, model.OutcomePassed, "", "")
	prev.Worktree, prev.BaseCommit, prev.HeadCommit = repo, root, previous
	cur.Worktree, cur.BaseCommit, cur.HeadCommit = repo, currentBase, current
	if err := f.db.UpdateAttempt(f.ctx, &prev); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpdateAttempt(f.ctx, &cur); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "attempt:" + prev.ID, Type: "dev_disposed", Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	writeAdmissionPack(t, f.home, prev, []string{"note.txt"})
	if err := f.db.SaveAcceptanceSpec(f.ctx, dev, model.AcceptanceSpec{
		Version: 1, Purpose: "FROZEN-ACCEPTANCE-PURPOSE",
		Requirements: []string{"FROZEN-REQUIREMENT"}, NonGoals: []string{"FROZEN-NON-GOAL"},
	}); err != nil {
		t.Fatal(err)
	}
	if opt.changeDescription {
		body := admissionSpecRecord(t, dev, model.AcceptanceSpec{
			Version: 1, Purpose: "CHANGED-ACCEPTANCE-PURPOSE",
			Requirements: []string{"CHANGED-REQUIREMENT"}, NonGoals: []string{"CHANGED-NON-GOAL"},
		})
		if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "card:" + dev.ID, Type: model.AcceptanceSpecEvent, Data: body}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(map[string]any{
		"review_card_id": "rev",
		"verdict":        opt.verdict,
		"opinion":        oldReviewOpinion,
		"verdict_coordinate": map[string]string{
			"status": harvest.VerdictBound, "base": root, "head": previous,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "card:" + dev.ID, Type: "review_verdict", Data: raw}); err != nil {
		t.Fatal(err)
	}
	f.card(model.Card{
		ID: "rev", Kind: model.KindReview, Tier: model.TierT1, Status: model.CardDone,
		Deps: []string{"dev"}, Title: "prior review", Body: oldReviewOpinion, ReworkNote: oldReviewOpinion,
	})
	return admissionScene{f: f, repo: repo, previous: previous, current: current}
}

func (s admissionScene) step(t *testing.T) {
	t.Helper()
	s.f.step()
}

func (s admissionScene) admission(t *testing.T) (string, string) {
	t.Helper()
	var found model.Event
	n := 0
	for _, event := range s.f.events("review_planned") {
		if event.Entity == "card:dev" {
			found = event
			n++
		}
	}
	if n != 1 {
		t.Fatalf("review_planned events %d", n)
	}
	var fields map[string]string
	if err := json.Unmarshal(found.Data, &fields); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(found.Data), oldReviewOpinion) {
		t.Fatalf("planned event carried the old opinion: %s", found.Data)
	}
	return fields["admission"], fields["admission_reason"]
}

func (s admissionScene) assertFull(t *testing.T, reason string) {
	t.Helper()
	fresh := readyReview(t, s.f, "dev")
	mode, got := s.admission(t)
	if mode != reviewAdmissionFull || got != reason {
		t.Fatalf("admission %s %s want full %s\n%s", mode, got, reason, fresh.Body)
	}
	if strings.Contains(fresh.Body, "复核范围：定向") || strings.Contains(fresh.Body, "cardex-review-admission") || strings.Contains(fresh.Body, oldReviewOpinion) || strings.Contains(fresh.Body, s.previous) {
		t.Fatalf("full review changed the body\n%s", fresh.Body)
	}
	if fresh.Tier != model.TierT1 {
		t.Fatalf("tier %s", fresh.Tier)
	}
	if s.f.mustCard("dev").Status != model.CardReviewing {
		t.Fatalf("dev %s", s.f.mustCard("dev").Status)
	}
}

func writeAdmissionPack(t *testing.T, home string, attempt model.Attempt, paths []string) {
	t.Helper()
	pack := harvest.ShortEvidencePack{
		Version: harvest.ShortEvidenceVersion, Attempt: attempt.ID, Card: attempt.Card, Kind: model.KindDev,
		Base: attempt.BaseCommit, Head: attempt.HeadCommit,
		Checks:     []harvest.ShortCheck{{Command: "go test ./pkg", Exit: 0}},
		Paths:      append([]string(nil), paths...),
		Unverified: []harvest.UnverifiedItem{{Item: "author_session", Reason: "not_copied"}},
		Verdict:    harvest.VerdictCoordinate{Status: harvest.VerdictBound, Base: attempt.BaseCommit, Head: attempt.HeadCommit},
	}
	body, err := json.Marshal(pack)
	if err != nil {
		t.Fatal(err)
	}
	dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, harvest.ShortEvidenceName), append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func admissionSpecRecord(t *testing.T, card model.Card, spec model.AcceptanceSpec) []byte {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := model.ParseAcceptanceSpec(raw)
	if err != nil {
		t.Fatal(err)
	}
	digest, ok := canonical.Digest()
	if !ok {
		t.Fatal("spec digest")
	}
	rec := model.AcceptanceSpecRecord{
		SubjectCard: card.ID, TaskVersion: model.AcceptanceTaskVersion(card),
		SpecDigest: digest, Source: model.AcceptanceSpecSourceCardImport, Spec: canonical,
	}
	body, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := model.ParseAcceptanceSpecRecord(body); !ok {
		t.Fatal("spec record rejected")
	}
	return body
}
