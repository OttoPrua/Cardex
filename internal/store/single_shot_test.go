package store

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSingleShotStorageFencesAndOneClaim(t *testing.T) {
	ctx := t.Context()
	s := openDB(t)
	p := model.Project{ID: "p"}
	if err := s.CreateProject(ctx, &p); err != nil {
		t.Fatal(err)
	}
	o := model.Objective{ID: "o", Project: p.ID, Title: "fixture", Mode: model.ModeManual, Status: model.ObjectiveActive, FreezeMode: model.FreezeFast}
	if err := s.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Models: []string{"spike-fixture-model"}, Health: model.HealthOK, Tier: model.TierT2}
	if err := s.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	c := model.Card{ID: "spike", Objective: o.ID, Title: "fixture", Kind: model.KindSpike, Status: model.CardReady, Channel: ch.ID, Model: ch.Models[0], Acceptance: []string{"true"}}
	if err := s.CreateSingleShotCard(ctx, &c, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	var legacyAcceptance string
	if err := s.db.QueryRowContext(ctx, `SELECT acceptance FROM cards WHERE id=?`, c.ID).Scan(&legacyAcceptance); err != nil || legacyAcceptance != "[]" {
		t.Fatalf("legacy reader can see protected verifier: %q %v", legacyAcceptance, err)
	}
	projected, err := s.GetCard(ctx, c.ID)
	if err != nil || len(projected.Acceptance) != 1 || projected.Acceptance[0] != "true" {
		t.Fatalf("protected verifier projection: %+v %v", projected, err)
	}
	canceled := c
	canceled.ID = "spike-canceled"
	if err := s.CreateSingleShotCard(ctx, &canceled, time.Minute); err != nil {
		t.Fatal(err)
	}
	canceled.Status = model.CardCanceled
	if err := s.UpdateCard(ctx, &canceled); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"ready", "paused", "running", "waiting", "failed"} {
		if _, err := s.db.ExecContext(ctx, `UPDATE cards SET status=? WHERE id=?`, target, canceled.ID); err == nil {
			t.Fatalf("legacy SQL changed canceled card to %s", target)
		}
	}
	route := model.Route{Channel: c.Channel, Model: c.Model}
	now := time.Now().UTC()
	a := model.Attempt{ID: "a-first", Card: c.ID, Route: route, StartedAt: now}
	if err := s.CreateAttempt(ctx, &a); err == nil {
		t.Fatal("attempt without reservation was created")
	}
	edit := c
	edit.Acceptance = []string{"false"}
	if err := s.UpdateCard(ctx, &edit); err == nil {
		t.Fatal("authorized acceptance is mutable")
	}
	if err := s.DeleteCard(ctx, c.ID); err == nil {
		t.Fatal("authorization deletion allowed")
	}
	var reserves atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := s.ReserveSingleShot(ctx, c, a.ID, now)
			if err != nil {
				t.Error(err)
			}
			if ok {
				reserves.Add(1)
			}
		}()
	}
	wg.Wait()
	if reserves.Load() != 1 {
		t.Fatalf("reserves=%d", reserves.Load())
	}
	if err := s.WithWriteTx(ctx, func(tx context.Context) error {
		if err := s.CreateAttempt(tx, &a); err != nil {
			return err
		}
		c.Status = model.CardRunning
		return s.UpdateCard(tx, &c)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAttempt(ctx, a.ID); err == nil {
		t.Fatal("spent attempt could have been deleted")
	}
	fresh, err := s.GetAttempt(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacy := fresh
	legacy.PID = 42
	if err := s.UpdateAttempt(ctx, &legacy); err == nil {
		t.Fatal("pre-upgrade PID claim bypassed the fence")
	}
	ok, err := s.IssueSingleShotLaunch(ctx, fresh, now)
	if err != nil || !ok {
		t.Fatalf("issue=%t err=%v", ok, err)
	}
	ok, err = s.IssueSingleShotLaunch(ctx, fresh, now)
	if err != nil || ok {
		t.Fatalf("duplicate issue=%t err=%v", ok, err)
	}
	b, err := Open(s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var owners atomic.Int32
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			copy := fresh
			worker := s
			if i%2 == 0 {
				worker = b
			}
			ok, err := worker.ClaimSingleShotHost(ctx, &copy, 90+i, now.Add(time.Second))
			if err != nil {
				t.Error(err)
			}
			if ok {
				owners.Add(1)
			}
		}()
	}
	wg.Wait()
	if owners.Load() != 1 {
		t.Fatalf("host claims=%d", owners.Load())
	}
	if err := s.StopSingleShot(ctx, c.ID, a.ID, "stale no-spawn report", now); err != nil {
		t.Fatal(err)
	}
	policy, err := s.SingleShot(ctx, c.ID)
	if err != nil || !policy.HostClaimed || policy.Stopped || policy.Duration != 15*time.Minute {
		t.Fatalf("single-shot ownership %+v %v", policy, err)
	}
	// Execute the SQL mutations an already-open legacy disposer would issue,
	// using the second connection and no v16 application-layer guards.
	completed, err := s.GetAttempt(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AdmitSingleShotSupervisor(ctx, completed, 200, now); err != nil || !ok {
		t.Fatalf("admit supervisor %t %v", ok, err)
	}
	for _, bad := range []struct {
		parent, worker int
		limit          time.Duration
	}{
		{completed.PID, 201, 15 * time.Minute}, {completed.PID + 1, 200, 15 * time.Minute}, {completed.PID, 200, time.Hour},
	} {
		if ok, err := b.ClaimSingleShotSupervisor(ctx, a.ID, bad.parent, bad.worker, bad.limit, now); err != nil || ok {
			t.Fatalf("invalid supervisor claimed: %t %v", ok, err)
		}
	}
	if ok, err := b.ClaimSingleShotSupervisor(ctx, a.ID, completed.PID, 200, 15*time.Minute, now); err != nil || !ok {
		t.Fatalf("claim supervisor %t %v", ok, err)
	}
	if ok, err := s.ClaimSingleShotSupervisor(ctx, a.ID, completed.PID, 200, 15*time.Minute, now); err != nil || ok {
		t.Fatalf("replayed supervisor %t %v", ok, err)
	}
	code := 23
	completed.EndedAt = now.Add(2 * time.Second)
	completed.ErrorClass = model.ErrorTransport
	if err := s.FinishSingleShotHost(ctx, &completed, model.SingleShotExit{
		Started: true, GroupGone: true, Elapsed: time.Second, Exit: &code, Stop: "runner_failure",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(ctx, `UPDATE attempts SET outcome='passed' WHERE id=?`, a.ID); err == nil {
		t.Fatal("legacy SQL upgraded failed attempt to passed")
	}
	if _, err := b.db.ExecContext(ctx, `UPDATE cards SET status='done' WHERE id=?`, c.ID); err == nil {
		t.Fatal("legacy SQL upgraded failed card to done")
	}
	if _, err := b.db.ExecContext(ctx, `UPDATE attempts SET exit_code=0,error_class='',ended_at='' WHERE id=?`, a.ID); err == nil {
		t.Fatal("legacy SQL overwrote immutable terminal receipt fields")
	}
	persisted, err := s.GetAttempt(ctx, a.ID)
	if err != nil || persisted.Outcome != "" || persisted.Exit == nil || *persisted.Exit != 23 || persisted.ErrorClass != model.ErrorTransport {
		t.Fatalf("legacy SQL changed terminal execution facts: %+v %v", persisted, err)
	}

	bad := model.Attempt{ID: "a-second", Card: c.ID, Route: route, Index: 1}
	if err := s.CreateAttempt(ctx, &bad); err == nil {
		t.Fatal("second attempt accepted")
	}
}
