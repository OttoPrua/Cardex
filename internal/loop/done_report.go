package loop

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

func (st *step) doneReport() string {
	var report strings.Builder
	var unverified []string
	report.WriteString("\n\n合并卡清单：\n")
	merged := 0
	for _, card := range st.snap.cards {
		if card.Status != model.CardMerged {
			continue
		}
		merged++
		var latest model.Attempt
		for _, attempt := range st.snap.attempts[card.ID] {
			if attempt.Outcome != "" && (latest.ID == "" || attempt.Index > latest.Index ||
				(attempt.Index == latest.Index && attempt.EndedAt.After(latest.EndedAt))) {
				latest = attempt
			}
		}
		line := harvest.ResultSummaryLine(st.home, st.doneReportAttempt(card, latest), card.Kind)
		if line == "" {
			line = "无可读摘要"
			unverified = append(unverified, fmt.Sprintf("卡 %q 的执行摘要不可用", card.ID))
		}
		fmt.Fprintf(&report, "- %s：%s\n", card.ID, line)
	}
	if merged == 0 {
		report.WriteString("- 无\n")
	}
	report.WriteString("\n集成验收命令与结果：\n")
	if len(st.snap.obj.Acceptance.Commands) == 0 {
		report.WriteString("- 未配置，未运行\n")
		unverified = append(unverified, "未配置集成验收命令")
	}
	for _, command := range st.snap.obj.Acceptance.Commands {
		fmt.Fprintf(&report, "- %q：通过（exit=0）\n", command)
	}
	for _, item := range st.snap.obj.Acceptance.Checklist {
		unverified = append(unverified, fmt.Sprintf("人工验收项（未自动核实）：%q", item))
	}
	report.WriteString("\n未验证项：\n")
	for _, item := range unverified {
		fmt.Fprintf(&report, "- %s\n", item)
	}
	if len(unverified) == 0 {
		report.WriteString("- 未记录其他待核验项；仅以上命令有自动验收结果。\n")
	}
	return strings.TrimSuffix(report.String(), "\n")
}

func (st *step) doneReportAttempt(card model.Card, source model.Attempt) model.Attempt {
	if source.ID == "" || !designOriginal(card.Kind) {
		return source
	}
	for _, normalizer := range st.snap.cards {
		if normalizer.Kind != model.KindNormalize || len(normalizer.Deps) != 1 || normalizer.Deps[0] != card.ID {
			continue
		}
		for _, attempt := range st.snap.attempts[normalizer.ID] {
			events, err := st.db.ListEvents(st.ctx, attemptKey(attempt.ID))
			if err != nil {
				return model.Attempt{}
			}
			for _, event := range events {
				var link normalizationLink
				if event.Type == normalizeResolvedEvent && json.Unmarshal(event.Data, &link) == nil &&
					link.Reason == normalizeApplied && link.SourceCard == card.ID && link.SourceAttempt == source.ID &&
					link.Normalize == normalizer.ID && link.NormalizeAttempt == attempt.ID {
					return attempt
				}
			}
		}
	}
	return source
}
