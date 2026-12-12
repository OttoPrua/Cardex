package host

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	progressEventWire  = "cardex_progress_event"
	progressTextLimit  = 2000
	progressRefLimit   = 32
	progressLineLimit  = 64 << 10
	progressGitTimeout = 2 * time.Second
)

// progressRecord is the attempt-event payload. Identity and candidate are
// filled by the host from the stored attempt and the worktree HEAD.
type progressRecord struct {
	CardID          string   `json:"card_id"`
	AttemptID       string   `json:"attempt_id"`
	Phase           string   `json:"phase"`
	Category        string   `json:"category"`
	Completed       string   `json:"completed"`
	Blocker         string   `json:"blocker"`
	EvidenceRefs    []string `json:"evidence_refs"`
	RequestedAction string   `json:"requested_action"`
	CanContinue     bool     `json:"can_continue"`
	Candidate       string   `json:"candidate"`
}

// progressEventsEnabled reports whether executor output is scanned for
// structured progress lines. A missing file, invalid JSON, or a false
// switch leaves the capture path unchanged.
func progressEventsEnabled(cfg fileConfig) bool {
	return cfg.loaded && !cfg.invalid && cfg.ProgressEvents
}

// executorOutput returns capture unchanged when the switch is off.
// The tap, when returned, persists events as output arrives.
func executorOutput(capture io.Writer, cfg fileConfig, ctx context.Context, db *store.Store, attempt model.Attempt) (io.Writer, *progressTap) {
	if !progressEventsEnabled(cfg) || capture == nil {
		return capture, nil
	}
	tap := newProgressTap(ctx, db, attempt, capture)
	return tap, tap
}

type progressTap struct {
	next    io.Writer
	ctx     context.Context
	db      *store.Store
	attempt model.Attempt
	mu      sync.Mutex
	buf     []byte
	skip    bool
}

func newProgressTap(ctx context.Context, db *store.Store, attempt model.Attempt, next io.Writer) *progressTap {
	if ctx == nil {
		ctx = context.Background()
	}
	return &progressTap{next: next, ctx: ctx, db: db, attempt: attempt}
}

func (t *progressTap) Write(p []byte) (int, error) {
	n, err := t.next.Write(p)
	if n > 0 {
		t.ingest(p[:n])
	}
	return n, err
}

func (t *progressTap) ingest(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	t.drain(false)
}

func (t *progressTap) flush() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.drain(true)
}

func (t *progressTap) drain(eof bool) {
	for {
		i := bytes.IndexByte(t.buf, '\n')
		if i < 0 {
			if eof {
				if !t.skip && len(t.buf) > 0 && len(t.buf) <= progressLineLimit {
					line := append([]byte(nil), t.buf...)
					t.buf = nil
					t.accept(line)
				}
				t.buf = nil
				t.skip = false
			} else if t.skip || len(t.buf) > progressLineLimit {
				t.skip = true
				t.buf = nil
			}
			return
		}
		line := append([]byte(nil), t.buf[:i]...)
		t.buf = append([]byte(nil), t.buf[i+1:]...)
		skipped := t.skip || len(line) > progressLineLimit
		t.skip = false
		if skipped {
			continue
		}
		t.accept(line)
	}
}

func (t *progressTap) accept(line []byte) {
	acceptProgressLine(t.ctx, t.db, t.attempt, line)
}

// progressReadBarrier, when set, runs after the duplicate read and before the
// event write. Tests overlap another connection's write in that window.
var progressReadBarrier func()

func acceptProgressLine(ctx context.Context, db *store.Store, attempt model.Attempt, line []byte) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithoutCancel(ctx)
	kind, rec, ok := parseProgressLine(line)
	if !ok {
		return false
	}
	fresh, current := progressAttemptCurrent(ctx, db, attempt)
	if !current {
		return false
	}
	rec.CardID = fresh.Card
	rec.AttemptID = fresh.ID
	rec.Candidate = observedCandidate(ctx, fresh)
	var stored bool
	// Reserve the writer before the duplicate read. A deferred transaction
	// cannot upgrade its snapshot after another WAL connection commits, and
	// busy_timeout does not recover it: the event and the notice roll back
	// together and this returns false.
	err := db.WithWriteTx(ctx, func(ctx context.Context) error {
		if progressDuplicate(ctx, db, fresh.ID, kind, rec) {
			return nil
		}
		if progressReadBarrier != nil {
			progressReadBarrier()
		}
		if err := insertEvent(ctx, db, fresh.ID, kind, rec); err != nil {
			return err
		}
		stored = true
		if kind != progressEventBlocked && kind != progressEventDecisionRequired {
			return nil
		}
		card, err := db.GetCard(ctx, fresh.Card)
		if err != nil {
			return err
		}
		noted := fresh
		if rec.Candidate != "" {
			noted.HeadCommit = rec.Candidate
		}
		dedupe, err := json.Marshal(normalizeProgress(rec))
		if err != nil {
			return err
		}
		return db.NoteProgressNotice(ctx, card, noted, store.ProgressNotice{
			Kind:            kind,
			Category:        rec.Category,
			Blocker:         rec.Blocker,
			RequestedAction: rec.RequestedAction,
			Candidate:       rec.Candidate,
			Dedupe:          string(dedupe),
		})
	})
	return err == nil && stored
}

