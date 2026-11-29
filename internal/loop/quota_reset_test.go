package loop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCursorQuotaConcurrentObservationAndNoticeAcrossRestart(t *testing.T) {
	f := newFx(t, model.ModeManual)
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, SourceGroup: "acct", Health: model.HealthOK}
	hold, _ := quota.ObserveCursorReset(ch, "grok-4.7-high", "Your usage limits will reset when your monthly cycle ends on 12/17/2026.")
	observe := func(db *store.Store, id string, h quota.ResetHold, at time.Time) error {
		return db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			_, err := recordCursorQuota(ctx, db, model.Attempt{ID: id, EndedAt: at}, h, at, Notice{Objective: f.obj.ID})
			return err
		})
	}
	const parallel = 8
	var wg sync.WaitGroup
	done := make(chan error, parallel)
	for i := range parallel {
		wg.Add(1)
		go func() {
			defer wg.Done()
			done <- observe(f.db, strconv.Itoa(i), hold, now)
		}()
	}
	wg.Wait()
	for range parallel {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	exact, _ := quota.ObserveCursorReset(ch, hold.Model, "quota exhausted; reset at 2026-12-17T23:00:00-08:00")
	if err := observe(reopened, "exact", exact, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := len(f.events("quota_reset_notice")); got != 1 {
		t.Fatalf("got %d notices across cards, expiry refinement and restart", got)
	}
	if got := len(f.events(quota.ResetHoldEvent)); got != parallel+1 {
		t.Fatalf("got %d quota observations", got)
	}
}

func TestCursorQuotaLegacyAliasSpansCardsWithoutHoldingChannel(t *testing.T) {
	f := newFx(t, model.ModeManual)
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	const affected, sibling = "grok-4.7-high", "grok-4.6-high"
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, SourceGroup: "synthetic", Health: model.HealthOK,
		Models: []string{affected, sibling}}
	if err := f.db.CreateChannel(f.ctx, &ch); err != nil {
		t.Fatal(err)
	}
	for i, output := range []string{"额度已用完\n", `{"type":"error","error":{"message":"insufficient quota"}}`} {
		raw := []byte(output)
		provider := runner.Cursor{}
		class, diagnostic := provider.Classify(1, raw), runner.CursorQuotaDiagnostic(raw)
		if class != model.ErrorQuotaHit || diagnostic != "quota exhausted" {
			t.Fatalf("legacy failure did not reach disposition as canonical evidence: class=%q diagnostic=%q", class, diagnostic)
		}
		card := f.card(model.Card{ID: "affected-card-" + strconv.Itoa(i), Channel: ch.ID, Model: affected})
		at := now.Add(time.Duration(i) * time.Minute)
		attempt := model.Attempt{ID: "old-quota-wording-" + strconv.Itoa(i), Card: card.ID,
			Route: model.Route{Channel: ch.ID, Model: affected}, EndedAt: at, Outcome: model.OutcomeQuotaHit,
			ErrorClass: class, ErrorExcerpt: diagnostic}
		if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		fixtureCursorLaunch(t, f, attempt, ch, at.Add(-time.Second))
		s, err := loadSnap(f.ctx, f.db, card.Objective)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			st := &step{ctx: ctx, db: f.db, home: f.home, snap: s, now: at}
			return st.apply(card, attempt)
		}); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := f.db.GetChannel(f.ctx, ch.ID)
	if err != nil || stored.Health != model.HealthOK || len(stored.QuotaWindows) != 0 {
		t.Fatalf("model exhaustion widened to channel health or budget: %+v, err=%v", stored, err)
	}
	later := now.AddDate(0, 1, 0)
	holds := quota.CursorResetHolds(f.events(quota.ResetHoldEvent), later)
	req := route.Request{
		Card:     model.Card{ID: "third-card", Kind: model.KindDev, Tier: model.TierT2, Channel: ch.ID, Model: affected},
		Channels: []model.Channel{stored}, Quota: quota.ScopedView{RemainingView: quota.New(), Holds: holds}, Now: later,
		Positioning: []model.Positioning{{Model: affected, Tiers: []model.Tier{model.TierT2}}, {Model: sibling, Tiers: []model.Tier{model.TierT2}}},
	}
	if rt, _, err := route.Select(f.ctx, req); !errors.Is(err, route.ErrQuotaResetHold) || rt.Channel != "" {
		t.Fatalf("a later card could select the exhausted model without verified reset: route=%+v err=%v", rt, err)
	}
	req.Card.Channel, req.Card.Model = "", ""
	if rt, _, err := route.Select(f.ctx, req); err != nil || rt.Channel != ch.ID || rt.Model != sibling {
		t.Fatalf("same-channel unaffected model not eligible: route=%+v err=%v", rt, err)
	}
	sends := 0
	local := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		sends++
		if !strings.Contains(n.Text, affected) || strings.Contains(n.Text, sibling) {
			t.Fatalf("notice does not describe only the affected model: %+v", n)
		}
		return nil
	}))
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(local, f.db, f.home, later); err != nil {
			t.Fatal(err)
		}
	}
	if sends != 1 || len(f.events(cursorQuotaNoticeEvent)) != 1 || len(f.events("notice_delivered")) != 1 {
		t.Fatalf("two cards should yield one durable claim and successful delivery: sends=%d", sends)
	}
}

type quotaFixtureNotifier func(context.Context, Notice) error

func (f quotaFixtureNotifier) Deliver(ctx context.Context, notice Notice) error {
	return f(ctx, notice)
}

func fixtureCursorLaunch(t *testing.T, f *fx, a model.Attempt, ch model.Channel, at time.Time) {
	t.Helper()
	e, ok := quota.CursorLaunchEvent(a, ch, at)
	if !ok {
		t.Fatal("unusable Cursor launch fixture")
	}
	if inserted, err := f.db.AppendEventOnce(f.ctx, e); err != nil || !inserted {
		t.Fatalf("fixture launch event inserted=%v err=%v", inserted, err)
	}
}

func TestCursorQuotaNoticeRetriesAfterFailureAndKeepsPublishedFile(t *testing.T) {
	f := newFx(t, model.ModeManual)
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	hold, _ := quota.ObserveCursorReset(ch, "grok-4.7-high", "Cursor Models pool exhausted")
	var n Notice
	if err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
		var err error
		n, err = recordCursorQuota(ctx, f.db, model.Attempt{ID: "affected", EndedAt: now}, hold, now,
			Notice{Objective: f.obj.ID, Origin: f.obj.Origin})
		return err
	}); err != nil || n.QuestionID == "" {
		t.Fatalf("pending notice: %+v %v", n, err)
	}
	failed := WithNotifier(f.ctx, quotaFixtureNotifier(func(context.Context, Notice) error {
		return errors.New("synthetic local delivery failure")
	}))
	if err := notifierFrom(failed, f.home).Deliver(failed, n); err == nil {
		t.Fatal("fixture delivery must fail")
	}
	if got := len(f.events("notice_delivered")); got != 0 {
		t.Fatalf("premature delivery receipt: %d", got)
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	dir := t.TempDir()
	adapter := FileNotifier{Dir: dir}
	// Simulate a process stopping after its atomic file publish but before
	// the receipt transaction completed.
	if err := adapter.Deliver(f.ctx, n); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, n.QuestionID+".json")
	firstFile, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	tryAgain := WithNotifier(f.ctx, quotaFixtureNotifier(func(ctx context.Context, notice Notice) error {
		calls++
		if notice != n {
			t.Fatalf("pending notice lost its durable identity or metadata: %+v vs %+v", notice, n)
		}
		return adapter.Deliver(ctx, notice)
	}))
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(tryAgain, reopened, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	finalFile, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !os.SameFile(firstFile, finalFile) || len(f.events("notice_delivered")) != 1 || len(f.events(cursorQuotaNoticeEvent)) != 1 {
		t.Fatalf("expected one publish and one successful receipt, retries=%d", calls)
	}
}

