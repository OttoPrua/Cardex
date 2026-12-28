package harvest

import (
	"context"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSpeedSummaryMatch(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	in := Input{
		Attempt:       model.Attempt{ID: "a", Route: model.Route{Channel: "codex", Model: "m", Speed: model.SpeedFast}, BaseCommit: "base"},
		ExpectedSpeed: model.SpeedFast, ExpectedChannel: "codex", ExpectedModel: "m",
	}
	sum := buildSummary(context.Background(), in, "", "base", nil, "", false)
	if sum.Speed != model.SpeedFast || sum.Expected.Speed != model.SpeedFast || !sum.Match {
		t.Fatalf("summary %+v", sum)
	}
	if !strings.Contains(FormatSummary(sum), "speed fast") {
		t.Fatalf("format %s", FormatSummary(sum))
	}
	in.Attempt.Route.Speed = ""
	sum = buildSummary(context.Background(), in, "", "base", nil, "", false)
	if sum.Match || sum.Speed != "" {
		t.Fatalf("mismatch still matched %+v", sum)
	}
}
