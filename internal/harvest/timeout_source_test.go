package harvest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

func TestTimeoutSourceRecordingDoesNotChangeDecide(t *testing.T) {
	if got := decide(facts{Acceptance: acceptTimeout, Class: model.ErrorTimeout}); got != model.OutcomeTimeout {
		t.Fatalf("both sources: %s", got)
	}
	if got := decide(facts{Acceptance: acceptTimeout}); got != model.OutcomeTimeout {
		t.Fatalf("acceptance deadline: %s", got)
	}
	if got := decide(facts{Class: model.ErrorTimeout}); got != model.OutcomeTimeout {
		t.Fatalf("executor class: %s", got)
	}
	if got := decide(facts{ProducesCode: true, HasChanges: true, Acceptance: acceptOK, Class: model.ErrorTimeout}); got != model.OutcomePassed {
		t.Fatalf("passing candidate: %s", got)
	}
	if got := decide(facts{Acceptance: acceptTimeout, Class: model.ErrorViolation}); got != model.OutcomeViolation {
		t.Fatalf("violation: %s", got)
	}
	if got := recordedTimeoutSource(false, false, model.OutcomeTimeout); got != TimeoutSourceUnknown {
		t.Fatalf("unattributed timeout: %s", got)
	}
	if got := recordedTimeoutSource(true, false, model.OutcomePassed); got != "" {
		t.Fatalf("pass recorded %q", got)
	}

	old := "exit=0 events=0 truncated=false changes=true acceptance=timeout result=missing class="
	source, ok := TimeoutSourceFromEvidence(old)
	if ok || source != "" {
		t.Fatalf("old evidence source %q ok %v", source, ok)
	}
	if got := decide(facts{Acceptance: acceptTimeout}); got != model.OutcomeTimeout {
		t.Fatalf("old evidence changed retry outcome to %s", got)
	}
	got, ok := TimeoutSourceFromEvidence(old + " timeout_source=" + TimeoutSourceAcceptance)
	if !ok || got != TimeoutSourceAcceptance {
		t.Fatalf("acceptance evidence %q ok %v", got, ok)
	}
	got, ok = TimeoutSourceFromEvidence("class=timeout timeout_source=" + TimeoutSourceBoth)
	if !ok || got != TimeoutSourceBoth {
		t.Fatalf("both evidence %q ok %v", got, ok)
	}
	if evidenceLine(0, 0, false, true, "ok", "missing", "", "") != "exit=0 events=0 truncated=false changes=true acceptance=ok result=missing class=" {
		t.Fatal("evidence line changed when no source is recorded")
	}
}