func TestCursorQuotaNoticeWrongExistingTargetStaysRetryable(t *testing.T) {
	for _, kind := range []string{"different-ID", "invalid-JSON", "directory", "symlink-to-matching-ID"} {
		t.Run(kind, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
			ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
			hold, _ := quota.ObserveCursorReset(ch, "grok-4.7-high", "Cursor Models pool exhausted")
			var n Notice
			if err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
				var err error
				n, err = recordCursorQuota(ctx, f.db, model.Attempt{ID: "quota", EndedAt: now}, hold, now,
					Notice{Objective: f.obj.ID, Origin: f.obj.Origin})
				return err
			}); err != nil || n.QuestionID == "" {
				t.Fatalf("pending notice: %+v %v", n, err)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, n.QuestionID+".json")
			write := func(path, body string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			noticeBody := func(id string) string {
				t.Helper()
				body, err := json.Marshal(map[string]string{
					"adapter": "file", "kind": cursorQuotaNotice, "question_id": id, "text": n.Text,
				})
				if err != nil {
					t.Fatal(err)
				}
				return string(body)
			}
			switch kind {
			case "different-ID":
				write(path, noticeBody(n.QuestionID+"-other"))
			case "invalid-JSON":
				write(path, "not a JSON notice")
			case "directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "symlink-to-matching-ID":
				const linked = "synthetic-target.json"
				write(filepath.Join(dir, linked), noticeBody(n.QuestionID))
				if err := os.Symlink(linked, path); err != nil {
					t.Skipf("local fixture symlink not available: %v", err)
				}
			}
			ctx := WithClock(WithNotifier(f.ctx, FileNotifier{Dir: dir}), now)
			if err := notifierFrom(ctx, f.home).Deliver(ctx, n); err == nil || len(f.events("notice_delivered")) != 0 {
				t.Fatalf("wrong existing target was acknowledged: err=%v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := FlushCursorQuotaNotices(ctx, f.db, f.home, now); err != nil {
				t.Fatal(err)
			}
			if got := len(f.events("notice_delivered")); got != 1 {
				t.Fatalf("valid retry did not produce one durable receipt: %d", got)
			}
		})
	}
}

func TestCursorQuotaStaleAtObservationAnnouncesButLateExpiredNoticeDoesNot(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	hold, _ := quota.ObserveCursorReset(ch, "grok-4.7-high", "quota exhausted; reset at 2026-12-17T12:00:00Z")
	target := Notice{Objective: f.obj.ID}
	now := hold.Reset.Add(time.Hour)
	record := func(id string, h quota.ResetHold, observed, harvested time.Time) (Notice, error) {
		var n Notice
		err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			n, err = recordCursorQuota(ctx, f.db, model.Attempt{ID: id, EndedAt: observed}, h, harvested, target)
			return err
		})
		return n, err
	}
	if n, err := record("late", hold, hold.Reset.Add(-time.Hour), now); err != nil || n.QuestionID != "" {
		t.Fatalf("late expired notice: %+v %v", n, err)
	}
	if n, err := record("stale-on-first-observation", hold, now, now); err != nil || n.QuestionID == "" ||
		!strings.Contains(n.Text, "reset unverified") {
		t.Fatalf("stale-at-observation must yield an active unknown notice once: %+v %v", n, err)
	}
	if n, err := record("stale-repeat", hold, now.Add(time.Minute), now.Add(time.Minute)); err != nil || n.QuestionID != "" {
		t.Fatalf("repeated unknown notice: %+v %v", n, err)
	}
	expiring, _ := quota.ObserveCursorReset(ch, "grok-4.6-high", "quota exhausted; reset at 2026-12-17T12:00:00Z")
	if n, err := record("pending-before-expiry", expiring, hold.Reset.Add(-time.Hour), hold.Reset.Add(-time.Hour)); err != nil || n.QuestionID == "" {
		t.Fatalf("active pending notice: %+v %v", n, err)
	}
	calls := 0
	ctx := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		calls++
		if !strings.Contains(n.Text, hold.Model) {
			t.Fatalf("expired pending notice delivered: %+v", n)
		}
		return nil
	}))
	if err := FlushCursorQuotaNotices(ctx, f.db, f.home, now); err != nil || calls != 0 {
		t.Fatalf("no delivery can rely on an observation ahead of the clock: calls=%d err=%v", calls, err)
	}
	if err := FlushCursorQuotaNotices(ctx, f.db, f.home, now.Add(time.Minute)); err != nil || calls != 1 {
		t.Fatalf("active flush after the latest observation: calls=%d err=%v", calls, err)
	}
}

func TestCursorQuotaRetryKeepsClaimButUsesCurrentEvidence(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	const name = "grok-4.7-high"
	date, _ := quota.ObserveCursorReset(ch, name, "Your usage limits will reset when your monthly cycle ends on 12/17/2026.")
	conflict, _ := quota.ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00Z; reset at 2026-12-17T13:00:00Z.")
	record := func(id string, h quota.ResetHold, at time.Time) (Notice, error) {
		var n Notice
		err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			n, err = recordCursorQuota(ctx, f.db, model.Attempt{ID: id, EndedAt: at}, h, at, Notice{
				Origin: f.obj.Origin, Objective: f.obj.ID,
			})
			return err
		})
		return n, err
	}
	original, err := record("first", date, now)
	if err != nil || original.QuestionID == "" || !strings.Contains(original.Text, date.Date) {
		t.Fatalf("fixture must hold a pending dated claim: %+v %v", original, err)
	}
	now = now.Add(time.Minute)
	if n, err := record("conflict", conflict, now); err != nil || n.QuestionID != "" {
		t.Fatalf("stronger uncertainty is the same pending claim: %+v %v", n, err)
	}
	var got []Notice
	ctx := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		got = append(got, n)
		return nil
	}))
	if err := FlushCursorQuotaNotices(ctx, f.db, f.home, now); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].QuestionID != original.QuestionID || got[0].Origin != original.Origin ||
		got[0].Objective != original.Objective || strings.Contains(got[0].Text, date.Date) || !strings.Contains(got[0].Text, "reset unverified") {
		t.Fatalf("retry used stale evidence or changed its durable claim: %+v", got)
	}
}

