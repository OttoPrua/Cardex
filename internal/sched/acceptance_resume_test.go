package sched

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestAcceptanceResume(t *testing.T) {
	t.Run("passes after timeout", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(true), true)
		fx.harvest(t)
		fx.assertPassed(t)
		if lines := markerLines(t, fx.marker); lines != 2 {
			t.Fatalf("acceptance runs %d", lines)
		}
		if fx.launches != 0 {
			t.Fatalf("executor launches %d", fx.launches)
		}
		if head := gitResume(t, fx.repo, "rev-parse", "HEAD"); head != fx.head {
			t.Fatalf("resume committed %s", head)
		}
		fx.assertPendingNotPassed(t)
	})

	t.Run("candidate changed", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(false), true)
		fx.harvest(t)
		fx.writeConfig(t, boolPtr(true), boolPtr(true))
		writeResumeFile(t, fx.repo, "c.go", "package a\n\nfunc C() {}\n")
		gitResume(t, fx.repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "add", "c.go")
		gitResume(t, fx.repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "changed")
		fx.resumeOnly(t)
		fx.assertRefused(t, harvest.ResumeReasonCandidateChanged)
		fx.assertTimeoutRetry(t)
	})

	t.Run("contract changed", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(false), true)
		fx.harvest(t)
		fx.writeConfig(t, boolPtr(true), boolPtr(true))
		card, err := fx.db.GetCard(context.Background(), fx.cardID)
		if err != nil {
			t.Fatal(err)
		}
		card.Acceptance = []string{"true"}
		if err := fx.db.UpdateCard(context.Background(), &card); err != nil {
			t.Fatal(err)
		}
		fx.resumeOnly(t)
		fx.assertRefused(t, harvest.ResumeReasonContractChanged)
		fx.assertTimeoutRetry(t)
		if _, err := os.Stat(fx.evidence(harvest.StageEvidenceName)); !os.IsNotExist(err) {
			t.Fatalf("changed contract wrote pass evidence: %v", err)
		}
	})

	t.Run("repeat", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(true), true)
		fx.harvest(t)
		fx.assertPassed(t)
		stamp := fx.evidenceStamp(t)
		lines := markerLines(t, fx.marker)
		reviews := fx.reviewCount(t)
		fx.resumeOnly(t)
		fx.harvestClearsOutcomeForRepeat(t)
		fx.harvest(t)
		if markerLines(t, fx.marker) != lines || fx.reviewCount(t) != reviews || fx.eventCount(t, "dev_disposed") != 1 {
			t.Fatalf("repeat reran acceptance, submitted again, or rewrote disposition: lines %d reviews %d", markerLines(t, fx.marker), fx.reviewCount(t))
		}
		if got := fx.evidenceStamp(t); !sameStamp(stamp, got) {
			t.Fatal("repeat rewrote pass evidence")
		}
		fx.assertPendingNotPassed(t)
		if fx.launches != 0 {
			t.Fatalf("executor launches %d", fx.launches)
		}
	})

	t.Run("switch off", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(false), true)
		fx.harvest(t)
		fx.assertTimeoutRetry(t)
		if lines := markerLines(t, fx.marker); lines != 1 {
			t.Fatalf("switch off reran acceptance %d times", lines)
		}
		if notes := fx.resumeNotes(t); len(notes) != 0 {
			t.Fatalf("switch off recorded %+v", notes)
		}
		fx.assertPendingNotPassed(t)
		if fx.launches != 0 {
			t.Fatalf("executor launches %d", fx.launches)
		}
	})

	t.Run("config absent", func(t *testing.T) {
		fx := newResumeFixture(t, nil, nil, true)
		fx.harvest(t)
		fx.assertTimeoutRetry(t)
		if lines := markerLines(t, fx.marker); lines != 1 {
			t.Fatalf("empty config reran acceptance %d times", lines)
		}
		if _, err := os.Stat(fx.evidence(harvest.AcceptancePendingName)); !os.IsNotExist(err) {
			t.Fatalf("empty config left a pending record: %v", err)
		}
		if fx.launches != 0 {
			t.Fatalf("executor launches %d", fx.launches)
		}
	})

	t.Run("times out again", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(true), false)
		fx.harvest(t)
		fx.assertTimeoutRetry(t)
		if lines := markerLines(t, fx.marker); lines != 2 {
			t.Fatalf("resume runs %d", lines)
		}
		fx.assertPendingNotPassed(t)
		if _, err := os.Stat(fx.evidence(harvest.StageEvidenceName)); !os.IsNotExist(err) {
			t.Fatalf("timeout wrote pass evidence: %v", err)
		}
		log, err := os.ReadFile(fx.evidence("acceptance.log"))
		if err != nil || !strings.Contains(string(log), "stop=acceptance_deadline") {
			t.Fatalf("acceptance log %s %v", log, err)
		}
		notes := fx.resumeNotes(t)
		if len(notes) != 1 || notes[0].Outcome != string(model.OutcomeTimeout) || notes[0].Reason != "" {
			t.Fatalf("notes %+v", notes)
		}
		fx.resumeOnly(t)
		if markerLines(t, fx.marker) != 2 || len(fx.resumeNotes(t)) != 1 {
			t.Fatal("second timeout resume ran again or rewrote the note")
		}
		fx.assertPendingNotPassed(t)
		if fx.reviewCount(t) != 0 || fx.launches != 0 {
			t.Fatalf("timeout resumed into a pass or a launch: reviews %d launches %d", fx.reviewCount(t), fx.launches)
		}
	})

	t.Run("checkout untrusted", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(false), true)
		fx.harvest(t)
		fx.writeConfig(t, boolPtr(true), boolPtr(true))
		att, err := fx.db.GetAttempt(context.Background(), fx.attemptID)
		if err != nil {
			t.Fatal(err)
		}
		att.Branch = "other"
		if err := fx.db.UpdateAttempt(context.Background(), &att); err != nil {
			t.Fatal(err)
		}
		fx.resumeOnly(t)
		fx.assertRefused(t, harvest.ResumeReasonCheckoutUntrusted)
		fx.assertTimeoutRetry(t)
	})

	t.Run("canceled", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(false), true)
		fx.harvest(t)
		fx.writeConfig(t, boolPtr(true), boolPtr(true))
		card, err := fx.db.GetCard(context.Background(), fx.cardID)
		if err != nil {
			t.Fatal(err)
		}
		card.Status = model.CardCanceled
		if err := fx.db.UpdateCard(context.Background(), &card); err != nil {
			t.Fatal(err)
		}
		fx.resumeOnly(t)
		fx.assertRefused(t, harvest.ResumeReasonCanceled)
		fresh, err := fx.db.GetCard(context.Background(), fx.cardID)
		if err != nil || fresh.Status != model.CardCanceled {
			t.Fatalf("canceled card moved: %+v %v", fresh, err)
		}
	})

	t.Run("objective canceled", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(false), true)
		fx.harvest(t)
		fx.writeConfig(t, boolPtr(true), boolPtr(true))
		card, err := fx.db.GetCard(context.Background(), fx.cardID)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := fx.db.GetObjective(context.Background(), card.Objective)
		if err != nil {
			t.Fatal(err)
		}
		obj.Status = model.ObjectiveCanceled
		if err := fx.db.UpdateObjective(context.Background(), &obj); err != nil {
			t.Fatal(err)
		}
		fx.resumeOnly(t)
		fx.assertRefused(t, harvest.ResumeReasonCanceled)
		fx.assertTimeoutRetry(t)
	})

	t.Run("deliver fails then disposes cached pass", func(t *testing.T) {
		fx := newResumeFixture(t, boolPtr(true), boolPtr(true), true)
		card, err := fx.db.GetCard(context.Background(), fx.cardID)
		if err != nil {
			t.Fatal(err)
		}
		card.Kind = model.KindDesign
		if err := fx.db.UpdateCard(context.Background(), &card); err != nil {
			t.Fatal(err)
		}
		const conclusion = "resume-kept-conclusion"
		writeResumeFile(t, fx.repo, ".cardex-result.md", "## 结论\n"+conclusion+"\n")
		if err := os.MkdirAll(filepath.Dir(fx.evidence("output.log")), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fx.evidence("output.log"), []byte("resume-excerpt-line\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var seen []harvest.Result
		real := fx.r.Dispose
		fx.r.Dispose = func(ctx context.Context, card *model.Card, res harvest.Result) error {
			seen = append(seen, res)
			if len(seen) == 1 {
				return errors.New("deliver down")
			}
			return real(ctx, card, res)
		}
		ctx := harvest.WithAcceptanceBudget(context.Background(), 2*time.Second)
		if err := fx.r.harvest(ctx, fx.db); err == nil || !strings.Contains(err.Error(), "deliver down") {
			t.Fatalf("first deliver: %v", err)
		}
		att, err := fx.db.GetAttempt(context.Background(), fx.attemptID)
		if err != nil || att.Outcome != "" || fx.eventCount(t, "dev_disposed") != 0 || fx.eventCount(t, "loop.absorbed") != 0 {
			t.Fatalf("attempt handled: %+v disposed %d absorbed %d %v", att, fx.eventCount(t, "dev_disposed"), fx.eventCount(t, "loop.absorbed"), err)
		}
		notes := fx.resumeNotes(t)
		if len(notes) != 1 || notes[0].Outcome != string(model.OutcomePassed) || !strings.Contains(notes[0].ResultText, conclusion) {
			t.Fatalf("note %+v", notes)
		}
		lines := markerLines(t, fx.marker)
		stamp := fx.evidenceStamp(t)
		if err := fx.r.harvest(ctx, fx.db); err != nil {
			t.Fatal(err)
		}
		if markerLines(t, fx.marker) != lines {
			t.Fatalf("acceptance reran: %d", markerLines(t, fx.marker))
		}
		if got := fx.evidenceStamp(t); !sameStamp(stamp, got) {
			t.Fatal("cached pass rewrote evidence")
		}
		if len(seen) != 2 {
			t.Fatalf("deliveries %d", len(seen))
		}
		got := seen[1]
		if got.Outcome != model.OutcomePassed || !strings.Contains(got.ResultText, conclusion) || got.ResultText != seen[0].ResultText {
			t.Fatalf("result text %q", got.ResultText)
		}
		if !strings.Contains(got.Evidence, "acceptance=ok") || got.Evidence != seen[0].Evidence {
			t.Fatalf("evidence %q", got.Evidence)
		}
		if !strings.Contains(got.Excerpt, "resume-excerpt-line") || got.Excerpt != seen[0].Excerpt {
			t.Fatalf("excerpt %q", got.Excerpt)
		}
		if !sameClaims(got.Claims, seen[0].Claims) || !claimPath(got.Claims, "b.go") {
			t.Fatalf("claims %+v", got.Claims)
		}
		fresh, err := fx.db.GetCard(context.Background(), fx.cardID)
		if err != nil || fresh.Status != model.CardDone || strings.Contains(fresh.WaitReason, "unusable_design_result") {
			t.Fatalf("card %+v %v", fresh, err)
		}
		if !claimPath(fresh.Claims, "b.go") {
			t.Fatalf("stored claims %+v", fresh.Claims)
		}
		cards, err := fx.db.ListCards(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range cards {
			if item.Kind == model.KindNormalize {
				t.Fatalf("bad_artifact %+v", item)
			}
		}
		settled, err := fx.db.GetAttempt(context.Background(), fx.attemptID)
		if err != nil || settled.Outcome != model.OutcomePassed {
			t.Fatalf("attempt %+v %v", settled, err)
		}
		fx.assertPendingNotPassed(t)
		if fx.launches != 0 {
			t.Fatalf("executor launches %d", fx.launches)
		}
	})
}

func boolPtr(v bool) *bool { return &v }

func sameClaims(a, b []model.Claim) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func claimPath(claims []model.Claim, path string) bool {
	for _, claim := range claims {
		if claim.Path == path {
			return true
		}
	}
	return false
}

type resumeFixture struct {
	home, repo, base, head string
	db                     *store.Store
	r                      *Runner
	cardID, attemptID      string
	marker                 string
	launches               int
}

func newResumeFixture(t *testing.T, preserve, resume *bool, passOnRepeat bool) *resumeFixture {
	t.Helper()
	ctx := context.Background()
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")
	base := gitResume(t, repo, "rev-parse", "HEAD")
	writeResumeFile(t, repo, "b.go", "package a\n\nfunc B() {}\n")
	gitResume(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "add", "b.go")
	gitResume(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "candidate")
	head := gitResume(t, repo, "rev-parse", "HEAD")
	marker := filepath.Join(t.TempDir(), "runs")
	command := alwaysSleepCommand(marker)
	if passOnRepeat {
		command = passOnSecondCommand(marker)
	}
	card := model.Card{
		ID: "c-resume", Objective: obj, Kind: model.KindDev, Title: "resume",
		Tier: model.TierT2, Status: model.CardRunning, Acceptance: []string{command},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	attempt := model.Attempt{
		ID: "a-resume", Card: card.ID, Worktree: repo, Branch: "main",
		BaseCommit: base, HeadCommit: head,
		StartedAt: time.Now().Add(-time.Minute).UTC(), EndedAt: time.Now().UTC(),
		Exit: &exitCode,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	fx := &resumeFixture{
		home: home, repo: repo, base: base, head: head, db: db,
		cardID: card.ID, attemptID: attempt.ID, marker: marker,
	}
	fx.writeConfig(t, preserve, resume)
	fx.r = New(home)
	fx.r.Launch = func(context.Context, string, string) (int, error) {
		fx.launches++
		return 0, nil
	}
	fx.r.Engine = func(context.Context, string) error {
		t.Fatal("development executor ran")
		return nil
	}
	return fx
}

func (fx *resumeFixture) writeConfig(t *testing.T, preserve, resume *bool) {
	t.Helper()
	path := filepath.Join(fx.home, "config.json")
	if preserve == nil && resume == nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return
	}
	acc := map[string]any{}
	if preserve != nil {
		acc["preserve_candidate_on_timeout"] = *preserve
	}
	if resume != nil {
		acc["resume_pending"] = *resume
	}
	raw, err := json.Marshal(acc)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"acceptance":` + string(raw) + `}`)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (fx *resumeFixture) harvest(t *testing.T) {
	t.Helper()
	ctx := harvest.WithAcceptanceBudget(context.Background(), 2*time.Second)
	if err := fx.r.harvest(ctx, fx.db); err != nil {
		t.Fatal(err)
	}
}

func (fx *resumeFixture) resumeOnly(t *testing.T) {
	t.Helper()
	ctx := harvest.WithAcceptanceBudget(context.Background(), 2*time.Second)
	if _, _, err := fx.r.resumeAcceptance(ctx, fx.db, model.Attempt{ID: fx.attemptID}, harvest.Result{}); err != nil {
		t.Fatal(err)
	}
}

func (fx *resumeFixture) assertPassed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	card, err := fx.db.GetCard(ctx, fx.cardID)
	if err != nil {
		t.Fatal(err)
	}
	if card.Status != model.CardReviewing || fx.reviewCount(t) != 1 {
		t.Fatalf("pass disposition card %+v reviews %d", card, fx.reviewCount(t))
	}
	att, err := fx.db.GetAttempt(ctx, fx.attemptID)
	if err != nil || att.Outcome != model.OutcomePassed {
		t.Fatalf("attempt %+v %v", att, err)
	}
	ev, err := harvest.LoadStageEvidence(fx.home, att)
	if err != nil || ev.Outcome != model.OutcomePassed || ev.Candidate != fx.head || ev.Base != fx.base {
		t.Fatalf("stage evidence %+v %v", ev, err)
	}
	log, err := os.ReadFile(fx.evidence("acceptance.log"))
	if err != nil || !strings.Contains(string(log), "exit=0") || strings.Contains(string(log), "stop=") {
		t.Fatalf("acceptance log %s %v", log, err)
	}
	if fx.eventCount(t, "dev_disposed") != 1 {
		t.Fatalf("disposed events %d", fx.eventCount(t, "dev_disposed"))
	}
}

func (fx *resumeFixture) assertTimeoutRetry(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	card, err := fx.db.GetCard(ctx, fx.cardID)
	if err != nil {
		t.Fatal(err)
	}
	if card.Status != model.CardWaiting || !strings.HasPrefix(card.WaitReason, "backoff:") || fx.reviewCount(t) != 0 {
		t.Fatalf("retry changed: %+v reviews %d", card, fx.reviewCount(t))
	}
	att, err := fx.db.GetAttempt(ctx, fx.attemptID)
	if err != nil || att.Outcome != model.OutcomeTimeout || att.ErrorClass != model.ErrorTimeout {
		t.Fatalf("attempt %+v %v", att, err)
	}
}

func (fx *resumeFixture) assertRefused(t *testing.T, reason string) {
	t.Helper()
	if lines := markerLines(t, fx.marker); lines != 1 {
		t.Fatalf("refused resume ran acceptance %d times", lines)
	}
	notes := fx.resumeNotes(t)
	if len(notes) != 1 || notes[0].Reason != reason || notes[0].Outcome != "" {
		t.Fatalf("reason %+v", notes)
	}
	fx.resumeOnly(t)
	if again := fx.resumeNotes(t); len(again) != 1 || again[0].Reason != reason {
		t.Fatalf("reason changed %+v", again)
	}
	fx.assertPendingNotPassed(t)
}

func (fx *resumeFixture) assertPendingNotPassed(t *testing.T) {
	t.Helper()
	att, err := fx.db.GetAttempt(context.Background(), fx.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	record, err := harvest.LoadAcceptancePending(fx.home, att)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != model.AcceptancePendingState || record.CountsAsPassed() || record.CandidateHead != fx.head {
		t.Fatalf("pending %+v", record)
	}
	body, err := os.ReadFile(fx.evidence(harvest.AcceptancePendingName))
	if err != nil || strings.Contains(string(body), `"state":"passed"`) || strings.Contains(string(body), `"state": "passed"`) {
		t.Fatalf("pending body %s %v", body, err)
	}
}

func (fx *resumeFixture) reviewCount(t *testing.T) int {
	t.Helper()
	cards, err := fx.db.ListCards(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, card := range cards {
		if card.Kind == model.KindReview && len(card.Deps) == 1 && card.Deps[0] == fx.cardID {
			n++
		}
	}
	return n
}

func (fx *resumeFixture) resumeNotes(t *testing.T) []loop.AcceptanceResumeNote {
	t.Helper()
	events, err := fx.db.ListEvents(context.Background(), "attempt:"+fx.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	var notes []loop.AcceptanceResumeNote
	for _, event := range events {
		if event.Type != loop.EventAcceptanceResume {
			continue
		}
		var note loop.AcceptanceResumeNote
		if err := json.Unmarshal(event.Data, &note); err != nil {
			t.Fatal(err)
		}
		notes = append(notes, note)
	}
	return notes
}

func (fx *resumeFixture) eventCount(t *testing.T, kind string) int {
	t.Helper()
	events, err := fx.db.ListEvents(context.Background(), "attempt:"+fx.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, event := range events {
		if event.Type == kind {
			n++
		}
	}
	return n
}

func (fx *resumeFixture) evidence(name string) string {
	return filepath.Join(roots.AttemptDir(fx.home, fx.attemptID, ""), name)
}

type evidenceStamp map[string][32]byte

func (fx *resumeFixture) evidenceStamp(t *testing.T) evidenceStamp {
	t.Helper()
	out := evidenceStamp{}
	for _, name := range []string{harvest.StageEvidenceName, harvest.ShortEvidenceName, "acceptance.log"} {
		body, err := os.ReadFile(fx.evidence(name))
		if err != nil {
			t.Fatal(err)
		}
		out[name] = sha256.Sum256(body)
		info, err := os.Stat(fx.evidence(name))
		if err != nil {
			t.Fatal(err)
		}
		out[name+"-mod"] = sha256.Sum256([]byte(info.ModTime().UTC().Format(time.RFC3339Nano)))
	}
	return out
}

func sameStamp(a, b evidenceStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for key, sum := range a {
		if b[key] != sum {
			return false
		}
	}
	return true
}

func (fx *resumeFixture) harvestClearsOutcomeForRepeat(t *testing.T) {
	t.Helper()
	att, err := fx.db.GetAttempt(context.Background(), fx.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	att.Outcome = ""
	if err := fx.db.UpdateAttempt(context.Background(), &att); err != nil {
		t.Fatal(err)
	}
}

func passOnSecondCommand(marker string) string {
	q := strconv.Quote(marker)
	return "if [ -f " + q + " ]; then printf 'x\\n' >> " + q + "; exit 0; fi; printf 'x\\n' > " + q + "; sleep 30"
}

func alwaysSleepCommand(marker string) string {
	q := strconv.Quote(marker)
	return "printf 'x\\n' >> " + q + "; sleep 30"
}

func markerLines(t *testing.T, path string) int {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(body), "\n") {
		if line != "" {
			n++
		}
	}
	return n
}

func writeResumeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func gitResume(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}