func parseProgressLine(line []byte) (string, progressRecord, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' || len(line) > progressLineLimit {
		return "", progressRecord{}, false
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(line, &raw) != nil {
		return "", progressRecord{}, false
	}
	kindRaw, ok := raw[progressEventWire]
	if !ok {
		return "", progressRecord{}, false
	}
	var kind string
	if json.Unmarshal(kindRaw, &kind) != nil {
		return "", progressRecord{}, false
	}
	kind = strings.TrimSpace(kind)
	switch kind {
	case progressEventProgress, progressEventBlocked, progressEventDecisionRequired:
	default:
		return "", progressRecord{}, false
	}
	rec := progressRecord{EvidenceRefs: []string{}}
	if !progressString(raw, "phase", &rec.Phase) ||
		!progressString(raw, "category", &rec.Category) ||
		!progressString(raw, "completed", &rec.Completed) ||
		!progressString(raw, "blocker", &rec.Blocker) ||
		!progressString(raw, "requested_action", &rec.RequestedAction) {
		return "", progressRecord{}, false
	}
	if refs, ok := raw["evidence_refs"]; ok {
		if bytes.Equal(bytes.TrimSpace(refs), []byte("null")) {
			rec.EvidenceRefs = []string{}
		} else {
			var list []string
			if json.Unmarshal(refs, &list) != nil || len(list) > progressRefLimit {
				return "", progressRecord{}, false
			}
			cleaned := make([]string, 0, len(list))
			for _, ref := range list {
				ref = strings.TrimSpace(ref)
				if ref == "" {
					continue
				}
				if len(ref) > progressTextLimit {
					return "", progressRecord{}, false
				}
				cleaned = append(cleaned, ref)
			}
			rec.EvidenceRefs = cleaned
		}
	}
	cont, ok := raw["can_continue"]
	if !ok || json.Unmarshal(cont, &rec.CanContinue) != nil {
		return "", progressRecord{}, false
	}
	return kind, rec, true
}

func progressString(raw map[string]json.RawMessage, key string, dst *string) bool {
	val, ok := raw[key]
	if !ok || bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
		*dst = ""
		return true
	}
	if json.Unmarshal(val, dst) != nil {
		return false
	}
	*dst = strings.TrimSpace(*dst)
	return len(*dst) <= progressTextLimit
}

func progressAttemptCurrent(ctx context.Context, db *store.Store, attempt model.Attempt) (model.Attempt, bool) {
	if db == nil || attempt.ID == "" {
		return model.Attempt{}, false
	}
	fresh, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || fresh.Card == "" {
		return model.Attempt{}, false
	}
	rows, err := db.ListAttempts(ctx, fresh.Card)
	if err != nil {
		return model.Attempt{}, false
	}
	for _, other := range rows {
		if other.ID != fresh.ID && other.Index > fresh.Index {
			return model.Attempt{}, false
		}
	}
	return fresh, true
}

func observedCandidate(ctx context.Context, attempt model.Attempt) string {
	if head := gitWorktreeHead(ctx, attempt.Worktree); head != "" {
		return head
	}
	if head := verifiedCommit(attempt.HeadCommit); head != "" {
		return head
	}
	return verifiedCommit(attempt.BaseCommit)
}

func verifiedCommit(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if model.ValidFailureCommit(id) {
		return id
	}
	return ""
}

func gitWorktreeHead(ctx context.Context, worktree string) string {
	worktree = strings.TrimSpace(worktree)
	if worktree == "" {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, progressGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", "-C", worktree, "rev-parse", "HEAD")
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return verifiedCommit(string(out))
}

func progressDuplicate(ctx context.Context, db *store.Store, attemptID, kind string, rec progressRecord) bool {
	events, err := db.ListEvents(ctx, "attempt:"+attemptID)
	if err != nil {
		return true
	}
	want, err := json.Marshal(normalizeProgress(rec))
	if err != nil {
		return true
	}
	for _, ev := range events {
		if ev.Type != kind {
			continue
		}
		var got progressRecord
		if json.Unmarshal(ev.Data, &got) != nil {
			continue
		}
		raw, err := json.Marshal(normalizeProgress(got))
		if err == nil && bytes.Equal(raw, want) {
			return true
		}
	}
	return false
}

func normalizeProgress(rec progressRecord) progressRecord {
	if rec.EvidenceRefs == nil {
		rec.EvidenceRefs = []string{}
	}
	return rec
}