func TestCursorQuotaOutageRetriesOnlyCurrentEpisodeAfterRestart(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	const name = "grok-4.7-high"
	record := func(id, diagnostic string) Notice {
		t.Helper()
		h, ok := quota.ObserveCursorReset(ch, name, diagnostic)
		if !ok {
			t.Fatal("expected fixture quota evidence")
		}
		var n Notice
		err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			n, err = recordCursorQuota(ctx, f.db, model.Attempt{ID: id, EndedAt: now}, h, now, Notice{
				Origin: f.obj.Origin, Objective: f.obj.ID,
			})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	var deliveryAttempts []string
	outage := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		deliveryAttempts = append(deliveryAttempts, n.QuestionID)
		return errors.New("synthetic outage before local publication")
	}))
	older := record("old", "quota exhausted; reset at 2026-12-17T12:00:00Z")
	if err := notifierFrom(outage, f.home).Deliver(WithClock(outage, now), older); err == nil {
		t.Fatal("old claim delivery should fail during outage")
	}
	now = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC) // past the old proven expiry
	current := record("current", "Your usage limits will reset when your monthly cycle ends on 2027-01-17.")
	if err := notifierFrom(outage, f.home).Deliver(WithClock(outage, now), current); err == nil {
		t.Fatal("current claim delivery should fail during outage")
	}
	if older.QuestionID == current.QuestionID || len(deliveryAttempts) != 2 {
		t.Fatalf("fixture did not create two pending claims during delivery outage: %v", deliveryAttempts)
	}
	now = now.Add(time.Minute)
	if unexpected := record("uncertain", "quota exhausted; reset at 2027-01-17T12:00:00Z; reset at 2027-01-17T13:00:00."); unexpected.QuestionID != "" {
		t.Fatalf("uncertainty must not create a third claim: %+v", unexpected)
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var got []Notice
	recovery := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		got = append(got, n)
		return nil
	}))
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(recovery, reopened, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || got[0].QuestionID != current.QuestionID || !strings.Contains(got[0].Text, "reset unverified") {
		t.Fatalf("recovery delivered an old claim, duplicate, or stale text: %+v", got)
	}
	if total := len(f.events("notice_delivered")); total != 1 {
		t.Fatalf("outage recovery produced %d delivery receipts", total)
	}
}

