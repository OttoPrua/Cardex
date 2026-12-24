package quota

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// estimatedConfidence is below the default confidence of a measured token total.
const estimatedConfidence = 0.5

// Ledger is the local quota estimator. It keeps windows and blocks in memory.
type Ledger struct {
	mu  sync.Mutex
	now func() time.Time
	ch  map[string]*chState
}

type chState struct {
	windows    []windowSpec
	events     []usageEvent
	blockUntil time.Time
	retryAfter time.Time
}

type usageEvent struct {
	At         time.Time
	Tokens     int64
	Requests   int64
	Confidence float64
}

// New returns an empty estimator. Configure channels before recording.
func New() *Ledger {
	return &Ledger{now: time.Now, ch: map[string]*chState{}}
}

// SetClock replaces the clock used to decide which window is open.
func (l *Ledger) SetClock(now func() time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now == nil {
		l.now = time.Now
		return
	}
	l.now = now
}

// Configure installs the channel's quota windows. Events and blocks are kept.
func (l *Ledger) Configure(ch model.Channel) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.state(ch.ID)
	specs := make([]windowSpec, 0, len(ch.QuotaWindows))
	for _, w := range ch.QuotaWindows {
		name := canonName(w.Name)
		if name == "" || (w.LimitTokens <= 0 && w.LimitRequests <= 0) {
			continue
		}
		var obs *time.Time
		if w.ObservedAt != nil && !w.ObservedAt.IsZero() {
			t := w.ObservedAt.UTC()
			obs = &t
		}
		var usedReqs *int64
		if w.UsedRequests != nil {
			v := *w.UsedRequests
			usedReqs = &v
		}
		specs = append(specs, windowSpec{
			Name:     name,
			Rule:     canonRule(w.ResetRule),
			Anchor:   w.ResetAt.UTC(),
			Limit:    w.LimitTokens,
			Requests: w.LimitRequests,
			Snapshot: windowSnapshot{
				ObservedAt:   obs,
				UsedTokens:   w.UsedTokens,
				UsedRequests: usedReqs,
				Confidence:   w.Confidence,
			},
		})
	}
	st.windows = specs
}

func (l *Ledger) state(id string) *chState {
	st := l.ch[id]
	if st == nil {
		st = &chState{}
		l.ch[id] = st
	}
	return st
}

