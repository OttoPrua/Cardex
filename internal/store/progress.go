package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"strings"
	"sync/atomic"

	"github.com/OttoPrua/Cardex/internal/model"
)

// Empty scheduler transactions must not invalidate the progress cache.
type progressTx struct {
	execer
	wrote     *atomic.Bool
	committed *atomic.Uint64
}

func (t progressTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	r, err := t.execer.ExecContext(ctx, query, args...)
	if err == nil {
		if n, e := r.RowsAffected(); e != nil || n != 0 {
			t.noteWrite()
		}
	}
	return r, err
}

func (t progressTx) noteWrite() {
	if t.wrote != nil {
		t.wrote.Store(true)
	} else {
		t.committed.Add(1)
	}
}

func (t progressTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	// Store also uses INSERT/UPDATE/DELETE ... RETURNING.
	row := t.execer.QueryRowContext(ctx, query, args...)
	if strings.Contains(query, "RETURNING") && row.Err() == nil {
		t.noteWrite()
	}
	return row
}

// ProgressWatcher pins a read-only observer outside the writer pool, even
// when that pool is limited to a single connection. Never begin a tx here.
type ProgressWatcher struct {
	db    *sql.DB
	conn  *sql.Conn
	store *Store
}

func (s *Store) NewProgressWatcher(ctx context.Context) (*ProgressWatcher, error) {
	db, err := sql.Open("sqlite", sqliteURI(s.path)+"?mode=ro&_pragma=busy_timeout(100)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = closeSQLDB(db)
		return nil, err
	}
	return &ProgressWatcher{db, conn, s}, nil
}

func (w *ProgressWatcher) Close() error {
	err := w.conn.Close()
	if e := closeSQLDB(w.db); err == nil {
		err = e
	}
	return err
}

// ProgressMark is comparable only within the same watcher. Save it after
// publication succeeds, sampling before the snapshot so races stay dirty.
type ProgressMark struct{ version, gen uint64 }

func (w *ProgressWatcher) Mark(ctx context.Context) (ProgressMark, error) {
	m := ProgressMark{gen: w.store.WriteGen()}
	err := w.conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&m.version)
	return m, err
}

type ProgressObjective struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Project string `json:"project"`
	Status  string `json:"status"`
	Mode    string `json:"mode"`
	Events  string `json:"events"`
}

type ProgressCard struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Status  string `json:"status"`
	Updated string `json:"updated_at"`
}

type ProgressActive struct {
	ProgressCard
	Tier    string `json:"tier"`
	Channel string `json:"channel,omitempty"`
	Model   string `json:"model,omitempty"`
}

type ProgressBlocked struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Status   string `json:"status"`
	Wait     string `json:"wait_reason"`
	Question string `json:"question_id"`
	Class    string `json:"error_class"`
	Excerpt  string `json:"error_excerpt"`
}

type ProgressQuestion struct {
	ID        string   `json:"id"`
	Scope     string   `json:"scope"`
	OwnerOnly bool     `json:"owner_only"`
	Text      string   `json:"text"`
	Options   []string `json:"options"`
}

type ProgressSnapshot struct {
	Objective ProgressObjective  `json:"objective"`
	Counts    map[string]int     `json:"counts"`
	Questions []ProgressQuestion `json:"action_required"`
	Active    []ProgressActive   `json:"active_cards"`
	Blocked   []ProgressBlocked  `json:"blocked_cards"`
	Recent    []ProgressCard     `json:"recent_completed"`
}

func progressText(s string) string {
	n := 0
	for i := range s {
		if n == 240 {
			return s[:i]
		}
		n++
	}
	return s
}