func TestCursorQuotaNaturalExpiryGivesNextUnknownEpisodeDistinctIdentity(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	const name = "grok-4.7-high"
	unknown, _ := quota.ObserveCursorReset(ch, name, "quota exhausted")
	exact, _ := quota.ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00Z")
	record := func(db *store.Store, id string, h quota.ResetHold) Notice {
		t.Helper()
		var n Notice
		err := db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			n, err = recordCursorQuota(ctx, db, model.Attempt{ID: id, EndedAt: now}, h, now, Notice{
				Origin: f.obj.Origin, Objective: f.obj.ID,
			})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	var delivered []Notice
	out := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		delivered = append(delivered, n)
		return nil
	}))
	first := record(f.db, "unverified-one", unknown)
	if first.QuestionID == "" || !strings.Contains(first.Text, "reset unverified") {
		t.Fatalf("expected first pause without reset time: %+v", first)
	}
	now = now.Add(time.Minute)
	if refined := record(f.db, "exact-refinement", exact); refined.QuestionID != "" {
		t.Fatalf("same window refinement generated a new claim: %+v", refined)
	}
	if err := FlushCursorQuotaNotices(out, f.db, f.home, now); err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 1 || delivered[0].QuestionID != first.QuestionID ||
		!strings.Contains(delivered[0].Text, exact.Reset.Format(time.RFC3339Nano)) {
		t.Fatalf("refinement did not reuse the first claim with current evidence: %+v", delivered)
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	now = exact.Reset.Add(time.Second)
	second := record(reopened, "unverified-two", unknown)
	if second.QuestionID == "" || second.QuestionID == first.QuestionID || !strings.Contains(second.Text, "reset unverified") {
		t.Fatalf("post-expiry unknown claim collided with the old episode: %+v", second)
	}
	now = now.Add(time.Minute)
	if repeated := record(reopened, "repeat-two", unknown); repeated.QuestionID != "" {
		t.Fatalf("same new episode alerted again: %+v", repeated)
	}
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(out, reopened, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	if len(delivered) != 2 || delivered[1].QuestionID != second.QuestionID || len(f.events("notice_delivered")) != 2 {
		t.Fatalf("expected one delivery per naturally separated episode: %+v", delivered)
	}
}

func TestCursorQuotaSequentialEarlierResetCannotReopenOrAnnounceAgain(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	first, _ := quota.ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00Z")
	early, _ := quota.ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T10:00:00Z")
	next, _ := quota.ObserveCursorReset(ch, name, "quota exhausted; reset at 2027-01-17T12:00:00Z")
	record := func(id string, hold quota.ResetHold, at time.Time) Notice {
		t.Helper()
		var n Notice
		if err := f.db.WithWriteTx(f.ctx, func(tx context.Context) error {
			var err error
			n, err = recordCursorQuota(tx, f.db, model.Attempt{ID: id, EndedAt: at}, hold, at, Notice{Objective: f.obj.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	initial := record("first", first, now)
	if n := record("earlier", early, now.Add(time.Hour)); initial.QuestionID == "" || n.QuestionID != "" {
		t.Fatalf("conflicting earlier timestamp changed the notice episode: initial=%+v second=%+v", initial, n)
	}
	between := early.Reset.Add(time.Minute)
	if h, held := quota.CursorResetHolds(f.events(quota.ResetHoldEvent), between).For(ch, name, between); !held || !h.Unresolved || !h.Reset.IsZero() {
		t.Fatalf("a live episode reopened at the shortened timestamp: %+v held=%v", h, held)
	}
	if n := record("original-clock-confirmed", first, between); n.QuestionID != "" {
		t.Fatalf("confirming old boundary opened a second notice: %+v", n)
	}
	if h, held := quota.CursorResetHolds(f.events(quota.ResetHoldEvent), between).For(ch, name, between); !held || h.Unresolved || !h.Reset.Equal(first.Reset) {
		t.Fatalf("coherent original deadline was not restored: %+v held=%v", h, held)
	}
	if n := record("new-after-proven-expiry", next, first.Reset.Add(time.Minute)); n.QuestionID == "" || n.QuestionID == initial.QuestionID || len(f.events(cursorQuotaNoticeEvent)) != 2 {
		t.Fatalf("true later window did not open exactly one new episode: %+v", n)
	}
}

func TestCursorQuotaCalendarPauseKeepsEpisodeThroughIncompatibleExactAndBare(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	const name = "grok-4.7-high"
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	record := func(id, diagnostic string, at time.Time) Notice {
		t.Helper()
		h, ok := quota.ObserveCursorReset(ch, name, diagnostic)
		if !ok {
			t.Fatal("invalid synthetic diagnostic")
		}
		var n Notice
		if err := f.db.WithWriteTx(f.ctx, func(tx context.Context) error {
			var err error
			n, err = recordCursorQuota(tx, f.db, model.Attempt{ID: id, EndedAt: at}, h, at, Notice{Objective: f.obj.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := record("calendar", "quota exhausted; reset on 2026-12-17", now)
	if n := record("incompatible-shorter", "quota exhausted; reset at 2026-12-16T12:00:00Z", now.Add(time.Hour)); first.QuestionID == "" || n.QuestionID != "" {
		t.Fatalf("incompatible earlier clock changed the episode: original=%+v new=%+v", first, n)
	}
	afterShorter := now.Add(13 * time.Hour)
	if n := record("bare-another-card", "quota exhausted", afterShorter); n.QuestionID != "" {
		t.Fatalf("bare evidence opened a second notice or detached the earlier context: %+v", n)
	}
	if h, held := quota.CursorResetHolds(f.events(quota.ResetHoldEvent), afterShorter).For(ch, name, afterShorter); !held || !h.Unresolved || !h.Reset.IsZero() {
		t.Fatalf("incompatible earlier clock reopened after bare evidence: %+v held=%v", h, held)
	}
	if n := record("corroborated", "quota exhausted; reset at 2026-12-17T12:00:00Z", afterShorter.Add(time.Minute)); n.QuestionID != "" {
		t.Fatalf("same-day corroboration opened a second episode: %+v", n)
	}
	var notices []Notice
	ctx := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		notices = append(notices, n)
		return nil
	}))
	if err := FlushCursorQuotaNotices(ctx, f.db, f.home, afterShorter.Add(2*time.Minute)); err != nil ||
		len(notices) != 1 || notices[0].QuestionID != first.QuestionID || !strings.Contains(notices[0].Text, "2026-12-17T12:00:00Z") {
		t.Fatalf("corroboration did not retain and update original receipt: %+v err=%v", notices, err)
	}
}

func TestCursorQuotaOutboxRetiresOnlyProvenTerminalNotices(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	record := func(id, name, diagnostic string) Notice {
		t.Helper()
		h, ok := quota.ObserveCursorReset(ch, name, diagnostic)
		if !ok {
			t.Fatal("missing fixture quota evidence")
		}
		var n Notice
		err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			n, err = recordCursorQuota(ctx, f.db, model.Attempt{ID: id, EndedAt: now}, h, now, Notice{Objective: f.obj.ID})
			return err
		})
		if err != nil || n.QuestionID == "" {
			t.Fatalf("pending claim: %+v %v", n, err)
		}
		return n
	}
	expired := record("expires", "grok-4.7-high", "quota exhausted; reset at 2026-12-17T12:00:00Z")
	renewed := record("renews", "composer-2.5", "quota exhausted; reset on 2026-12-17")
	superseded := record("supersedes", "grok-4.6-high", "quota exhausted; reset at 2026-12-17T12:00:00Z")
	now = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC) // past the superseded proven expiry
	active := record("current", "grok-4.6-high", "quota exhausted; reset on 2027-01-17")

	now = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	events, err := f.db.ListEventsByType(f.ctx, quota.ResetHoldEvent, quota.ResetRenewalEvent)
	if err != nil {
		t.Fatal(err)
	}
	remaining := .2
	snapshot := quota.Subscription{Provider: "cursor", Source: "web", CapturedAt: now, State: "known",
		Windows: []quota.SubscriptionWindow{{Name: "composer-2.5", Remaining: &remaining, ResetAt: now.AddDate(0, 1, 0)}}}
	renewals := quota.CursorResetRenewals(ch, snapshot, events, now)
	if len(renewals) != 1 {
		t.Fatalf("expected one verified scoped renewal: %+v", renewals)
	}
	if err := f.db.AppendEvent(f.ctx, &renewals[0]); err != nil {
		t.Fatal(err)
	}

	allowDelivery := false
	calls := 0
	ctx := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		calls++
		if n.QuestionID != active.QuestionID {
			t.Fatalf("terminal or unrelated claim reached the adapter: %+v", n)
		}
		if !allowDelivery {
			return errors.New("synthetic adapter failure")
		}
		return nil
	}))
	if err := FlushCursorQuotaNotices(ctx, f.db, f.home, now); err == nil {
		t.Fatal("fixture current notice should fail its first delivery")
	}
	retired := f.events(cursorQuotaNoticeRetiredEvent)
	if len(retired) != 3 || len(f.events("notice_delivered")) != 0 || calls != 1 {
		t.Fatalf("first flush should retire 3 without delivering and leave active retryable: retired=%+v calls=%d", retired, calls)
	}
	want := map[string]string{expired.QuestionID: "expired", superseded.QuestionID: "superseded", renewed.QuestionID: "renewed"}
	for _, event := range retired {
		p, ok := want[strings.TrimPrefix(event.Entity, "notice:")]
		var body map[string]string
		if !ok || json.Unmarshal(event.Data, &body) != nil || body["reason"] != p {
			t.Fatalf("wrong terminal receipt: %+v", event)
		}
	}
	pending, err := f.db.ListEventsWithoutReceipt(f.ctx, cursorQuotaNoticeEvent, cursorQuotaReceiptPrefix)
	if err != nil || len(pending) != 1 || pending[0].ID != active.QuestionID {
		t.Fatalf("retired claims remained pending or retryable claim changed: %+v %v", pending, err)
	}
	allowDelivery = true
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(ctx, f.db, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 || len(f.events(cursorQuotaNoticeRetiredEvent)) != 3 || len(f.events("notice_delivered")) != 1 {
		t.Fatalf("terminal and delivered receipts not kept distinct: calls=%d", calls)
	}
}

func TestCursorQuotaCachedWaitReasonDoesNotPromiseTiming(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, Health: model.HealthOK}
	const name = "grok-4.7-high"
	heading := "quota exhausted; reset at 2026-12-17T12:00:00Z"
	h, ok := quota.ObserveCursorReset(ch, name, heading)
	if !ok || h.Reset.IsZero() {
		t.Fatal("fixture requires a timed observation")
	}
	if err := f.db.CreateChannel(f.ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := f.card(model.Card{ID: "wait", Channel: ch.ID, Model: name})
	now := h.Reset.Add(-time.Hour)
	s, err := loadSnap(f.ctx, f.db, card.Objective)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
		st := &step{ctx: ctx, db: f.db, home: f.home, snap: s, now: now}
		attempt := model.Attempt{ID: "timed-fixture", Route: model.Route{Channel: ch.ID, Model: name}, EndedAt: now}
		return st.holdKnownCursorQuota(card, attempt, Decision{}, h)
	}); err != nil {
		t.Fatal(err)
	}
	got := f.mustCard(card.ID)
	if got.WaitReason != h.WaitText() || strings.Contains(got.WaitReason, "2026") || got.Status != model.CardReady {
		t.Fatalf("cached state promised a reset time: %+v", got)
	}
}

func TestCursorQuotaLateHarvestThenWeakeningCreatesOneSeededNotice(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, Health: model.HealthOK}
	const name = "grok-4.7-high"
	known, _ := quota.ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00Z")
	unknown, _ := quota.ObserveCursorReset(ch, name, "quota exhausted")
	const firstID = "original-exhaustion"
	now := known.Reset.Add(time.Hour)
	record := func(db *store.Store, id string, h quota.ResetHold, observed time.Time) Notice {
		t.Helper()
		var notice Notice
		err := db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			notice, err = recordCursorQuota(ctx, db, model.Attempt{ID: id, EndedAt: observed}, h, now, Notice{Objective: f.obj.ID})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return notice
	}
	if n := record(f.db, firstID, known, known.Reset.Add(-2*time.Hour)); n.QuestionID != "" ||
		len(f.events(cursorQuotaNoticeEvent)) != 0 {
		t.Fatalf("expired-at-harvest proof was announced: %+v", n)
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	expected := known
	expected.EpisodeSeed = firstID
	n := record(reopened, "same-epoch-less-precise", unknown, known.Reset.Add(-time.Hour))
	if n.QuestionID != expected.NoticeID() || !strings.Contains(n.Text, "reset unverified") {
		t.Fatalf("later in-scope active evidence failed to claim the original seed once: %+v", n)
	}
	if n := record(reopened, "repeated-unknown", unknown, known.Reset.Add(-time.Minute)); n.QuestionID != "" {
		t.Fatalf("repeat re-created claim: %+v", n)
	}
	sends := 0
	out := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, notice Notice) error {
		sends++
		if notice.QuestionID != expected.NoticeID() {
			t.Fatalf("delivered a different claim: %+v", notice)
		}
		return nil
	}))
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(out, reopened, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	if sends != 1 || len(f.events(cursorQuotaNoticeEvent)) != 1 {
		t.Fatalf("expected one durable claim and one delivery, got %d sends", sends)
	}
}

