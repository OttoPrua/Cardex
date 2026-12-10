package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestObjectiveBriefNodeTree(t *testing.T) {
	home, ctx := t.TempDir(), t.Context()
	db := openBriefDB(t, home)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.CreateProject(ctx, &model.Project{ID: "p"}))
	must(db.CreateObjective(ctx, &model.Objective{
		ID: "o", Project: "p", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive,
	}))
	for _, n := range []model.DesignNode{
		{ID: "root", Layer: model.LayerDirection, Status: model.NodeFrozen},
		{ID: "child", Parent: "root", Layer: model.LayerModule, Status: model.NodeDrafting},
	} {
		n.Objective = "o"
		must(db.CreateNode(ctx, &n))
	}
	must(db.CreateCard(ctx, &model.Card{ID: "c", Objective: "o", Node: "child", Kind: model.KindDev, Status: model.CardWaiting, WaitReason: "claim held by c-other"}))
	for _, q := range []model.Question{
		{ID: "breaker-now", Text: "fallback text"},
		{ID: "breaker-old", Text: "old breaker", Answer: "approve"},
	} {
		q.Objective, q.Scope, q.ScopeKind, q.Kind = "o", "root", "node", model.QuestionBreaker
		must(db.CreateQuestion(ctx, &q))
	}
	must(db.AppendEvent(ctx, &model.Event{Entity: "notice:breaker-now", Type: "notice_due", Data: json.RawMessage(`{"kind":"breaker","objective":"o","text":"breaker: repeated failures"}`)}))
	must(db.Close())
	run := func(args ...string) string {
		t.Helper()
		code, out, stderr := runMain(t, append([]string{"--home", home, "objective", "brief", "o"}, args...)...)
		if code != 0 || stderr != "" {
			t.Fatalf("%d %q", code, stderr)
		}
		return out
	}
	defaultJSON := run("--json")
	if strings.Contains(defaultJSON, "node_tree") || defaultJSON != run("--node-tree=false", "--json") {
		t.Fatalf("default view changed: %s", defaultJSON)
	}
	if out := run("--node-tree"); !strings.Contains(out, "\n  root\tdirection\tfrozen\tblocked: breaker-now: breaker: repeated failures\n    child\tmodule\tdrafting\tin_progress\tblocked: c: claim held by c-other\n") {
		t.Fatalf("wrong node tree: %s", out)
	}
	var view objectiveResumeView
	must(json.Unmarshal([]byte(run("--node-tree", "--json")), &view))
	if view.NodeTree == nil || len(*view.NodeTree) != 2 {
		t.Fatalf("missing nodes: %+v", view)
	}
	child, root := (*view.NodeTree)[0], (*view.NodeTree)[1]
	if child.Parent != "root" || !child.InProgress || root.Status != model.NodeFrozen || root.InProgress || len(root.BlockedReasons) != 1 {
		t.Fatalf("bad node tree: %+v", *view.NodeTree)
	}
	absent := filepath.Join(home, "absent")
	if code, _, _ := runMain(t, "--home", absent, "objective", "brief", "o", "--node-tree"); code != 1 {
		t.Fatalf("expected missing home error, got %d", code)
	}
	if _, err := os.Stat(absent); !os.IsNotExist(err) {
		t.Fatalf("read-only tree touched absent home: %v", err)
	}
}
