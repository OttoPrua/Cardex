package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

func TestDoneReport(t *testing.T) {
	t.Run("auto uses real acceptance and only merged cards", func(t *testing.T) {
		repo, mainSHA := integrationRepo(t)
		f := readyDone(t, repo)
		obj := f.objective()
		obj.Mode = model.ModeAuto
		obj.Acceptance.Checklist = []string{"人工验证启动画面"}
		if err := f.db.UpdateObjective(f.ctx, &obj); err != nil {
			t.Fatal(err)
		}
		f.card(model.Card{ID: "done-not-merged", Status: model.CardDone})
		f.card(model.Card{ID: "missing-summary", Status: model.CardMerged})
		for i, line := range []string{"旧摘要", "交付完成"} {
			a := f.attempt(model.Card{ID: "finished"}, i, model.OutcomePassed, "", "")
			if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "attempt:" + a.ID, Type: "dev_disposed"}); err != nil {
				t.Fatal(err)
			}
			dir := roots.AttemptDir(f.home, a.ID, a.PromptPath)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "result.md"), []byte("\uFEFF## 结论\r\n"+line+"\r\n第二行不公开\r\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		f.step()
		qs := questionsKind(f, model.QuestionDone)
		if len(qs) != 1 || qs[0].Answer != "" || gitSHA(t, repo, "main") != mainSHA {
			t.Fatalf("approval or primary changed: %+v", qs)
		}
		text := qs[0].Text
		intSHA := gitSHA(t, repo, "integration")
		wantApproval := "objective is a done candidate for " + intSHA + "; approve to merge the integration branch locally (manual)"
		for _, want := range []string{wantApproval, "合并卡清单：", "finished：交付完成", "missing-summary：无可读摘要",
			"集成验收命令与结果：", `"test -f marker"：通过（exit=0）`, "未验证项：", "执行摘要不可用", "人工验证启动画面"} {
			if !strings.Contains(text, want) {
				t.Fatalf("missing %q in %s", want, text)
			}
		}
		for _, unwanted := range []string{"旧摘要", "第二行不公开", "done-not-merged"} {
			if strings.Contains(text, unwanted) {
				t.Fatalf("unexpected %q in %s", unwanted, text)
			}
		}
		t.Log(text)
	})
	t.Run("manual text stays unchanged", func(t *testing.T) {
		repo, _ := integrationRepo(t)
		f := readyDone(t, repo)
		f.step()
		qs := questionsKind(f, model.QuestionDone)
		wantApproval := "objective is a done candidate for " + gitSHA(t, repo, "integration") + "; approve to merge the integration branch locally (manual)"
		if len(qs) != 1 || qs[0].Text != wantApproval {
			t.Fatalf("manual approval text changed: %+v", qs)
		}
	})
	t.Run("no configured checks are not reported as passed", func(t *testing.T) {
		f := newFx(t, model.ModeAuto)
		f.step()
		qs := questionsKind(f, model.QuestionDone)
		if len(qs) != 1 || !strings.Contains(qs[0].Text, "未配置，未运行") || strings.Contains(qs[0].Text, "exit=0") {
			t.Fatalf("wrong empty-acceptance report: %+v", qs)
		}
	})
}

func TestDoneReportUsesAppliedNormalization(t *testing.T) {
	f := newFx(t, model.ModeAuto)
	source := f.card(model.Card{ID: "design", Kind: model.KindDesign, Status: model.CardMerged})
	original := f.attempt(source, 0, model.OutcomePassed, "", "")
	normalizer := f.card(model.Card{ID: "normalize", Kind: model.KindNormalize, Status: model.CardDone, Deps: []string{source.ID}})
	applied := f.attempt(normalizer, 0, model.OutcomePassed, "", "")
	retry := f.attempt(normalizer, 1, model.OutcomePassed, "", "")
	d := Deps{Store: f.db}
	if err := d.noteNormalizeResolution(f.ctx, normalizationLink{
		SourceCard: source.ID, SourceAttempt: original.ID, Normalize: normalizer.ID, NormalizeAttempt: applied.ID, Reason: normalizeApplied,
	}); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		attempt model.Attempt
		summary string
	}{{original, "old"}, {applied, "corrected"}, {retry, "unused"}} {
		attempt, summary := fixture.attempt, fixture.summary
		dir := roots.AttemptDir(f.home, attempt.ID, attempt.PromptPath)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "result.md"), []byte("## 结论\n"+summary), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := loadSnap(f.ctx, f.db, f.obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	st := step{ctx: f.ctx, db: f.db, home: f.home, snap: snapshot}
	if out := st.doneReport(); !strings.Contains(out, "- design：corrected\n") {
		t.Fatal(out)
	}
}
