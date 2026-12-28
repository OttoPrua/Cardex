package store

import (
	"context"
	"errors"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestProgressWatcher(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	db.db.SetMaxOpenConns(1)
	other := openAt(t, db.path)
	w, err := db.NewProgressWatcher(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	var busy int
	if err := w.conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if busy <= 0 || w.db.Stats().MaxOpenConnections != 1 {
		t.Errorf("watcher busy_timeout=%d, pool=%+v", busy, w.db.Stats())
	}
	mark := func() ProgressMark {
		m, err := w.Mark(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := mark()
	if err := other.CreateObjective(ctx, &model.Objective{ID: "o", Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe}); err != nil {
		t.Fatal(err)
	}
	if other.WriteGen() == 0 {
		t.Fatal("missing autocommit generation")
	}
	next := mark()
	if next.version == m.version || next.gen != m.gen || next != mark() {
		t.Fatal(m, next)
	}
	rollback := errors.New("rollback")
	write := func(tx context.Context) error {
		_, err := db.q(tx).ExecContext(tx, "UPDATE objectives SET title='new' WHERE id='o'")
		return err
	}
	if err := db.WithTx(ctx, func(tx context.Context) error {
		if err := write(tx); err != nil {
			return err
		}
		return rollback
	}); err != rollback {
		t.Fatal(err)
	}
	if err := db.WithWriteTx(ctx, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if mark() != next {
		t.Fatal("rollback or empty transaction invalidated snapshot")
	}
	if err := db.WithWriteTx(ctx, write); err != nil {
		t.Fatal(err)
	}
	if db.WriteGen() != next.gen+1 {
		t.Fatal("missing write generation")
	}
	var id string
	if err := db.q(ctx).QueryRowContext(ctx, "UPDATE objectives SET title='final' WHERE id='o' RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id != "o" || db.WriteGen() != next.gen+2 {
		t.Fatal("missing autocommit RETURNING generation")
	}
}