func TestCursorQuotaExpiredUnsentCanRearmOnceButDeliveredNeverDoes(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, Health: model.HealthOK}
	const exact = "quota exhausted; reset at 2026-12-17T12:00:00Z"
	reset := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	now := reset.Add(-2 * time.Hour)
	record := func(db *store.Store, id, name, diagnostic string, observed time.Time) Notice {
		t.Helper()
		h, ok := quota.ObserveCursorReset(ch, name, diagnostic)
		if !ok {
			t.Fatal("fixture must report quota exhaustion")
		}
		var notice Notice
		err := db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			notice, err = recordCursorQuota(ctx, db, model.Attempt{ID: id, EndedAt: observed}, h, now, Notice{Objective: f.obj.ID})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return notice
	}
	const firstModel, secondModel = "grok-4.7-high", "grok-4.6-high"
	unsent := record(f.db, "expires-unsent", firstModel, exact, now)
	delivered := record(f.db, "original-delivered", secondModel, exact, now)
	if unsent.QuestionID == "" || delivered.QuestionID == "" {
		t.Fatal("fixture must create two pending exact claims")
	}
	var sent []string
	out := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		sent = append(sent, n.QuestionID)
		return nil
	}))
	if err := notifierFrom(out, f.home).Deliver(WithClock(out, now), delivered); err != nil {
		t.Fatal(err)
	}
	now = reset.Add(time.Hour)
	if err := FlushCursorQuotaNotices(out, f.db, f.home, now); err != nil || len(sent) != 1 || len(f.events(cursorQuotaNoticeRetiredEvent)) != 1 {
		t.Fatalf("expired unsent claim was not retired: sent=%v err=%v", sent, err)
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if n := record(reopened, "late-weakens-unsent", firstModel, "quota exhausted", reset.Add(-time.Hour)); n.QuestionID != unsent.QuestionID {
		t.Fatalf("same active episode did not rearm with original delivery ID: %+v", n)
	}
	if n := record(reopened, "late-weakens-delivered", secondModel, "quota exhausted", reset.Add(-time.Hour)); n.QuestionID != "" {
		t.Fatalf("already delivered claim rearmed: %+v", n)
	}
	if n := record(reopened, "late-weaker-repeat", firstModel, "quota exhausted", reset.Add(-time.Minute)); n.QuestionID != "" {
		t.Fatalf("claim rearmed more than once: %+v", n)
	}
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(out, reopened, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	if len(sent) != 2 || sent[0] != delivered.QuestionID || sent[1] != unsent.QuestionID ||
		len(f.events(cursorQuotaNoticeRearmEvent)) != 1 || len(f.events(cursorQuotaNoticeRetiredEvent)) != 1 ||
		len(f.events("notice_delivered")) != 2 {
		t.Fatalf("expected one delivery per claim and a single rearm: sent=%v", sent)
	}
}

func TestCursorQuotaUnsentRearmSurvivesRepeatedClockExpiry(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, Health: model.HealthOK}
	const name = "grok-4.7-high"
	const firstTimed = "quota exhausted; reset at 2026-12-17T12:00:00Z"
	const secondTimed = "quota exhausted; reset at 2026-12-17T16:00:00Z"
	firstReset := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	secondReset := firstReset.Add(4 * time.Hour)
	now := firstReset.Add(-2 * time.Hour)
	record := func(db *store.Store, id, diagnostic string, at time.Time) Notice {
		t.Helper()
		h, ok := quota.ObserveCursorReset(ch, name, diagnostic)
		if !ok {
			t.Fatal("fixture must report exhaustion")
		}
		var n Notice
		if err := db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			n, err = recordCursorQuota(ctx, db, model.Attempt{ID: id, EndedAt: at}, h, now, Notice{Objective: f.obj.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := record(f.db, "initial-timed", firstTimed, now)
	if n.QuestionID == "" {
		t.Fatal("fixture must start with one pending original claim")
	}
	sends := 0
	out := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, notice Notice) error {
		sends++
		if notice.QuestionID != n.QuestionID {
			t.Fatalf("reactivation changed the logical delivery key: %+v", notice)
		}
		return nil
	}))
	now = firstReset.Add(time.Hour)
	if err := FlushCursorQuotaNotices(out, f.db, f.home, now); err != nil || sends != 0 {
		t.Fatalf("first expiry was sent: err=%v sends=%d", err, sends)
	}
	if claim := record(f.db, "first-weakening", "quota exhausted", firstReset.Add(-time.Hour)); claim.QuestionID != n.QuestionID {
		t.Fatalf("first reactivation did not use original claim: %+v", claim)
	}
	if claim := record(f.db, "newer-exact", secondTimed, firstReset.Add(30*time.Minute)); claim.QuestionID != "" {
		t.Fatalf("a pending rearm should not be recreated: %+v", claim)
	}
	now = secondReset.Add(time.Hour)
	if err := FlushCursorQuotaNotices(out, f.db, f.home, now); err != nil || sends != 0 || len(f.events(cursorQuotaNoticeRetiredEvent)) != 1 {
		t.Fatalf("second expiry consumed the rearm or got sent: err=%v sends=%d", err, sends)
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if claim := record(reopened, "second-weakening", "quota exhausted", secondReset.Add(-time.Hour)); claim.QuestionID != "" {
		t.Fatalf("second reactivation must still reuse the pending retry slot: %+v", claim)
	}
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(out, reopened, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	if sends != 1 || len(f.events("notice_delivered")) != 1 || len(f.events(cursorQuotaNoticeRearmEvent)) != 1 {
		t.Fatalf("expected one actual eventual delivery and no new markers, sends=%d", sends)
	}
}

func TestCursorQuotaRollbackPersistsRearmOnlyForNewActiveEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rollBack time.Duration
	}{
		{"observed already", 30 * time.Minute},
		{"observation ahead of wall clock", 150 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, Health: model.HealthOK}
			const modelName = "grok-4.7-high"
			const exact = "quota exhausted; reset at 2026-12-17T12:00:00Z"
			reset := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			firstAt, retiredAt := reset.Add(-2*time.Hour), reset.Add(time.Hour)
			now := firstAt
			record := func(db *store.Store, id, diagnostic string, observed time.Time) Notice {
				t.Helper()
				h, ok := quota.ObserveCursorReset(ch, modelName, diagnostic)
				if !ok {
					t.Fatal("fixture must report quota exhaustion")
				}
				var n Notice
				if err := db.WithWriteTx(f.ctx, func(ctx context.Context) error {
					var err error
					n, err = recordCursorQuota(ctx, db, model.Attempt{ID: id, EndedAt: observed}, h, now, Notice{Objective: f.obj.ID})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return n
			}
			first := record(f.db, "first", exact, firstAt)
			if first.QuestionID == "" {
				t.Fatal("fixture must leave the original claim pending")
			}
			sends := 0
			out := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
				sends++
				if n.QuestionID != first.QuestionID {
					t.Fatalf("rearm changed logical delivery identity: %+v", n)
				}
				return nil
			}))
			now = retiredAt
			if err := FlushCursorQuotaNotices(out, f.db, f.home, now); err != nil || sends != 0 || len(f.events(cursorQuotaNoticeRetiredEvent)) != 1 {
				t.Fatalf("expected expired, unsent original receipt: %v sends=%d", err, sends)
			}
			now = retiredAt.Add(-tc.rollBack)
			if n := record(f.db, "same-exact", exact, firstAt.Add(15*time.Minute)); n.QuestionID != "" || len(f.events(cursorQuotaNoticeRearmEvent)) != 0 {
				t.Fatalf("clock rollback alone resurrected an unchanged expired claim: %+v", n)
			}
			weakAt := reset.Add(-time.Hour)
			if n := record(f.db, "new-active", "quota exhausted", weakAt); n.QuestionID != "" {
				t.Fatalf("logically deferred rearm should not deliver immediately: %+v", n)
			}
			markers := f.events(cursorQuotaNoticeRearmEvent)
			if len(markers) != 1 || !markers[0].TS.Equal(retiredAt) {
				t.Fatalf("eligible rearm missing or stamped before retirement: %+v", markers)
			}
			reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			now = retiredAt.Add(-time.Second)
			if n := record(reopened, "new-active", "quota exhausted", weakAt); n.QuestionID != "" {
				t.Fatalf("replayed observation should not deliver directly: %+v", n)
			}
			if err := FlushCursorQuotaNotices(out, reopened, f.home, now); err != nil || sends != 0 {
				t.Fatalf("clock caught up only partly, but receipt was sent: %v sends=%d", err, sends)
			}
			now = retiredAt
			for i := 0; i < 2; i++ {
				if err := FlushCursorQuotaNotices(out, reopened, f.home, now); err != nil {
					t.Fatal(err)
				}
			}
			if sends != 1 || len(f.events("notice_delivered")) != 1 || len(f.events(cursorQuotaNoticeRearmEvent)) != 1 {
				t.Fatalf("expected one eventual same-ID delivery, got %d sends", sends)
			}
		})
	}
}

