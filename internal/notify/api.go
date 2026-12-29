// Package notify delivers questions to the origin session and the inbox. Design §9.
package notify

import (
	"context"
	"errors"

	"github.com/OttoPrua/Cardex/internal/model"
)

// ErrNotImplemented is returned by this package's Stub, used as a test double and fallback.
var ErrNotImplemented = errors.New("not implemented")

// ErrDeliveryPending means a one-shot delivery is waiting for its retry time.
var ErrDeliveryPending = errors.New("notification retry pending")

// ErrDeliveryCheck means the current question could not be verified.
var ErrDeliveryCheck = errors.New("notification eligibility check failed")

// ErrPinnedDestinationUnavailable leaves an unfinished destination pending
// until its original routes can be verified again.
var ErrPinnedDestinationUnavailable = errors.New("pinned notification destination unavailable")

// Message is one question delivery.
type Message struct {
	QuestionID     string // 问题标识，用于去重。
	Objective      string // 所属目标。
	Origin         string // kind:id，先于后备目的地投递。
	Text           string // 正文。
	Home           string // CARDEX_HOME，file 适配器写到这里的 inbox/。
	Fallback       string // 配置的后备目的地。
	SubscriptionID string // hermes 订阅 id。origin 不含它，由调用方传入。
	Kind           string // 问题种类。events 过滤只用它，origin 不受影响。
	OwnerOnly      bool   // 标记只由使用者决定的问题，不影响路由。
	Project        string // 所属项目，供 scope.projects 匹配。
	Dir            string // 目录，供 scope.dir_prefixes 匹配。
	Receivers      []Receiver
	SuppressCodex  bool // This question's Codex routes belong to the batch outbox.
	StopLongTail   bool // The objective is terminal; retain the regular delivery rounds.
	// Once retries unfinished hops but does not send reminders after success.
	Once bool
	// OnceDestinations pins original destination fingerprints. OnceAllowed
	// is the intersection of currently authorized routes for all batch items.
	// Neither field carries destination addresses or credentials.
	OnceDestinations []string
	OnceAllowed      []string
	hermesHeader     string
	// Runtime hooks for ordinary questions. Never persist a store or callback.
	ShouldDeliver func(context.Context) bool                `json:"-"`
	RecordEvent   func(context.Context, *model.Event) error `json:"-"`
}

// Keep the boolean hook usable by callers that only need a yes/no decision.
// The service also needs the query error, scoped to this check rather than
// shared by copies of a message or concurrent deliveries.
type deliveryCheckContext struct {
	context.Context
	err error
}

func DeliveryGuard(check func(context.Context) (bool, error)) func(context.Context) bool {
	return func(ctx context.Context) bool {
		ok, err := check(ctx)
		if c, checked := ctx.(*deliveryCheckContext); checked {
			c.err = err
		}
		return err == nil && ok
	}
}

func (msg Message) CheckDelivery(ctx context.Context) (bool, error) {
	if msg.ShouldDeliver == nil {
		return true, nil
	}
	c := &deliveryCheckContext{Context: ctx}
	ok := msg.ShouldDeliver(c)
	if c.err != nil {
		return false, errors.Join(ErrDeliveryCheck, c.err)
	}
	if err := ctx.Err(); err != nil {
		return false, errors.Join(ErrDeliveryCheck, err)
	}
	return ok, nil
}

// Deliverer sends a message once and reminds later if it is still unanswered.
type Deliverer interface {
	Deliver(ctx context.Context, msg Message) error
}

// Stub is the unimplemented deliverer.
type Stub struct{}

func (Stub) Deliver(context.Context, Message) error { return ErrNotImplemented }
