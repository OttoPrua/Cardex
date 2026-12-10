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
	const approval = "objective is a done candidate; approve to merge the integration branch locally"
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
		for _, want := range []string{approval, "合并卡清单：", "finished：交付完成", "missing-summary：无可读摘要",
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
		if len(qs) != 1 || qs[0].Text != approval {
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
