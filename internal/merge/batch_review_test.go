package merge

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestBatchDeferredSupersedesBoundReview(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	db, repo := openFixture(t)
	ctx := t.Context()
	obj := seedObjective(t, db, repo, seedProject(t, db, repo, "p", ""), "obj", "integration")
	c := commitCard(t, db, repo, obj, "integration", "dev", "file", "new content").Card
	appendVerdictEvent(t, db, c.ID, `{"verdict":"pass","reviewed_head":"main"}`)
	q := New(db)
	if _, bound, err := q.boundPassForMerge(ctx, repo, &c); err != nil || !bound {
		t.Fatalf("missing old pass: %v", err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + c.ID, Type: model.EventBatchReviewDeferred}); err != nil {
		t.Fatal(err)
	}
	if _, bound, err := q.boundPassForMerge(ctx, repo, &c); err != nil || bound {
		t.Fatalf("stale pass still bound: %v", err)
	}
}