func TestCursorQuotaOtherAttemptAtomicallyHoldsBothAffirmedPools(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, SourceGroup: "synthetic", Health: model.HealthOK,
		Models: []string{"gemini-manual-only", "grok-4.7-high", "grok-4.6-high"}}
	if err := f.db.CreateChannel(f.ctx, &ch); err != nil {
		t.Fatal(err)
	}
	const attempted = "gemini-manual-only"
	const raw = `{"type":"error","error":{"message":"Other Models pool exhausted; reset at 2026-12-17T12:00:00Z"}}
{"type":"error","error":{"message":"Cursor Models pool exhausted"}}`
	holds := quota.ObserveCursorResets(ch, attempted, runner.CursorQuotaDiagnostic([]byte(raw)))
	if len(holds) != 2 || holds[0].Pool != "other_models" || holds[1].Pool != "cursor_models" {
		t.Fatalf("both independently affirmed scopes not identified: %+v", holds)
	}
	card := f.card(model.Card{ID: "mixed-pools", Channel: ch.ID, Model: attempted})
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	attempt := model.Attempt{ID: "mixed-provider-errors", Route: model.Route{Channel: ch.ID, Model: attempted}, EndedAt: now}
	apply := func(failure error) error {
		s, err := loadSnap(f.ctx, f.db, card.Objective)
		if err != nil {
			return err
		}
		return f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			st := &step{ctx: ctx, db: f.db, home: f.home, snap: s, now: now}
			if err := st.holdKnownCursorQuota(card, attempt, Decision{}, holds...); err != nil {
				return err
			}
			return failure
		})
	}
	revert := errors.New("fixture rollback after both scopes")
	if err := apply(revert); !errors.Is(err, revert) || len(f.events(quota.ResetHoldEvent)) != 0 || len(f.events(cursorQuotaNoticeEvent)) != 0 {
		t.Fatalf("partial multi-scope publication after rollback: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := apply(nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.events(quota.ResetHoldEvent)) != 2 || len(f.events(cursorQuotaNoticeEvent)) != 2 {
		t.Fatalf("repeated attempt should persist both scopes exactly once")
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	events, err := reopened.ListEventsByType(f.ctx, quota.ResetHoldEvent, quota.ResetRenewalEvent)
	if err != nil {
		t.Fatal(err)
	}
	later := now.Add(72 * time.Hour)
	view := quota.CursorResetHolds(events, later)
	for _, name := range ch.Models[1:] {
		if h, held := view.For(ch, name, later); !held || !h.Reset.IsZero() {
			t.Fatalf("included sibling %s acquired another pool's time: %+v", name, h)
		}
	}
	before := quota.CursorResetHolds(events, now)
	if h, held := before.For(ch, attempted, now); !held || !h.Reset.Equal(time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("other pool lost its explicitly attributed time: %+v", h)
	}
	if h, held := view.For(ch, attempted, later); held {
		t.Fatalf("other pool failed to resume at its own exact reset: %+v", h)
	}
	got := f.mustCard(card.ID)
	if got.WaitReason != holds[0].WaitText() {
		t.Fatalf("the card reason must reflect the attempted scope: %+v", got)
	}
	gotIDs := map[string]bool{}
	out := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		if gotIDs[n.QuestionID] {
			t.Fatalf("same scope announced again: %+v", n)
		}
		gotIDs[n.QuestionID] = true
		return nil
	}))
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(out, reopened, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	if len(gotIDs) != 2 {
		t.Fatalf("expected one local fixture notice for each scope: %v", gotIDs)
	}
}

func TestCursorQuotaOtherOnlyReportQuarantinesCardWithoutHoldingItsModel(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, Health: model.HealthOK,
		Models: []string{"grok-4.7-high", "grok-4.6-high", "gemini-manual-only"}}
	if err := f.db.CreateChannel(f.ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := f.card(model.Card{ID: "other-only", Channel: ch.ID, Model: ch.Models[0]})
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	attempt := model.Attempt{ID: "scope-mismatch", Card: card.ID, EndedAt: now, Outcome: model.OutcomeQuotaHit,
		Route: model.Route{Channel: ch.ID, Model: card.Model}, ErrorExcerpt: "Other Models pool exhausted; reset at 2026-12-17T12:00:00Z"}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	fixtureCursorLaunch(t, f, attempt, ch, now.Add(-time.Second))
	s, err := loadSnap(f.ctx, f.db, card.Objective)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
		st := &step{ctx: ctx, db: f.db, home: f.home, snap: s, now: now}
		return st.apply(card, attempt)
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.mustCard(card.ID); got.Status != model.CardNeedsInput || got.WaitQuestionID == "" {
		t.Fatalf("card returned to automatic scheduling with the same failed route: %+v", got)
	}
	stored, err := f.db.GetChannel(f.ctx, ch.ID)
	if err != nil || stored.Health != model.HealthOK || len(stored.QuotaWindows) != 0 || stored.LastError != "" {
		t.Fatalf("mismatched scope changed unrelated channel health or budget: %+v err=%v", stored, err)
	}
	holds := quota.CursorResetHolds(f.events(quota.ResetHoldEvent), now)
	if _, held := holds.For(ch, card.Model, now); held {
		t.Fatal("named-only other scope fabricated the attempted-model hold")
	}
	if h, held := holds.For(ch, ch.Models[2], now); !held || h.Reset.IsZero() || len(f.events(cursorQuotaNoticeEvent)) != 1 {
		t.Fatalf("actually exhausted other pool did not retain scoped timing and one claim: %+v", h)
	}
}