// Remaining reports the tightest limited window, or unknown when none has a token or request limit.
func (l *Ledger) Remaining(ctx context.Context, channelID string) (Estimate, error) {
	if err := ctx.Err(); err != nil {
		return Estimate{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now().UTC()
	st := l.ch[channelID]
	if st == nil {
		return Estimate{Unknown: true}, nil
	}
	est := Estimate{Unknown: true}
	var (
		have         bool
		anyUncertain bool
		bestRemain   int64
		bestLimit    int64
		bestEnd      time.Time
		bestConf     float64
		bestUsed     int64
		bestTokLimit int64
		bestReqUsed  int64
		bestReqLimit int64
	)
	for _, w := range st.windows {
		start, end, ok := w.bounds(now)
		if !ok {
			continue
		}
		used, reqs, conf, uncertain := windowUsage(w, st.events, start, end, now)
		if uncertain {
			anyUncertain = true
		}
		remain, limit, limited := tighterRemain(used, w.Limit, reqs, w.Requests)
		if !limited {
			continue
		}
		if !have || tighter(remain, limit, bestRemain, bestLimit) || (sameRatio(remain, limit, bestRemain, bestLimit) && end.Before(bestEnd)) {
			have = true
			bestRemain = remain
			bestLimit = limit
			bestEnd = end
			bestConf = conf
			bestUsed = used
			bestTokLimit = w.Limit
			bestReqUsed = reqs
			bestReqLimit = w.Requests
		}
	}
	if have {
		est.Unknown = false
		est.Uncertain = anyUncertain
		est.Ratio = float64(bestRemain) / float64(bestLimit)
		est.Reset = bestEnd
		est.Confidence = bestConf
		est.UsedTokens = bestUsed
		est.LimitTokens = bestTokLimit
		est.UsedRequests = bestReqUsed
		est.LimitRequests = bestReqLimit
	} else if anyUncertain {
		est.Uncertain = true
	}
	if !st.blockUntil.IsZero() && now.Before(st.blockUntil) {
		est.Blocked = true
		est.Reset = st.blockUntil
	} else if !st.retryAfter.IsZero() && now.Before(st.retryAfter) {
		est.Blocked = true
		est.RetryAfter = st.retryAfter
		if !have {
			est.Reset = time.Time{}
		}
	}
	return est, nil
}

// Record adds usage that falls inside each window covering ended.
// Unknown usage is a zero token total with an empty source: the amount grows with the attempt duration and confidence is lower.
func (l *Ledger) Record(ctx context.Context, channelID string, usage model.Usage, started, ended time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if channelID == "" {
		return fmt.Errorf("channel required")
	}
	known := usage.Tokens > 0 || strings.TrimSpace(usage.Source) != ""
	var tokens int64
	var conf float64
	if known {
		tokens = usage.Tokens
		if usage.Confidence > 0 {
			conf = usage.Confidence
		} else {
			conf = 1
		}
	} else {
		var sec int64 = 1
		if !started.IsZero() && !ended.IsZero() && ended.After(started) {
			sec = int64(ended.Sub(started) / time.Second)
			if sec < 1 {
				sec = 1
			}
		}
		tokens = sec
		conf = estimatedConfidence
	}
	at := ended
	if at.IsZero() {
		at = started
	}
	l.mu.Lock()
	if at.IsZero() {
		at = l.now()
	}
	st := l.state(channelID)
	st.events = append(st.events, usageEvent{At: at.UTC(), Tokens: tokens, Requests: 1, Confidence: conf})
	l.mu.Unlock()
	return nil
}

// ObserveRetryAfter records a local re-check time for a quota block whose
// real reset time is unknown (D-11). It never modifies window anchors or Reset.
func (l *Ledger) ObserveRetryAfter(ctx context.Context, channelID string, retryAfter time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if channelID == "" || retryAfter.IsZero() {
		return fmt.Errorf("observe retry_after requires a channel and time")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.state(channelID)
	ra := retryAfter.UTC()
	if ra.After(st.retryAfter) {
		st.retryAfter = ra
	}
	return nil
}

// ObserveLimit hard-blocks the channel until reset. One valid window moves to that reset even when its current end differs. Several windows move one only when its current end is that reset and no other window ends there.
func (l *Ledger) ObserveLimit(ctx context.Context, channelID string, reset time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if channelID == "" || reset.IsZero() {
		return fmt.Errorf("observe limit requires a channel and a reset time")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.state(channelID)
	reset = reset.UTC()
	st.blockUntil = reset
	now := l.now().UTC()
	valid := -1
	validN := 0
	matched := -1
	matchN := 0
	for i, w := range st.windows {
		_, end, ok := w.bounds(now)
		if !ok {
			continue
		}
		valid = i
		validN++
		if end.Equal(reset) {
			matched = i
			matchN++
		}
	}
	if validN == 1 {
		st.windows[valid].Anchor = reset
	} else if matchN == 1 {
		st.windows[matched].Anchor = reset
	}
	return nil
}

func tighter(remainA, limitA, remainB, limitB int64) bool {
	return remainA*limitB < remainB*limitA
}

func sameRatio(remainA, limitA, remainB, limitB int64) bool {
	return remainA*limitB == remainB*limitA
}

func windowUsage(w windowSpec, events []usageEvent, start, end, now time.Time) (int64, int64, float64, bool) {
	snap := w.Snapshot
	if snap.ObservedAt != nil && !snap.ObservedAt.IsZero() {
		obs := snap.ObservedAt.UTC()
		// Future observation is unreliable: ignore snapshot and lower confidence.
		if obs.After(now) {
			used, reqs, _, _ := sumEventsBounded(events, start, end, time.Time{}, now)
			return used, reqs, estimatedConfidence, false
		}
		// Negative snapshot observations are rejected as untrusted.
		if snap.UsedTokens < 0 || (snap.UsedRequests != nil && *snap.UsedRequests < 0) {
			used, reqs, _, _ := sumEventsBounded(events, start, end, time.Time{}, now)
			return used, reqs, estimatedConfidence, false
		}
		// Snapshot belongs to an earlier period or expired window.
		if obs.Before(start) || (!w.Anchor.IsZero() && !now.Before(w.Anchor) && obs.Before(w.Anchor)) {
			used, reqs, conf, saw := sumEventsBounded(events, start, end, time.Time{}, now)
			if !saw {
				conf = 1
			}
			return used, reqs, conf, false
		}
		// Decision #4: add only local attempts strictly after ObservedAt (and <= now).
		addTok, addReq, localConf, sawLocal := sumEventsBounded(events, start, end, obs, now)
		usedTok := snap.UsedTokens + addTok
		if addTok > 0 && usedTok < snap.UsedTokens {
			usedTok = 1<<62 - 1
		}
		var usedReq int64
		if snap.UsedRequests != nil {
			usedReq = *snap.UsedRequests + addReq
			if addReq > 0 && usedReq < *snap.UsedRequests {
				usedReq = 1<<62 - 1
			}
		} else {
			_, usedReq, _, _ = sumEventsBounded(events, start, end, time.Time{}, now)
		}
		conf := snap.Confidence
		if conf <= 0 {
			conf = 1
		}
		if sawLocal && localConf < conf {
			conf = localConf
		}
		return usedTok, usedReq, conf, false
	}

	// Legacy window without ObservedAt.
	localTok, localReq, localConf, sawLocal := sumEventsBounded(events, start, end, time.Time{}, time.Time{})
	if !sawLocal {
		localConf = 1
	}
	// Period ended at ResetAt: snapshot belonged to the previous window.
	if !w.Anchor.IsZero() && !now.Before(w.Anchor) {
		return localTok, localReq, localConf, false
	}
	if snap.UsedTokens < 0 || (snap.UsedRequests != nil && *snap.UsedRequests < 0) {
		return localTok, localReq, estimatedConfidence, false
	}
	hasSnapTok := snap.UsedTokens > 0
	hasSnapReq := snap.UsedRequests != nil
	if !hasSnapTok && !hasSnapReq {
		return localTok, localReq, localConf, false
	}
	// D-10: overlap with local attempts is unknown -> max(snap, local), confidence 0.5, uncertain=true.
	usedTok := localTok
	if snap.UsedTokens > usedTok {
		usedTok = snap.UsedTokens
	}
	usedReq := localReq
	if hasSnapReq && *snap.UsedRequests > usedReq {
		usedReq = *snap.UsedRequests
	}
	return usedTok, usedReq, estimatedConfidence, true
}

func sumEventsBounded(events []usageEvent, start, end, after, notAfter time.Time) (int64, int64, float64, bool) {
	var used int64
	var requests int64
	var conf float64
	saw := false
	for _, e := range events {
		if e.At.Before(start) || !e.At.Before(end) {
			continue
		}
		if !after.IsZero() && !e.At.After(after) {
			continue
		}
		if !notAfter.IsZero() && e.At.After(notAfter) {
			continue
		}
		used += e.Tokens
		requests += e.Requests
		if !saw || e.Confidence < conf {
			conf = e.Confidence
		}
		saw = true
	}
	return used, requests, conf, saw
}

// tighterRemain is the smaller remaining ratio of a token cap and a request cap.
// A non-positive cap is ignored. One recorded attempt is one request.
func tighterRemain(tokenUsed, tokenLimit, reqUsed, reqLimit int64) (remain, limit int64, ok bool) {
	type pair struct{ remain, limit int64 }
	var opts []pair
	if tokenLimit > 0 {
		opts = append(opts, pair{tokenLimit - tokenUsed, tokenLimit})
	}
	if reqLimit > 0 {
		opts = append(opts, pair{reqLimit - reqUsed, reqLimit})
	}
	if len(opts) == 0 {
		return 0, 0, false
	}
	best := opts[0]
	for _, opt := range opts[1:] {
		if tighter(opt.remain, opt.limit, best.remain, best.limit) {
			best = opt
		}
	}
	return best.remain, best.limit, true
}

var _ Estimator = (*Ledger)(nil)
