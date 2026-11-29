// Package stallwake shares durable question authority between the loop and notifier.
package stallwake

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	Cap            = 10
	EventBatched   = "stall_wake_batched"
	EventDelivered = "stall_wake_delivered"
	EventObsolete  = "stall_wake_obsolete"
)

type Item struct {
	model.StallNotice
	At time.Time `json:"at"`
}

type Batch struct {
	ID           string   `json:"id"`
	Objective    string   `json:"objective"`
	Destinations []string `json:"destinations"`
	Items        []Item   `json:"items"`
}

type Index struct {
	Readable       bool
	Items          map[string]Item // question id
	Legacy         map[string]model.StallNotice
	LegacyConflict map[string]bool
	Corrupt        bool
	UnknownLineage bool // some history cannot be bounded to known question IDs
	Batches        []Batch
	Assigned       map[string]bool
	Settled        map[string]bool
	Held           map[string]bool
}

func Parse(events []model.Event) (Index, error) {
	out := Index{
		Items: map[string]Item{}, Assigned: map[string]bool{}, Settled: map[string]bool{},
		Legacy: map[string]model.StallNotice{}, LegacyConflict: map[string]bool{}, Held: map[string]bool{},
	}
	out.Readable = true
	var firstErr error
	manifestLineage := map[string]bool{}
	taint := func(id string) {
		out.Corrupt = true
		if firstErr == nil {
			firstErr = fmt.Errorf("invalid stall wake outbox record %s", id)
		}
	}
	rejectLegacy := func(id string) {
		if id != "" {
			delete(out.Legacy, id)
			out.LegacyConflict[id] = true
		}
	}
	for _, ev := range events {
		if ev.Entity != model.StallNoticeEntity {
			continue
		}
		if ev.TS.IsZero() {
			taint(ev.ID) // keep identities from a row with invalid timing
		}
		switch ev.Type {
		case model.EventStallNotice:
			var item model.StallNotice
			if json.Unmarshal(ev.Data, &item) != nil || !item.HasIdentity() || ev.TS.IsZero() {
				// A malformed route/timestamp need not obscure the question ID.
				// Recover only that field, not a partial delivery authority.
				var identity struct {
					Question string `json:"question"`
				}
				if json.Unmarshal(ev.Data, &identity) == nil && identity.Question != "" {
					rejectLegacy(identity.Question)
				} else {
					out.UnknownLineage = true
				}
				taint(ev.ID)
				continue
			}
			if _, exists := out.Items[item.Question]; exists {
				rejectLegacy(item.Question)
				taint(ev.ID)
				continue
			}
			if item.Legacy {
				if out.LegacyConflict[item.Question] || len(item.Destinations) != 0 {
					rejectLegacy(item.Question)
					taint(ev.ID)
					continue
				}
				if prior, exists := out.Legacy[item.Question]; exists && !sameStallNotice(item, prior) {
					rejectLegacy(item.Question)
					taint(ev.ID)
					continue
				}
				out.Legacy[item.Question] = item
				continue
			}
			// Remember even an incomplete nonlegacy claim. It must not
			// accidentally promote this question to the old current-route path.
			out.Items[item.Question] = Item{StallNotice: item, At: ev.TS}
			if _, exists := out.Legacy[item.Question]; exists || !validWakePins(item.Destinations) {
				rejectLegacy(item.Question)
				taint(ev.ID)
			}
		case model.EventStallWakeRouteHeld:
			var id string
			if json.Unmarshal(ev.Data, &id) != nil || (!validWakeID(id) && !isQuestionStallHold(id)) {
				out.UnknownLineage = true
				taint(ev.ID)
				continue
			}
			out.Held[id] = true
		case EventBatched:
			var batch Batch
			if json.Unmarshal(ev.Data, &batch) != nil || !validStallBatch(batch) {
				// A partial batch may still positively identify members.
				// It proves no route, but cannot become a legacy grant.
				var lineage struct {
					ID           string   `json:"id"`
					Objective    string   `json:"objective"`
					Destinations []string `json:"destinations"`
					Items        []struct {
						Question string `json:"question"`
					} `json:"items"`
				}
				lineageErr := json.Unmarshal(ev.Data, &lineage)
				manifest := Batch{ID: lineage.ID, Objective: lineage.Objective, Destinations: lineage.Destinations}
				complete := lineageErr == nil && len(lineage.Items) > 0
				for _, item := range lineage.Items {
					if item.Question != "" {
						out.Assigned[item.Question] = true
					} else {
						complete = false
					}
					manifest.Items = append(manifest.Items, Item{StallNotice: model.StallNotice{Question: item.Question}})
				}
				// An unchecked partial member list is positive evidence for
				// its known IDs, not evidence that no other IDs were affected.
				if !complete || !validWakeID(manifest.ID) || manifest.ID != BatchID(manifest) {
					out.UnknownLineage = true
				} else {
					manifestLineage[manifest.ID] = true
				}
				taint(ev.ID)
				continue
			}
			manifestLineage[batch.ID] = true
			out.Batches = append(out.Batches, batch)
			for _, item := range batch.Items {
				if out.Assigned[item.Question] {
					taint(ev.ID)
				}
				out.Assigned[item.Question] = true
			}
		case EventDelivered, EventObsolete:
			var id string
			if json.Unmarshal(ev.Data, &id) != nil || !validWakeID(id) {
				out.UnknownLineage = true
				taint(ev.ID)
				continue
			}
			out.Settled[id] = true
		default:
			out.UnknownLineage = true
			taint(ev.ID)
		}
	}
	for id := range out.Held {
		if validWakeID(id) && !manifestLineage[id] {
			out.UnknownLineage = true
			taint(id)
		}
	}
	for id := range out.Settled {
		if !manifestLineage[id] {
			out.UnknownLineage = true
			taint(id)
		}
	}
	for _, batch := range out.Batches {
		for _, item := range batch.Items {
			record, ok := out.Items[item.Question]
			if !ok || !sameStallNotice(item.StallNotice, record.StallNotice) || !item.At.Equal(record.At) {
				taint(batch.ID)
			}
		}
	}
	return out, firstErr
}