// ProgressSnapshots reads one consistent view, releasing the WAL reader
// before any file I/O. Missing keys were deleted. Nil values retain a final
// snapshot without revisiting its cards or questions.
func (s *Store) ProgressSnapshots(ctx context.Context, previous map[string]string, ownerOnly func(model.Question) bool) (map[string]*ProgressSnapshot, error) {
	// Own rollback synchronously even when cancellation races shutdown.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return nil, err
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	each := func(query string, arg string, visit func(*sql.Rows) error) error {
		var args []any
		if arg != "" {
			args = append(args, arg)
		}
		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := visit(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	out := make(map[string]*ProgressSnapshot)
	var ids []string
	prior, err := json.Marshal(previous)
	if err != nil {
		return nil, err
	}
	err = each(`SELECT id,title,project_id,status,mode,events FROM objectives INDEXED BY objectives_scheduling_v20 WHERE status IN ('active','done_candidate')
 UNION ALL SELECT id,title,project_id,status,mode,events FROM objectives
 WHERE id IN (SELECT key FROM json_each(?)) AND status NOT IN ('active','done_candidate')`, string(prior), func(r *sql.Rows) error {
		var o ProgressObjective
		if err := r.Scan(&o.ID, &o.Title, &o.Project, &o.Status, &o.Mode, &o.Events); err != nil {
			return err
		}
		if o.Status == previous[o.ID] && (o.Status == "paused" || o.Status == "done" || o.Status == "canceled") {
			out[o.ID] = nil
			return nil
		}
		out[o.ID] = &ProgressSnapshot{o, map[string]int{}, []ProgressQuestion{}, []ProgressActive{}, []ProgressBlocked{}, []ProgressCard{}}
		ids = append(ids, o.ID)
		return nil
	})
	if err != nil || len(ids) == 0 {
		return out, err
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	const cards = ` FROM cards INDEXED BY cards_objective_status_v20 WHERE objective_id IN (SELECT value FROM json_each(?))`
	err = each("SELECT objective_id,status,count(*)"+cards+" GROUP BY objective_id,status", string(data), func(r *sql.Rows) error {
		var id, status string
		var n int
		if err := r.Scan(&id, &status, &n); err != nil {
			return err
		}
		out[id].Counts[status] = n
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = each(`SELECT objective_id,id,kind,status,changed_at FROM (
 SELECT objective_id,id,kind,status,changed_at,row_number() OVER (PARTITION BY objective_id ORDER BY changed_at DESC,id) AS pos`+cards+`
 AND status IN ('merged','done','canceled')) WHERE pos<=10 ORDER BY objective_id,pos`, string(data), func(r *sql.Rows) error {
		var id string
		var c ProgressCard
		if err := r.Scan(&id, &c.ID, &c.Kind, &c.Status, &c.Updated); err != nil {
			return err
		}
		out[id].Recent = append(out[id].Recent, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	active := map[string]*ProgressActive{}
	blocked := map[string]*ProgressBlocked{}
	var blockedIDs []string
	err = each(`SELECT objective_id,id,kind,status,changed_at,tier,wait_reason,wait_question_id`+cards+`
 AND status IN ('ready','running','harvesting','reviewing','merge_queued','waiting','needs_input','failed') ORDER BY objective_id,id`, string(data), func(r *sql.Rows) error {
		var id, wait, q string
		var c ProgressActive
		if err := r.Scan(&id, &c.ID, &c.Kind, &c.Status, &c.Updated, &c.Tier, &wait, &q); err != nil {
			return err
		}
		p := out[id]
		if c.Status == "needs_input" || c.Status == "failed" {
			p.Blocked = append(p.Blocked, ProgressBlocked{ID: c.ID, Kind: c.Kind, Status: c.Status, Wait: progressText(wait), Question: q})
			blockedIDs = append(blockedIDs, c.ID)
		} else {
			tier, err := model.TranslateLegacyTier(model.Tier(c.Tier))
			if err != nil {
				return err
			}
			c.Tier = string(tier)
			p.Active = append(p.Active, c)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		p := out[id]
		for i, c := range p.Active {
			active[c.ID] = &p.Active[i]
		}
		for i, c := range p.Blocked {
			blocked[c.ID] = &p.Blocked[i]
		}
	}
	if len(active) > 0 {
		err = each(`SELECT card_id,channel,model FROM attempts INDEXED BY attempts_open_v20
 WHERE outcome='' AND exited=0 AND ended_at='' ORDER BY attempt_index,id`, "", func(r *sql.Rows) error {
			var id, ch, m string
			if err := r.Scan(&id, &ch, &m); err != nil {
				return err
			}
			if c := active[id]; c != nil {
				c.Channel, c.Model = ch, m
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(blockedIDs) > 0 {
		b, err := json.Marshal(blockedIDs)
		if err != nil {
			return nil, err
		}
		err = each(`SELECT card_id,error_class,error_excerpt FROM attempts WHERE id IN (
 SELECT (SELECT id FROM attempts INDEXED BY attempts_card_index_id_v20 WHERE card_id=j.value ORDER BY attempt_index DESC,id LIMIT 1) FROM json_each(?) j)`, string(b), func(r *sql.Rows) error {
			var id, class, excerpt string
			if err := r.Scan(&id, &class, &excerpt); err != nil {
				return err
			}
			c := blocked[id]
			c.Class, c.Excerpt = class, progressText(excerpt)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	err = each(questionSelect+` INDEXED BY questions_unanswered_v20 WHERE answer='' AND objective_id IN (SELECT value FROM json_each(?)) ORDER BY id`, string(data), func(r *sql.Rows) error {
		q, err := scanQuestion(r)
		if err != nil {
			return err
		}
		p := out[q.Objective]
		p.Questions = append(p.Questions, ProgressQuestion{q.ID, q.Scope, ownerOnly(q), progressText(q.Text), q.Options})
		return nil
	})
	return out, err
}
