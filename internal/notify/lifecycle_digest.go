package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	lifecycleMergeWindow   = 30 * time.Minute
	lifecycleErrorInterval = 15 * time.Minute
	lifecycleDigestRetired = 3
)

type lifecycleDigestKey struct{ objective, group, pin string }

type lifecycleDigestItem struct {
	source store.LifecycleDigestSource
	msg    Message
	hop    Hop
}

type lifecycleDigestWork struct {
	batch store.LifecycleDigestBatch
	msg   Message
	hop   Hop
}

func flushLifecycleDigests(ctx context.Context, db *store.Store, objective string, clock func() time.Time) error {
	pending, err := db.HasPendingLifecycleDigest(ctx, objective)
	if err != nil || !pending {
		return err
	}
	var failures []error
	for ctx.Err() == nil {
		work, err := claimLifecycleDigest(ctx, db, objective, clock())
		if err != nil || work.batch.ID == 0 {
			return errors.Join(append(failures, err)...)
		}
		sendCtx, cancel := context.WithTimeout(ctx, lifecycleTimeout)
		err = deliverLifecycleHop(sendCtx, New(lifecycleExec, nil), work.msg, work.hop)
		cancel()
		finishCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), lifecycleTimeout)
		done, at := store.LifecycleDelivered, clock()
		if err != nil {
			done, at = 0, at.Add(time.Duration(min(work.batch.Attempts, 15))*time.Minute)
			failures = append(failures, fmt.Errorf("batch %d: %w", work.batch.ID, err))
		}
		updateErr := db.FinishLifecycleDigestBatch(finishCtx, work.batch, done, at)
		finish()
		if updateErr != nil {
			return errors.Join(append(failures, updateErr)...)
		}
	}
	return errors.Join(append(failures, ctx.Err())...)
}

