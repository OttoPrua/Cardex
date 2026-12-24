package sched

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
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
		ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: "usage limit reached; Resets in 3h58m17s",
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

	attempt.ID = "whole"
	attempt.EndedAt = now.Add(time.Second)
	attempt.ErrorClass = model.ErrorSubscriptionExhausted
	if err := r.observePoolFailure(ctx, db, attempt); err != nil {
		t.Fatal(err)
	}
	policy = r.poolPolicy(ctx, []model.Channel{ch})
	if !policy.PoolBlocked(ch.ID, "pool-a") || !policy.PoolBlocked(ch.ID, "pool-b") {
		t.Fatal("whole-subscription exhaustion did not block every sub-pool")
	}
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
	var body *ast.BlockStmt
	for _, declaration := range file.Decls {
		if fn, ok := declaration.(*ast.FuncDecl); ok && fn.Name.Name == "observePoolFailure" {
			body = fn.Body
			break
		}
	}
	if body == nil {
		t.Fatal("observePoolFailure not found")
	}
	var loadConfig, writeTx token.Pos
	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch selector.Sel.Name {
		case "LoadConfig":
			if loadConfig == token.NoPos {
				loadConfig = call.Pos()
			}
		case "WithWriteTx":
			if writeTx == token.NoPos {
				writeTx = call.Pos()
			}
		}
		return true
	})
	if loadConfig == token.NoPos || writeTx == token.NoPos || loadConfig > writeTx {
		t.Fatalf("LoadConfig position %v, WithWriteTx position %v", loadConfig, writeTx)
	}
}