func TestCursorQuotaDelayedHarvestNeverAttributesOldSourceToCurrentGroup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		launch bool
	}{{"proven old account", true}, {"reservation only", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			const name = "grok-4.7-high"
			old := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, SourceGroup: "old-account", Health: model.HealthOK, Models: []string{name}}
			current := old
			current.SourceGroup = "current-account"
			if err := f.db.CreateChannel(f.ctx, &old); err != nil {
				t.Fatal(err)
			}
			card := f.card(model.Card{ID: "old-card", Channel: old.ID, Model: name})
			now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
			a := model.Attempt{ID: "delayed", Card: card.ID, EndedAt: now, Outcome: model.OutcomeQuotaHit,
				Route: model.Route{Channel: old.ID, Model: name}, ErrorExcerpt: "quota exhausted; reset at 2026-12-17T12:00:00Z",
				RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{Runner: model.RunnerCursor, CursorQuotaAccount: quota.CursorAccountKey(old)}}}
			if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
				t.Fatal(err)
			}
			if tc.launch {
				fixtureCursorLaunch(t, f, a, old, now.Add(-time.Minute))
			}
			if err := f.db.UpdateChannel(f.ctx, &current); err != nil {
				t.Fatal(err)
			}
			s, err := loadSnap(f.ctx, f.db, card.Objective)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.WithWriteTx(f.ctx, func(tx context.Context) error {
				st := &step{ctx: tx, db: f.db, home: f.home, snap: s, now: now.Add(time.Minute)}
				return st.apply(card, a)
			}); err != nil {
				t.Fatal(err)
			}
			holds := quota.CursorResetHolds(f.events(quota.ResetHoldEvent), now)
			old.ID = "old-account-sibling"
			if h, held := holds.For(old, name, now); held != tc.launch {
				t.Fatalf("immutable launch authorization misapplied: held=%v evidence=%+v", held, h)
			}
			if h, held := holds.For(current, name, now); held {
				t.Fatalf("old-account failure blocked current account: %+v", h)
			}
			stored, err := f.db.GetChannel(f.ctx, current.ID)
			if err != nil || stored.Health != model.HealthOK || stored.LastError != "" || len(f.events("quota_block")) != 0 {
				t.Fatalf("old-account failure mutated channel health or legacy block: %+v err=%v", stored, err)
			}
			if got := f.mustCard(card.ID); got.Status != model.CardNeedsInput {
				t.Fatalf("without an alternative the affected card alone must wait: %+v", got)
			}
		})
	}
}

func TestCursorQuotaClassifierQueueSurvivesRestartAndBlocksBeforeDrain(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card := f.card(model.Card{ID: "side", Status: model.CardDone})
	const hit, sibling = "grok-4.7-high", "grok-4.6-high"
	ch := model.Channel{ID: "classifier", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{hit, sibling}}
	if err := f.db.CreateChannel(f.ctx, &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	code := 1
	for i, name := range []string{hit, sibling} {
		a := model.Attempt{ID: "side-" + strconv.Itoa(i), Index: i, Card: card.ID, PID: 7, StartedAt: now.Add(-time.Minute), EndedAt: now, Exit: &code,
			ErrorClass: model.ErrorQuotaHit, Route: model.Route{Channel: ch.ID, Model: name}}
		if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
			t.Fatal(err)
		}
		if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "attempt:" + a.ID, Type: model.EventClassifierAttempt, Data: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			fixtureCursorLaunch(t, f, a, ch, a.StartedAt)
		}
		e, ok := quota.CursorQuotaCompletionEvent(a, quota.CursorAccountKey(ch), "quota exhausted; reset at 2026-12-17T12:00:00Z")
		if !ok {
			t.Fatal("fixture requires bounded typed evidence")
		}
		if inserted, err := f.db.AppendEventOnce(f.ctx, e); err != nil || !inserted {
			t.Fatalf("pending item inserted=%v err=%v", inserted, err)
		}
	}
	path := filepath.Join(f.home, "cardex.db")
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	now = now.Add(time.Minute)
	checkView := func() {
		t.Helper()
		holds, err := quota.CursorDispatchHolds(f.ctx, reopened, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, held := holds.For(ch, hit, now); !held {
			t.Fatal("verified classifier quota was invisible to dispatch")
		}
		if _, held := holds.For(ch, sibling, now); held {
			t.Fatal("unadmitted or unrelated classifier evidence blocked a sibling")
		}
	}
	checkView() // same snapshot blocks even before recovery has converted the queue
	if len(f.events(quota.ResetHoldEvent)) != 0 {
		t.Fatal("fixture recovery was not actually skipped before process reopened")
	}
	for i := 0; i < 2; i++ {
		if err := RecoverCursorQuotaCompletions(f.ctx, reopened, f.home, now); err != nil {
			t.Fatal(err)
		}
		checkView()
	}
	if items, err := quota.CursorQuotaCompletionQueue(f.ctx, reopened); err != nil || len(items) != 0 ||
		len(f.events(quota.ResetHoldEvent)) != 1 || len(f.events(cursorQuotaNoticeEvent)) != 1 || len(f.events("cursor_quota_completion_processed")) != 2 {
		t.Fatalf("miscounted recovered observations, notices or receipts: queued=%d err=%v", len(items), err)
	}
}

func TestCursorQuotaOrdinaryCompletionAndHarvestReuseExactFactsAndNotice(t *testing.T) {
	for _, drainFirst := range []bool{true, false} {
		name := "ordinary_first"
		if drainFirst {
			name = "drain_first"
		}
		t.Run(name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			const modelName = "grok-4.7-high"
			ch := model.Channel{ID: "cursor-fixture", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{modelName}}
			if err := f.db.CreateChannel(f.ctx, &ch); err != nil {
				t.Fatal(err)
			}
			card := f.card(model.Card{ID: "ordinary", Channel: ch.ID, Model: modelName})
			now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
			code := 1
			a := model.Attempt{ID: "ordinary-finished", Card: card.ID, PID: 7, StartedAt: now.Add(-time.Minute), EndedAt: now, Exit: &code,
				ErrorClass: model.ErrorQuotaHit, Route: model.Route{Channel: ch.ID, Model: modelName}}
			if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
				t.Fatal(err)
			}
			fixtureCursorLaunch(t, f, a, ch, a.StartedAt)
			e, ok := quota.CursorQuotaCompletionEvent(a, quota.CursorAccountKey(ch), "Cursor Models pool exhausted; reset at 2026-12-17T12:00:00Z")
			if !ok {
				t.Fatal("fixture needs normalized host completion")
			}
			if inserted, err := f.db.AppendEventOnce(f.ctx, e); err != nil || !inserted {
				t.Fatalf("host completion queued=%v err=%v", inserted, err)
			}
			now = now.Add(time.Minute)
			if view, err := quota.CursorDispatchHolds(f.ctx, f.db, now); err != nil {
				t.Fatal(err)
			} else if _, held := view.For(ch, "grok-4.6-high", now); !held || len(f.events(quota.ResetHoldEvent)) != 0 {
				t.Fatal("ordinary pool exhaustion was invisible before harvest/drain")
			}
			drain := func() {
				t.Helper()
				if err := RecoverCursorQuotaCompletions(f.ctx, f.db, f.home, now); err != nil {
					t.Fatal(err)
				}
			}
			if drainFirst {
				drain()
			}
			s, err := loadSnap(f.ctx, f.db, card.Objective)
			if err != nil {
				t.Fatal(err)
			}
			// A lossy harvest excerpt must not manufacture an additional
			// model scope or erase the scoped completion already observed.
			a.Outcome, a.ErrorExcerpt = model.OutcomeQuotaHit, quota.CursorQuotaUnscopedFailureDiagnostic
			if err := f.db.WithWriteTx(f.ctx, func(tx context.Context) error {
				st := &step{ctx: tx, db: f.db, home: f.home, snap: s, now: now}
				return st.apply(card, a)
			}); err != nil {
				t.Fatal(err)
			}
			drain()
			if got := f.mustCard(card.ID); got.Status != model.CardReady || !strings.Contains(got.WaitReason, "cursor_models") {
				t.Fatalf("ordinary disposition lost host-attributed scope: %+v", got)
			}
			if len(f.events(quota.ResetHoldEvent)) != 1 || len(f.events(cursorQuotaNoticeEvent)) != 1 || len(f.events("cursor_quota_completion_processed")) != 1 {
				t.Fatal("ordinary harvest and recovery did not share one observation and notice")
			}
		})
	}
}

