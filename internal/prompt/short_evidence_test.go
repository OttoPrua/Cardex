package prompt

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestReviewPromptConsumesBoundShortPack(t *testing.T) {
	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	pack := harvest.ShortEvidencePack{
		Version: harvest.ShortEvidenceVersion, Attempt: "att", Card: "dev", Kind: model.KindDev,
		Base: base, Head: head,
		Checks:     []harvest.ShortCheck{{Command: "go test ./internal/prompt", Exit: 0}},
		Paths:      []string{"internal/prompt/short_evidence.go"},
		Unverified: []harvest.UnverifiedItem{{Item: "author_session", Reason: "not_copied"}, {Item: "acceptance_output", Reason: "exit_only"}},
		Verdict:    harvest.VerdictCoordinate{Status: harvest.VerdictBound, Base: base, Head: head},
	}
	body, err := json.Marshal(pack)
	if err != nil {
		t.Fatal(err)
	}
	stage := `{"version":1,"stage":"independent_review","source":{"attempt":"att","base":"` + base + `","candidate":"` + head + `","kind":"dev"},"short_evidence":` + string(body) + `}`
	out := mustBuild(t, context.Background(), Input{
		Card:  card(model.KindReview, "review the frozen change"),
		Stage: &StageContext{Data: json.RawMessage(stage), Review: true},
	})
	unverified := strings.Index(out, "未证实\n")
	coordinate := strings.Index(out, "verdict 坐标：bound "+base+" "+head)
	if unverified < 0 || coordinate < unverified {
		t.Fatalf("unverified items were not listed before the coordinate:\n%s", out)
	}
	for _, want := range []string{"短证据包 v1", "base " + base, "head " + head, "- author_session not_copied", "independent_review", "go test ./internal/prompt"} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestReviewPromptRejectsDamagedShortPack(t *testing.T) {
	const (
		authorLog  = "AUTHOR-SESSION-LOG-9f3a"
		oldVerdict = "OLD-CONCLUSION-9f3a"
	)
	sourceBase := strings.Repeat("c", 40)
	sourceHead := strings.Repeat("d", 40)
	packBase := strings.Repeat("1", 40)
	packHead := strings.Repeat("2", 40)
	stage := `{"version":1,"stage":"independent_review","source":{"attempt":"att","base":"` + sourceBase + `","candidate":"` + sourceHead + `"},"short_evidence":{"version":1,"base":"` + packBase + `","head":"` + packHead + `","conclusion":"` + oldVerdict + `","author_log":"` + authorLog + `"}}`
	out := mustBuild(t, context.Background(), Input{
		Card:  card(model.KindReview, "review without a bound pack"),
		Stage: &StageContext{Data: json.RawMessage(stage), Review: true},
	})
	if !strings.Contains(out, "verdict 坐标：unknown") || strings.Contains(out, "verdict 坐标：bound") {
		t.Fatalf("damaged pack was not unknown:\n%s", out)
	}
	for _, secret := range []string{authorLog, oldVerdict, packBase, packHead} {
		if strings.Contains(out, secret) {
			t.Fatalf("prompt reused %q from a damaged pack", secret)
		}
	}
	if !strings.Contains(out, sourceBase) || !strings.Contains(out, "independent_review") {
		t.Fatal("damaged pack replaced the stage input")
	}
}

func TestReviewPromptMissingShortPackIsUnknown(t *testing.T) {
	const invented = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	stage := `{"version":1,"stage":"independent_review","evidence_status":"unavailable","reason":"stage_evidence_unavailable"}`
	out := mustBuild(t, context.Background(), Input{
		Card:  card(model.KindReview, "review with no pack"),
		Stage: &StageContext{Data: json.RawMessage(stage), Review: true, ReviewUnavailable: true},
	})
	if !strings.Contains(out, "verdict 坐标：unknown") || strings.Contains(out, invented) || strings.Contains(out, "verdict 坐标：bound") {
		t.Fatalf("missing pack did not stay unknown:\n%s", out)
	}
	if !strings.Contains(out, `"evidence_status":"unavailable"`) {
		t.Fatal("missing pack replaced the stage input")
	}
}
