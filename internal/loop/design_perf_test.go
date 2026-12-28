package loop

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

type designReads struct {
	context.Context
	queries, bodies, routes, broadEvents, noticeSweeps int
}

func (r *designReads) Value(key any) any {
	value := r.Context.Value(key)
	if tx, ok := value.(sqlExecer); ok {
		return designReadTx{tx, r}
	}
	return value
}

type designReadTx struct {
	sqlExecer
	r *designReads
}

func (tx designReadTx) count(q string) {
	tx.r.queries++
	if strings.Contains(q, "body") && strings.Contains(q, "FROM cards") {
		tx.r.bodies++
	}
	if strings.Contains(q, "route_reason") && strings.Contains(q, "FROM attempts") {
		tx.r.routes++
	}
	if strings.Contains(q, "substr(entity, 9) NOT IN") {
		tx.r.broadEvents++
	}
	if strings.Contains(q, "entity >= 'notice:'") {
		tx.r.noticeSweeps++
	}
}

func (tx designReadTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	tx.count(q)
	return tx.sqlExecer.QueryContext(ctx, q, args...)
}

func (tx designReadTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	tx.count(q)
	return tx.sqlExecer.QueryRowContext(ctx, q, args...)
}

func TestDesignMultiObjectiveSweep(t *testing.T) {
	f := newFx(t, model.ModeManual)
	db := f.db
	ctx := WithStore(WithHome(t.Context(), f.home), db)
	body := strings.Repeat("x", 64<<10)
	data := []byte(`{"history":"` + body + `"}`)
	const count = 50 // 30 auto (with and without nodes), 20 manual
	if err := db.WithTx(ctx, func(tx context.Context) error {
		for i := 1; i < count; i++ {
			obj := f.obj
			obj.ID = fmt.Sprintf("obj-%d", i)
			if i%5 >= 2 {
				obj.Mode = model.ModeAuto
			}
			if err := db.CreateObjective(tx, &obj); err != nil {
				return err
			}
			node := ""
			if i%2 == 0 {
				node = "node-" + obj.ID
				if err := db.CreateNode(tx, &model.DesignNode{ID: node, Objective: obj.ID, Layer: model.LayerDetail, Status: model.NodeDrafting}); err != nil {
					return err
				}
			}
			for j := range 11 {
				card := model.Card{
					ID: fmt.Sprintf("c-%d-%d", i, j), Objective: obj.ID, Node: node,
					Kind: model.KindDev, Status: model.CardMerged, Tier: model.TierT1,
					Body: body, Budget: model.Budget{HardTokens: 100},
				}
				if j == 10 {
					card.Status = model.CardWaiting
					if node != "" {
						card.Kind = model.KindDesign
					}
				}
				if err := db.CreateCard(tx, &card); err != nil {
					return err
				}
				if j == 10 {
					continue
				}
				a := model.Attempt{ID: "a-" + card.ID, Card: card.ID, Index: 1, Outcome: model.OutcomePassed}
				if err := db.CreateAttempt(tx, &a); err != nil {
					return err
				}
				for _, ev := range []model.Event{
					{Entity: attemptKey(a.ID), Type: evAbsorbed},
					{Entity: attemptKey(a.ID), Type: "dev_disposed"},
					{Entity: "card:" + card.ID, Type: "card_status", Data: data},
				} {
					if err := db.AppendEvent(tx, &ev); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A single unrelated manual attempt amplified the former orphan lookup
	// across both snapshots of every auto objective.
	raw, err := sql.Open("sqlite", filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec(`WITH RECURSIVE hist(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM hist WHERE i<50000)
        INSERT INTO events (id,ts,entity,event_type,data)
        SELECT 'hist-'||i,'2026-01-01T00:00:00Z','attempt:a-c-5-0','trace','{}' FROM hist`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO events(id,ts,entity,event_type,data)
        VALUES ('due','2026-01-01T00:00:00Z','notice:prior','notice_due','{"kind":"budget_reminder"}'),
               ('sent','2026-01-01T00:00:01Z','notice:prior','notice_delivered','{}')`); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	gitLog := filepath.Join(f.home, "git.calls")
	// A shell script cannot stand in for git.exe on Windows. The SQL
	// checks and the real repository checks still run on every platform.
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(f.home, "git"), []byte("#!/bin/sh\necho called >> \"$0.calls\"\nexit 1\n"), 0755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", f.home+string(os.PathListSeparator)+path)
	}
	eng := New(db, workspace.Git{}, nil)
	// As in TestAdvanceNodesSharesListUntilReviewCreated, count calls at
	// the real SQLite transaction, including queries issued below the loop.
	reads := &designReads{}
	start := time.Now()
	if err := db.WithTx(WithNoticeSweep(ctx), func(tx context.Context) error {
		reads.Context = tx
		objs, err := db.ListSchedulingObjectives(reads)
		if err != nil {
			return err
		}
		if len(objs) != count {
			t.Fatalf("scheduled %d objectives, want %d", len(objs), count)
		}
		for _, o := range objs {
			if o.Mode == model.ModeManual {
				continue
			}
			if err := eng.Step(reads, o.ID); err != nil {
				return err
			}
			if err := DevStep(reads, o.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	t.Logf("%d objectives, %d queries, %d body lists, %v", count, reads.queries, reads.bodies, elapsed)
	if reads.queries == 0 || reads.queries > 30*21+2 || reads.bodies != 0 || reads.routes != 0 || reads.broadEvents != 0 || reads.noticeSweeps != 1 || elapsed >= 15*time.Second {
		t.Fatalf("idle sweep read %d queries, %d bodies, %d routes, %d broad histories, %d notice sweeps in %v", reads.queries, reads.bodies, reads.routes, reads.broadEvents, reads.noticeSweeps, elapsed)
	}

	// A writer between steps cancels the blocking design. The next step
	// must see it and advance the draft, even with no cited facts to diff.
	waiting := f.mustCard("c-2-10")
	waiting.Status = model.CardCanceled
	if err := db.UpdateCard(ctx, &waiting); err != nil {
		t.Fatal(err)
	}
	if err := eng.Step(ctx, waiting.Objective); err != nil {
		t.Fatal(err)
	}
	if got := readyCount(t, db, waiting.Objective, waiting.Node, model.KindDesign); got != 1 {
		t.Fatalf("ready designs after cancel = %d", got)
	}
	if runtime.GOOS != "windows" {
		if _, err := os.Stat(gitLog); !os.IsNotExist(err) {
			t.Fatal("unexpected git on idle sweep")
		}
		t.Setenv("PATH", path)
	}

	// Manual batch review runs from the merge phase. Ordinary manual
	// completion is explicitly stepped, never auto-started by design.
	repo, base := integrationRepo(t)
	f.pointRepo(repo)
	f.obj.Review = string(model.ReviewBatch)
	if err := db.UpdateObjective(ctx, &f.obj); err != nil {
		t.Fatal(err)
	}
	f.card(model.Card{ID: "manual-merged", Status: model.CardMerged})
	batchMergeEvent(t, f, "manual-merged", base, gitSHA(t, repo, "integration"))
	if err := MaybeReviewBatch(ctx, db, f.obj.ID); err != nil {
		t.Fatal(err)
	}
	if got := readyCount(t, db, f.obj.ID, "", model.KindReview); got != 1 {
		t.Fatalf("manual batch reviews = %d", got)
	}
	manual, err := db.GetObjective(ctx, "obj-10")
	if err != nil {
		t.Fatal(err)
	}
	f.setNodeStatus("node-"+manual.ID, model.NodeFrozen)
	last := f.mustCard("c-10-10")
	last.Status = model.CardDone
	if err := db.UpdateCard(ctx, &last); err != nil {
		t.Fatal(err)
	}
	if err := DevStep(ctx, manual.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetObjective(ctx, manual.ID); err != nil || got.Status != model.ObjectiveDoneCandidate {
		t.Fatalf("manual completion = %s, %v", got.Status, err)
	}
}
