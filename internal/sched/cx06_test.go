package sched

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
)

func TestPR4ExhaustionScopeIsolation(t *testing.T) {
	r, db, _, now := subscriptionDispatch(t)
	t.Setenv("CARDEX_HOME", r.Home)
	t.Setenv("GOCACHE", filepath.Join(r.Home, "go-build"))
	ctx := t.Context()
	ch := model.Channel{ID: "shared", Runner: model.RunnerFake, Models: []string{"pool-a", "pool-b"}, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: "scoped", Route: model.Route{Channel: ch.ID, Model: "pool-a"}, EndedAt: *now,
		ErrorClass:   model.ErrorQuotaHit,
		ErrorExcerpt: "ActionRequiredError: You're out of usage. Switch to another model. Resets in 3h58m17s",
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	if err := r.observePoolFailure(ctx, db, attempt); err != nil {
		t.Fatal(err)
	}
	reset := now.Add(3*time.Hour + 58*time.Minute + 17*time.Second)
	pool := quota.PoolForChannel(r.Home, ch)
	active := quota.ActiveExhaustion(r.Home, pool, *now)
	if !active.Blocks(pool, "pool-a") || active.Blocks(pool, "pool-b") {
		t.Fatalf("sub-pool scopes = %v", active)
	}
	if got, ok := quotaReset(r.Home, attempt); !ok || !got.Equal(reset) {
		t.Fatalf("quotaReset = %v, %v; want %v", got, ok, reset)
	}
	if got, ok := quotaReset(r.Home, attempt); !ok || !got.Equal(reset) {
		t.Fatalf("replayed quotaReset = %v, %v; want %v", got, ok, reset)
	}
	policy := r.poolPolicy(ctx, []model.Channel{ch})
	if !policy.PoolBlocked(ch.ID, "pool-a") || policy.PoolBlocked(ch.ID, "pool-b") {
		t.Fatal("sibling sub-pool was not dispatchable")
	}
	ledger, err := r.quotaView(ctx, db, []model.Channel{ch})
	if err != nil {
		t.Fatal(err)
	}
	estimate, err := ledger.Remaining(ctx, ch.ID)
	if err != nil || estimate.Blocked {
		t.Fatalf("model-scoped replay blocked the whole channel: %+v, %v", estimate, err)
	}

	for i, excerpt := range []string{"quota exhausted", "insufficient credits"} {
		if err := quota.ClearExhaustionPool(r.Home, pool, *now); err != nil {
			t.Fatal(err)
		}
		attempt.ID = excerpt
		*now = now.Add(time.Duration(i+1) * time.Second)
		attempt.EndedAt = *now
		attempt.ErrorExcerpt = excerpt + "; Resets in 45m"
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		if err := r.observePoolFailure(ctx, db, attempt); err != nil {
			t.Fatal(err)
		}
		policy = r.poolPolicy(ctx, []model.Channel{ch})
		if !policy.PoolBlocked(ch.ID, "pool-a") || !policy.PoolBlocked(ch.ID, "pool-b") {
			t.Fatalf("%q did not block every sub-pool", excerpt)
		}
		ledger, err := r.quotaView(ctx, db, []model.Channel{ch})
		if err != nil {
			t.Fatal(err)
		}
		estimate, err := ledger.Remaining(ctx, ch.ID)
		if err != nil || !estimate.Blocked || !estimate.Reset.Equal(now.Add(45*time.Minute)) {
			t.Fatalf("%q channel ledger = %+v, %v", excerpt, estimate, err)
		}
	}
}

func TestPR4LegacyPoolIdentitySurvivesUpgrade(t *testing.T) {
	r, db, _, now := subscriptionDispatch(t)
	t.Setenv("CARDEX_HOME", r.Home)
	t.Setenv("GOCACHE", filepath.Join(r.Home, "go-build"))
	ctx := t.Context()
	ch := model.Channel{ID: "legacy-usage", Runner: model.RunnerAGY, SourceGroup: "unconfirmed", Models: []string{"gemini-3", "pool-b"}, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	legacy := quota.ExhaustionPool{Provider: "antigravity", Key: "channel:" + ch.ID}
	dir := filepath.Join(r.Home, "subscription-usage")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pool-"+legacy.Identity()+".json")
	data := `{"runtime:gemini":{"scope":"gemini","at":"` + now.Format(time.RFC3339) +
		`","reset":"` + now.Add(time.Hour).Format(time.RFC3339) + `","empty":true}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := r.poolPolicy(ctx, []model.Channel{ch})
	if !policy.PoolBlocked(ch.ID, "gemini-3") || policy.PoolBlocked(ch.ID, "pool-b") {
		t.Fatal("legacy pool file did not preserve the scoped block")
	}
	attempt := model.Attempt{
		ID: "in-flight", Route: model.Route{Channel: ch.ID, Model: "pool-b"}, EndedAt: now.Add(time.Second),
		ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: "quota exhausted; try again in 45m",
		RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{Runner: ch.Runner, ExhaustionPoolID: legacy.Identity()}},
	}
	if err := r.observePoolFailure(ctx, db, attempt); err != nil {
		t.Fatal(err)
	}
	if active := quota.ActiveExhaustion(r.Home, legacy, attempt.EndedAt); !active["*"] || !active["gemini"] {
		t.Fatalf("in-flight attempt did not update the legacy pool: %v", active)
	}
}

func TestPR4MultiModelNonConfirmedPromptEchoAndProviderNeutralObservation(t *testing.T) {
	const modelDiag = "ActionRequiredError: Increase limits for faster responses You're out of usage. Switch to Auto for more requests."

	t.Run("non-confirmed quota hit stays in channel ledger", func(t *testing.T) {
		r, db, _, now := subscriptionDispatch(t)
		t.Setenv("CARDEX_HOME", r.Home)
		t.Setenv("GOCACHE", filepath.Join(r.Home, "go-build"))
		ctx := t.Context()
		ch := model.Channel{ID: "multi", Runner: model.RunnerFake, Models: []string{"pool-a", "pool-b"}, Health: model.HealthOK}
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "plain-quota-hit", Route: model.Route{Channel: ch.ID, Model: "pool-a"}, EndedAt: *now,
			Outcome: model.OutcomeQuotaHit, ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: "quota hit; Resets in 2h",
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		if err := r.observePoolFailure(ctx, db, attempt); err != nil {
			t.Fatal(err)
		}
		ledger, err := r.quotaView(ctx, db, []model.Channel{ch})
		if err != nil {
			t.Fatal(err)
		}
		estimate, err := ledger.Remaining(ctx, ch.ID)
		if err != nil || !estimate.Blocked || !estimate.Reset.Equal(now.Add(2*time.Hour)) {
			t.Fatalf("non-confirmed ErrorQuotaHit dropped from channel ledger: %+v, %v", estimate, err)
		}
	})

	t.Run("prompt echo does not exhaust pool and preserves channel ledger block", func(t *testing.T) {
		r, db, _, now := subscriptionDispatch(t)
		t.Setenv("CARDEX_HOME", r.Home)
		t.Setenv("GOCACHE", filepath.Join(r.Home, "go-build"))
		ctx := t.Context()
		ch := model.Channel{ID: "echo-multi", Runner: model.RunnerFake, Models: []string{"pool-a", "pool-b"}, Health: model.HealthOK}
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		dir := roots.AttemptDirFor(r.Home, "echo-att")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		promptPath := filepath.Join(dir, "prompt.txt")
		if err := os.WriteFile(promptPath, []byte("Task:\n"+modelDiag), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte("/goal Task:\n"+modelDiag+"\nquota hit; Resets in 2h"), 0o600); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "echo-att", Route: model.Route{Channel: ch.ID, Model: "pool-a"}, PromptPath: promptPath,
			EndedAt: *now, Outcome: model.OutcomeQuotaHit, ErrorClass: model.ErrorQuotaHit,
			ErrorExcerpt: modelDiag + "\nquota hit; Resets in 2h",
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		if err := r.observePoolFailure(ctx, db, attempt); err != nil {
			t.Fatal(err)
		}
		pool := quota.PoolForChannel(r.Home, ch)
		if active := quota.ActiveExhaustion(r.Home, pool, *now); len(active) != 0 {
			t.Fatalf("prompt echo created active pool exhaustion: %v", active)
		}
		if states := quota.SuspectedExhaustions(r.Home, pool); len(states) != 0 {
			t.Fatalf("prompt echo created suspected pool exhaustion: %+v", states)
		}
		ledger, err := r.quotaView(ctx, db, []model.Channel{ch})
		if err != nil {
			t.Fatal(err)
		}
		estimate, err := ledger.Remaining(ctx, ch.ID)
		if err != nil || !estimate.Blocked || !estimate.Reset.Equal(now.Add(2*time.Hour)) {
			t.Fatalf("prompt echo suppressed channel ledger block: %+v, %v", estimate, err)
		}
	})

	t.Run("model subscription exhaustion works without RunnerCursor hardcoding", func(t *testing.T) {
		r, db, _, now := subscriptionDispatch(t)
		t.Setenv("CARDEX_HOME", r.Home)
		t.Setenv("GOCACHE", filepath.Join(r.Home, "go-build"))
		ctx := t.Context()
		ch := model.Channel{ID: "neutral-multi", Runner: model.RunnerFake, Models: []string{"auto", "pool-b"}, Health: model.HealthOK}
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		dir := roots.AttemptDirFor(r.Home, "neutral-model-out")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		promptPath := filepath.Join(dir, "prompt.txt")
		if err := os.WriteFile(promptPath, []byte("normal task"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte(modelDiag), 0o600); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "neutral-model-out", Route: model.Route{Channel: ch.ID, Model: "auto"}, PromptPath: promptPath,
			EndedAt: *now, Outcome: model.OutcomeQuotaHit, ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: modelDiag,
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		if err := r.observePoolFailure(ctx, db, attempt); err != nil {
			t.Fatal(err)
		}
		policy := r.poolPolicy(ctx, []model.Channel{ch})
		if !policy.PoolBlocked(ch.ID, "auto") || policy.PoolBlocked(ch.ID, "pool-b") {
			t.Fatal("provider-neutral model exhaustion did not isolate only the exhausted model")
		}
		ledger, err := r.quotaView(ctx, db, []model.Channel{ch})
		if err != nil {
			t.Fatal(err)
		}
		estimate, err := ledger.Remaining(ctx, ch.ID)
		if err != nil || estimate.Blocked {
			t.Fatalf("model exhaustion leaked into whole-channel ledger: %+v, %v", estimate, err)
		}
	})
}

func TestPR4ObservePoolFailureLoadsConfigBeforeWriteTx(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "exhaustion_pool.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	checked := map[string]bool{}
	for _, declaration := range file.Decls {
		fn, ok := declaration.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		checked[fn.Name.Name] = true
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || selector.Sel.Name != "WithWriteTx" {
				return true
			}
			for _, arg := range call.Args {
				ast.Inspect(arg, func(inner ast.Node) bool {
					innerCall, ok := inner.(*ast.CallExpr)
					if !ok {
						return true
					}
					innerSel, ok := innerCall.Fun.(*ast.SelectorExpr)
					if ok && innerSel.Sel.Name == "LoadConfig" {
						pos := fset.Position(innerCall.Pos())
						t.Errorf("%s calls LoadConfig inside WithWriteTx at %s", fn.Name.Name, pos)
					}
					return true
				})
			}
			return true
		})
	}
	for _, required := range []string{"observePoolFailure", "observeSuspectedPoolResult", "reservePoolRecheck"} {
		if !checked[required] {
			t.Fatalf("%s not found in exhaustion_pool.go", required)
		}
	}
}