func TestOldSummaryWithoutTimeoutSource(t *testing.T) {
	home := t.TempDir()
	path := SummaryPath(home, model.Attempt{ID: "old"})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{
  "attempt_id": "old",
  "runner": "fake",
  "channel": "cha",
  "model": "slot",
  "expected": {},
  "match": true,
  "base_commit": "abc",
  "head_commit": "def",
  "files": [],
  "acceptance": [{"command": "go test .", "exit": 1, "duration_ms": 10}]
}
`)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := LoadSummary(path)
	if err != nil {
		t.Fatal(err)
	}
	if sum.TimeoutSource != "" || len(sum.Acceptance) != 1 || sum.Acceptance[0].Stop != "" || sum.Acceptance[0].Exit != 1 {
		t.Fatalf("old summary %+v", sum)
	}
	text := FormatSummary(sum)
	if strings.Contains(text, "timeout_source") || strings.Contains(text, "\n  stop ") {
		t.Fatalf("format changed:\n%s", text)
	}

	var parsed AcceptanceResult
	if err := json.Unmarshal([]byte(`{"command":"true","exit":0,"duration_ms":1}`), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Stop != "" || parsed.Exit != 0 || !parsed.HasExitCode() {
		t.Fatalf("old command %+v reported %v", parsed, parsed.HasExitCode())
	}
}

func TestHarvestTimeoutSources(t *testing.T) {
	t.Run("passing candidate stays passed", func(t *testing.T) {
		dir, head := newRepo(t)
		write(t, dir, "b.go", "package a\n\nfunc B() {}\n")
		res, err := Harvest(context.Background(), harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"true"},
		}, 0, nil, ""))
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != model.OutcomePassed || res.TimeoutSource != "" || strings.Contains(res.Evidence, "timeout_source=") {
			t.Fatalf("outcome %s source %q evidence %s", res.Outcome, res.TimeoutSource, res.Evidence)
		}
		if res.Evidence != "exit=0 events=0 truncated=false changes=true acceptance=ok result=missing class=" {
			t.Fatalf("evidence changed: %s", res.Evidence)
		}
	})

	t.Run("deadline text in executor output is not a source", func(t *testing.T) {
		dir, head := newRepo(t)
		write(t, dir, "b.go", "package a\n\nfunc B() {}\n")
		res, err := Harvest(context.Background(), harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"true"},
		}, 0, []byte("error: context deadline exceeded\n"), ""))
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != model.OutcomePassed || res.TimeoutSource != "" {
			t.Fatalf("outcome %s source %q evidence %s", res.Outcome, res.TimeoutSource, res.Evidence)
		}
	})

	t.Run("executor class does not reclassify a passing candidate", func(t *testing.T) {
		dir, head := newRepo(t)
		write(t, dir, "b.go", "package a\n\nfunc B() {}\n")
		res, err := Harvest(context.Background(), harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"true"},
		}, 0, nil, model.ErrorTimeout))
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != model.OutcomePassed || res.ErrorClass != model.ErrorTimeout || res.TimeoutSource != "" {
			t.Fatalf("outcome %s class %s source %q", res.Outcome, res.ErrorClass, res.TimeoutSource)
		}
		if strings.Contains(res.Evidence, "timeout_source=") || !strings.Contains(res.Evidence, "class=timeout") {
			t.Fatalf("evidence %s", res.Evidence)
		}
	})

	t.Run("executor timeout", func(t *testing.T) {
		dir, head := newRepo(t)
		res, err := Harvest(context.Background(), harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev,
		}, 1, nil, model.ErrorTimeout))
		if err != nil {
			t.Fatal(err)
		}
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorTimeout, TimeoutSourceExecutor)
		if !strings.Contains(res.Evidence, "acceptance=ok") {
			t.Fatalf("evidence %s", res.Evidence)
		}
	})

	t.Run("executor timeout with a failed command is not acceptance", func(t *testing.T) {
		dir, head := newRepo(t)
		write(t, dir, "b.go", "package a\n\nfunc B() {}\n")
		res, err := Harvest(context.Background(), harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"exit 1"},
		}, 1, nil, model.ErrorTimeout))
		if err != nil {
			t.Fatal(err)
		}
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorTimeout, TimeoutSourceExecutor)
		if strings.Contains(res.Evidence, "acceptance=timeout") {
			t.Fatalf("evidence %s", res.Evidence)
		}
	})

	t.Run("process exit that says test timed out", func(t *testing.T) {
		dir, head := newRepo(t)
		write(t, dir, "b.go", "package a\n\nfunc B() {}\n")
		res, err := Harvest(context.Background(), harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"printf 'panic: test timed out\\nFAIL\\n'; exit 1"},
		}, 0, nil, ""))
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != model.OutcomeTestsFailed || res.TimeoutSource != "" || res.ErrorClass != "" {
			t.Fatalf("outcome %s class %s source %q evidence %s", res.Outcome, res.ErrorClass, res.TimeoutSource, res.Evidence)
		}
		if strings.Contains(res.Evidence, "timeout_source=") || !strings.Contains(res.Evidence, "acceptance=failed") {
			t.Fatalf("evidence %s", res.Evidence)
		}
	})

	t.Run("host acceptance deadline", func(t *testing.T) {
		dir, head := newRepo(t)
		home := t.TempDir()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		in := harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 0, nil, "")
		in.Home = home
		start := time.Now()
		res, err := Harvest(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("acceptance hung for %s", time.Since(start))
		}
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorTimeout, TimeoutSourceAcceptance)
		if !strings.Contains(res.Evidence, "acceptance=timeout") {
			t.Fatalf("evidence %s", res.Evidence)
		}
		sum := readSummary(t, home, "att")
		if sum.TimeoutSource != TimeoutSourceAcceptance || len(sum.Acceptance) != 1 || sum.Acceptance[0].Stop != acceptanceDeadlineStop {
			t.Fatalf("summary source %q acceptance %+v", sum.TimeoutSource, sum.Acceptance)
		}
		if !strings.Contains(FormatSummary(sum), "timeout_source "+TimeoutSourceAcceptance) || !strings.Contains(FormatSummary(sum), "stop "+acceptanceDeadlineStop) {
			t.Fatalf("format:\n%s", FormatSummary(sum))
		}
		log, err := os.ReadFile(filepath.Join(roots.AttemptDir(home, "att", ""), "acceptance.log"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(log), `command="sleep 30" exit=`) || !strings.Contains(string(log), "stop="+acceptanceDeadlineStop) {
			t.Fatalf("log %s", log)
		}
		attemptDir := roots.AttemptDir(home, "att", "")
		for _, name := range []string{StageEvidenceName, ShortEvidenceName} {
			if _, err := os.Stat(filepath.Join(attemptDir, name)); !os.IsNotExist(err) {
				t.Fatalf("candidate artifact %s: %v", name, err)
			}
		}
	})

	t.Run("executor and acceptance both", func(t *testing.T) {
		dir, head := newRepo(t)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		res, err := Harvest(ctx, harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 1, nil, model.ErrorTimeout))
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("acceptance hung for %s", time.Since(start))
		}
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorTimeout, TimeoutSourceBoth)
	})

	t.Run("violation still wins and acceptance source is kept", func(t *testing.T) {
		dir, head := newRepo(t)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		res, err := Harvest(ctx, harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 0, nil, model.ErrorViolation))
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != model.OutcomeViolation || res.ErrorClass != model.ErrorViolation || res.TimeoutSource != TimeoutSourceAcceptance {
			t.Fatalf("outcome %s class %s source %q", res.Outcome, res.ErrorClass, res.TimeoutSource)
		}
	})

	t.Run("budget limited acceptance deadline keeps timeout outcome", func(t *testing.T) {
		dir, head := newRepo(t)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		res, err := Harvest(ctx, harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 1, nil, model.ErrorBudgetLimited))
		if err != nil {
			t.Fatal(err)
		}
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorBudgetLimited, TimeoutSourceAcceptance)
	})

	t.Run("failed command then host deadline", func(t *testing.T) {
		dir, head := newRepo(t)
		home := t.TempDir()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		in := harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"exit 1", "sleep 30"},
		}, 0, nil, "")
		in.Home = home
		start := time.Now()
		res, err := Harvest(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("acceptance hung for %s", time.Since(start))
		}
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorTimeout, TimeoutSourceAcceptance)
		sum := readSummary(t, home, "att")
		if len(sum.Acceptance) != 2 || sum.Acceptance[0].Stop != "" || sum.Acceptance[0].Exit != 1 || sum.Acceptance[1].Stop != acceptanceDeadlineStop {
			t.Fatalf("acceptance %+v", sum.Acceptance)
		}
	})

	t.Run("parent cancel is not an acceptance timeout", func(t *testing.T) {
		dir, head := newRepo(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(200 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		res, err := Harvest(ctx, harvestInput(dir, head, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 0, nil, ""))
		if time.Since(start) > 5*time.Second {
			t.Fatalf("cancel hung for %s", time.Since(start))
		}
		if err == nil || res.Outcome == model.OutcomeTimeout || res.TimeoutSource != "" {
			t.Fatalf("err %v outcome %s source %q", err, res.Outcome, res.TimeoutSource)
		}
	})
}

func assertTimeoutSource(t *testing.T, res Result, outcome model.Outcome, class model.ErrorClass, source string) {
	t.Helper()
	if res.Outcome != outcome || res.ErrorClass != class || res.TimeoutSource != source {
		t.Fatalf("outcome %s class %s source %q evidence %s", res.Outcome, res.ErrorClass, res.TimeoutSource, res.Evidence)
	}
	got, ok := TimeoutSourceFromEvidence(res.Evidence)
	if !ok || got != source || evidenceField(res.Evidence, "acceptance") == source {
		t.Fatalf("evidence source %q ok %v line %s", got, ok, res.Evidence)
	}
}

func evidenceField(evidence, key string) string {
	i := strings.Index(evidence, key+"=")
	if i < 0 {
		return ""
	}
	rest := evidence[i+len(key)+1:]
	if sp := strings.IndexAny(rest, " \t\n"); sp >= 0 {
		rest = rest[:sp]
	}
	return rest
}