func sameStallNotice(a, b model.StallNotice) bool {
	return a.Question == b.Question && a.Node == b.Node && a.Objective == b.Objective &&
		a.Episode == b.Episode && a.Anchor == b.Anchor && a.AnchorKind == b.AnchorKind &&
		a.Spend == b.Spend && a.Legacy == b.Legacy && slices.Equal(a.Destinations, b.Destinations)
}

func validWakePins(pins []string) bool {
	if len(pins) == 0 || !slices.IsSorted(pins) {
		return false
	}
	for i, pin := range pins {
		if !validWakeFingerprint(pin) || (i > 0 && pins[i-1] == pin) {
			return false
		}
	}
	return true
}

func validWakeFingerprint(fp string) bool {
	if len(fp) != 2*sha256.Size || fp != strings.ToLower(fp) {
		return false
	}
	_, err := hex.DecodeString(fp)
	return err == nil
}

func isQuestionStallHold(key string) bool {
	id, ok := strings.CutPrefix(key, model.StallQuestionHoldKey(""))
	return ok && id != ""
}

func validWakeID(id string) bool {
	fp, ok := strings.CutPrefix(id, "stall-wake-")
	return ok && validWakeFingerprint(fp)
}

func validStallBatch(batch Batch) bool {
	if !validWakeID(batch.ID) || batch.Objective == "" || !validWakePins(batch.Destinations) ||
		len(batch.Items) == 0 || len(batch.Items) > Cap || batch.ID != BatchID(batch) {
		return false
	}
	for _, item := range batch.Items {
		if !item.HasIdentity() || item.At.IsZero() || item.Legacy || item.Objective != batch.Objective ||
			!slices.Equal(item.Destinations, batch.Destinations) {
			return false
		}
	}
	return true
}

func (o Index) Coalesced(q model.Question) bool {
	item, ok := o.Items[q.ID]
	episode := q.StallWakeEpisode()
	return ok && q.Objective == item.Objective && q.Scope == item.Node && q.HasStallBreakerShape() &&
		(episode == "" || episode == item.Episode)
}

// Class is the same routing classification at question creation and delivery.
type Class uint8

const (
	Hold           Class = iota // insufficient provenance to dispatch
	Immediate                   // ordinary workflow or genuine urgent breaker
	LegacyStall                 // a real pre-upgrade stall retains its existing delivery
	ProtectedStall              // may be batched only with matching pinned evidence
)

// Protects returns any positive durable question evidence that excludes
// ordinary routing. Valid legacy adoption is tracked separately because it
// grants only the original canonical legacy shape, not a rewritten row.
func (o Index) Protects(id string) bool {
	_, recorded := o.Items[id]
	return recorded || o.Held[model.StallQuestionHoldKey(id)] || o.Assigned[id] || o.LegacyConflict[id]
}

// NeedsIndependentAuthority is true when absence from the known ID sets
// is not evidence that a question is unrelated to the stall outbox.
func (o Index) NeedsIndependentAuthority() bool {
	return !o.Readable || o.UnknownLineage
}

func (o Index) Classify(q model.Question, independentlyBoundApproval bool) Class {
	if q.StallWakeEpisode() != "" || o.Protects(q.ID) {
		return ProtectedStall
	}
	if prior, found := o.Legacy[q.ID]; found {
		if !o.NeedsIndependentAuthority() && q.HasStallBreakerShape() && q.Objective == prior.Objective && q.Scope == prior.Node &&
			!q.HasUrgentBreakerProvenance() {
			return LegacyStall
		}
		return ProtectedStall
	}
	if q.HasUrgentBreakerProvenance() {
		if q.Kind == model.QuestionBreaker && q.ScopeKind == "node" && !q.HasStallBreakerShape() {
			return Immediate
		}
		return Hold
	}
	// Editable kind/text cannot grant a route with incomplete lineage.
	if o.NeedsIndependentAuthority() {
		if independentlyBoundApproval && q.Kind != model.QuestionBreaker {
			return Immediate
		}
		return Hold
	}
	if q.Kind != model.QuestionBreaker {
		return Immediate
	}
	if o.Corrupt {
		return Hold
	}
	if q.HasStallBreakerShape() {
		return LegacyStall
	}
	return Immediate
}

func BatchID(batch Batch) string {
	fields := []string{batch.Objective, strings.Join(batch.Destinations, ",")}
	for _, item := range batch.Items {
		fields = append(fields, item.Question)
	}
	raw, _ := json.Marshal(fields)
	return fmt.Sprintf("stall-wake-%x", sha256.Sum256(raw))
}