func claimLifecycleDigest(ctx context.Context, db *store.Store, objective string, now time.Time) (work lifecycleDigestWork, err error) {
	err = db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		sources, err := db.LifecycleDigestSources(tx, objective)
		if err != nil {
			return err
		}
		// Recheck policy in the claim transaction, even if no wake remains.
		enabled := false
		for _, source := range sources {
			if source.Suppressed {
				if err := db.FinishLifecycleDigestSource(tx, source.ID); err != nil {
					return err
				}
			}
			enabled = enabled || source.Enabled
		}
		if !enabled {
			return nil
		}
		doc, _, err := readConfigDoc(db.Home())
		if err != nil {
			return err
		}
		rawReceivers, warning, err := receiversRaw(doc)
		if err != nil {
			return err
		}
		if warning != "" {
			return fmt.Errorf("cannot verify lifecycle digest routes: %s", warning)
		}
		receivers, warnings, err := decodeReceivers(rawReceivers)
		if err != nil {
			return err
		}
		if len(warnings) > 0 {
			return fmt.Errorf("cannot verify lifecycle digest routes: %v", warnings)
		}
		batches, err := db.LifecycleDigestBatches(tx, objective, now.Add(-lifecycleMergeWindow))
		if err != nil {
			return err
		}
		last := map[lifecycleDigestKey]time.Time{}
		lastMerge := map[string]time.Time{}
		type receiptKey struct {
			id  int64
			pin string
		}
		sent := map[receiptKey]bool{}
		for _, b := range batches {
			if b.Done != store.LifecycleDelivered {
				continue
			}
			key := lifecycleDigestKey{b.Objective, b.Group, b.Pin}
			if b.At.After(last[key]) {
				last[key] = b.At
			}
			if b.Group == "merged" && b.At.After(lastMerge[b.Objective]) {
				lastMerge[b.Objective] = b.At
			}
			for _, id := range b.Members {
				sent[receiptKey{id, b.Pin}] = true
			}
		}

		groups := map[lifecycleDigestKey][]lifecycleDigestItem{}
		firstMerge := map[string]time.Time{}
		var keys []lifecycleDigestKey
		fallback := lifecycleFallback(doc)
		for _, source := range sources {
			if !source.Enabled {
				continue
			}
			p := source.Payload
			merged := p.Digest.Group == "merged"
			group := p.Digest.Episode
			if merged {
				group = "merged"
				if first := firstMerge[source.Objective]; source.Mode && (first.IsZero() || p.Digest.At.Before(first)) {
					firstMerge[source.Objective] = p.Digest.At
				}
			}
			resolved := false
			if !merged && source.Mode {
				var delegated bool
				resolved, delegated, err = db.LifecycleDigestResolution(tx, source)
				if err != nil {
					return err
				}
				if delegated {
					continue
				}
			}
			origin := source.Origin
			cardOrigin, err := cardLifecycleOrigin(tx, db, p.CardID)
			if err != nil {
				return err
			}
			if cardOrigin != "" {
				origin = cardOrigin
			}
			msg := Message{Home: db.Home(), Objective: source.Objective, Origin: origin, Fallback: fallback, Receivers: receivers}
			fillLifecycleScope(tx, db, &msg)
			hops, _, problems := Resolve(msg)
			if len(problems) != 0 {
				fmt.Fprintf(os.Stderr, "lifecycle_digest: outbox=%d objective=%s: %v\n", source.ID, source.Objective, errors.Join(problems...))
			}
			if !source.Mode && p.Status == string(model.CardFailed) {
				raw, err := json.Marshal(p.Pulse)
				if err != nil {
					return err
				}
				claim := store.LifecycleDelivery{Objective: source.Objective, Payload: string(raw)}
				hops, err = pendingLifecycleHops(tx, db, fmt.Sprintf("lifecycle:%d", source.ID), claim, msg, cardOrigin, hops)
				if err != nil {
					return err
				}
			}
			pending := false
			seenPins := map[string]bool{}
			for _, hop := range hops {
				pin := oneShotHopKey(msg.Home, hop)
				if seenPins[pin] {
					continue
				}
				seenPins[pin] = true
				key := lifecycleDigestKey{source.Objective, group, pin}
				delivered := sent[receiptKey{source.ID, pin}]
				if (merged || !source.Mode) && delivered || resolved && (delivered || !last[key].IsZero()) {
					continue
				}
				if !source.Mode {
					key.group = fmt.Sprintf("single:%d", source.ID)
				}
				if _, ok := groups[key]; !ok {
					keys = append(keys, key)
				}
				pending = true
				groups[key] = append(groups[key], lifecycleDigestItem{source, msg, hop})
			}
			if !pending {
				if err := db.FinishLifecycleDigestSource(tx, source.ID); err != nil {
					return err
				}
			}
		}

		held := map[lifecycleDigestKey]bool{}
		inFlight := map[receiptKey]bool{}
		for _, batch := range batches {
			if batch.Done != 0 {
				continue
			}
			key := lifecycleDigestKey{batch.Objective, batch.Group, batch.Pin}
			if now.Before(batch.At) {
				held[key] = true
				for _, id := range batch.Members {
					inFlight[receiptKey{id, batch.Pin}] = true
				}
				continue
			}
			items := groups[key]
			var selected []lifecycleDigestItem
			for _, item := range items {
				if slices.Contains(batch.Members, item.source.ID) {
					selected = append(selected, item)
				}
			}
			if len(selected) != len(batch.Members) {
				if err := db.FinishLifecycleDigestBatch(tx, batch, lifecycleDigestRetired, now); err != nil {
					return err
				}
				continue
			}
			work, err = makeLifecycleDigestWork(batch, selected)
			if err != nil {
				return err
			}
			return db.ClaimLifecycleDigestBatch(tx, &work.batch, now.Add(3*lifecycleTimeout))
		}

		// Immediate events take priority over a digest that is also due this tick.
		slices.SortStableFunc(keys, func(a, b lifecycleDigestKey) int {
			if a.group == "merged" && b.group != "merged" {
				return 1
			}
			if a.group != "merged" && b.group == "merged" {
				return -1
			}
			return 0
		})
		for _, key := range keys {
			items := groups[key]
			if held[key] || slices.ContainsFunc(items, func(item lifecycleDigestItem) bool {
				return inFlight[receiptKey{item.source.ID, key.pin}]
			}) {
				continue
			}
			switch {
			case !items[0].source.Mode:
			case key.group == "merged":
				first := firstMerge[key.objective]
				if (first.After(lastMerge[key.objective]) && now.Before(first.Add(lifecycleMergeWindow))) ||
					(!last[key].IsZero() && now.Before(last[key].Add(lifecycleMergeWindow))) {
					continue
				}
			default:
				if !last[key].IsZero() && now.Before(last[key].Add(lifecycleErrorInterval)) {
					continue
				}
			}
			batch := store.LifecycleDigestBatch{Objective: key.objective, Group: key.group, Pin: key.pin}
			for _, item := range items {
				batch.Members = append(batch.Members, item.source.ID)
			}
			work, err = makeLifecycleDigestWork(batch, items)
			if err != nil {
				return err
			}
			return db.ClaimLifecycleDigestBatch(tx, &work.batch, now.Add(3*lifecycleTimeout))
		}
		return nil
	})
	if err == nil && work.batch.ID != 0 {
		work.msg.QuestionID = fmt.Sprintf("lifecycle-digest-%d", work.batch.ID)
	}
	return work, err
}

func makeLifecycleDigestWork(batch store.LifecycleDigestBatch, items []lifecycleDigestItem) (lifecycleDigestWork, error) {
	msg, hop := items[0].msg, items[0].hop
	events := make([]store.LifecyclePayload, 0, len(items))
	for _, item := range items {
		event := item.source.Payload
		event.Digest = nil
		if item.source.Mode && event.QuestionID != "" {
			event.QuestionID, event.NextCommand = "", ""
		}
		events = append(events, event)
	}
	var raw []byte
	var err error
	if !items[0].source.Mode {
		raw, err = json.Marshal(events[0])
		msg.hermesHeader = lifecycleHermesHeader(string(raw))
	} else {
		raw, err = json.Marshal(struct {
			Status string                   `json:"status"`
			Count  int                      `json:"count"`
			Events []store.LifecyclePayload `json:"events"`
		}{events[0].Status, len(events), events})
	}
	msg.Text = string(raw)
	return lifecycleDigestWork{batch, msg, hop}, err
}