func TestCursorQuotaPendingCompletionRevalidatesUnsentExactNotice(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card := f.card(model.Card{ID: "ordinary"})
	const name = "grok-4.7-high"
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{name}}
	if err := f.db.CreateChannel(f.ctx, &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	first, _ := quota.ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T14:00:00Z")
	var n Notice
	if err := f.db.WithWriteTx(f.ctx, func(tx context.Context) error {
		var err error
		n, err = recordCursorQuota(tx, f.db, model.Attempt{ID: "previous", EndedAt: now}, first, now, Notice{Objective: f.obj.ID})
		return err
	}); err != nil || n.QuestionID == "" || !strings.Contains(n.Text, "14:00:00Z") {
		t.Fatalf("fixture needs unsent precise claim: %+v err=%v", n, err)
	}
	now = now.Add(time.Minute)
	code := 1
	a := model.Attempt{ID: "pending-conflict", Card: card.ID, PID: 7, StartedAt: now.Add(-time.Second), EndedAt: now, Exit: &code,
		ErrorClass: model.ErrorQuotaHit, Route: model.Route{Channel: ch.ID, Model: name}}
	if err := f.db.CreateAttempt(f.ctx, &a); err != nil {
		t.Fatal(err)
	}
	fixtureCursorLaunch(t, f, a, ch, a.StartedAt)
	e, ok := quota.CursorQuotaCompletionEvent(a, quota.CursorAccountKey(ch), "quota exhausted; reset at 2026-12-17T12:00:00Z")
	if !ok {
		t.Fatal("valid pending conflict not captured")
	}
	if inserted, err := f.db.AppendEventOnce(f.ctx, e); err != nil || !inserted {
		t.Fatalf("conflict pending=%v err=%v", inserted, err)
	}
	var delivered []Notice
	ctx := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, n Notice) error {
		delivered = append(delivered, n)
		return nil
	}))
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(ctx, f.db, f.home, now); err != nil {
			t.Fatal(err)
		}
	}
	if len(delivered) != 1 || delivered[0].QuestionID != n.QuestionID || !strings.Contains(delivered[0].Text, "reset unverified") ||
		strings.Contains(delivered[0].Text, "14:00:00Z") || strings.Contains(delivered[0].Text, "12:00:00Z") ||
		len(f.events(cursorQuotaNoticeEvent)) != 1 || len(f.events("cursor_quota_completion_processed")) != 1 {
		t.Fatalf("unsent notice published stale authority or duplicated: %+v", delivered)
	}
}

func TestCursorQuotaFinalNoticeWriterUsesAdvancingClock(t *testing.T) {
	for _, tc := range []struct {
		name          string
		crossBoundary bool
	}{{"still_active", false}, {"expires_before_adapter", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			ch := model.Channel{ID: "c", Runner: model.RunnerCursor}
			hold, ok := quota.ObserveCursorReset(ch, "grok-4.7-high", "quota exhausted; reset at 2026-12-17T12:00:00Z")
			if !ok || hold.Reset.IsZero() {
				t.Fatal("fixture needs an exact authoritative time")
			}
			observed := hold.Reset.Add(-time.Hour)
			if err := f.db.WithWriteTx(f.ctx, func(tx context.Context) error {
				_, err := recordCursorQuota(tx, f.db, model.Attempt{ID: "expires", EndedAt: observed}, hold, observed, Notice{Objective: f.obj.ID})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			sends, samples := 0, 0
			ctx := WithNotifier(f.ctx, quotaFixtureNotifier(func(context.Context, Notice) error { sends++; return nil }))
			clock := func() time.Time {
				samples++
				// Selection begins while active. Advance only at the final
				// in-writer guard immediately before the notifier, without sleeps.
				if tc.crossBoundary && samples >= 4 {
					return hold.Reset
				}
				return hold.Reset.Add(-time.Second)
			}
			if err := FlushCursorQuotaNoticesWithClock(ctx, f.db, f.home, clock); err != nil {
				t.Fatal(err)
			}
			retired := f.events(cursorQuotaNoticeRetiredEvent)
			if tc.crossBoundary {
				if sends != 0 || len(retired) != 1 || !retired[0].TS.Equal(hold.Reset) || len(f.events("notice_delivered")) != 0 {
					t.Fatalf("expired alert reached adapter or used stale flush time: sends=%d retired=%+v", sends, retired)
				}
			} else if sends != 1 || len(retired) != 0 || len(f.events("notice_delivered")) != 1 {
				t.Fatalf("active control not delivered exactly once: sends=%d retired=%+v", sends, retired)
			}
		})
	}
}

func TestCursorQuotaFutureFirstHarvestLeavesDeferredSingleNotice(t *testing.T) {
	f := newFx(t, model.ModeManual)
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor}
	h, _ := quota.ObserveCursorReset(ch, "grok-4.7-high", "quota exhausted")
	observed := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	now := observed.Add(-time.Hour)
	attempt := model.Attempt{ID: "clock-rollback-harvest", EndedAt: observed}
	record := func(db *store.Store, wall time.Time) Notice {
		t.Helper()
		var n Notice
		err := db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			var err error
			n, err = recordCursorQuota(ctx, db, attempt, h, wall, Notice{Objective: f.obj.ID})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := record(f.db, now); n.QuestionID != "" || len(f.events(cursorQuotaNoticeEvent)) != 1 {
		t.Fatalf("first harvest did not queue only a deferred claim: %+v", n)
	}
	reopened, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	sends := 0
	out := WithNotifier(f.ctx, quotaFixtureNotifier(func(_ context.Context, _ Notice) error { sends++; return nil }))
	if err := FlushCursorQuotaNotices(out, reopened, f.home, now); err != nil || sends != 0 {
		t.Fatalf("future observation was delivered before clock catch-up: err=%v sends=%d", err, sends)
	}
	if n := record(reopened, observed); n.QuestionID != "" {
		t.Fatalf("replay created another direct claim, not a durable retry: %+v", n)
	}
	for i := 0; i < 2; i++ {
		if err := FlushCursorQuotaNotices(out, reopened, f.home, observed); err != nil {
			t.Fatal(err)
		}
	}
	if sends != 1 || len(f.events(cursorQuotaNoticeEvent)) != 1 || len(f.events("notice_delivered")) != 1 {
		t.Fatalf("expected one eventual notice after catch-up, got %d sends", sends)
	}
}
