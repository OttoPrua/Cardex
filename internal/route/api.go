// Package route picks a channel and model before an attempt is launched. Design §7.1.
package route

import (
	"context"
	"errors"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

const (
	ReasonCompatibleRuntime = "compatible_runtime_disabled"
	ReasonHealth            = "health"        // 健康状态不是 ok。
	ReasonConcurrency       = "concurrency"   // 已达并发上限。
	ReasonRedline           = "redline"       // 剩余比例小于等于红线。
	ReasonBlocked           = "blocked"       // 在观测到的重置时间之前被封锁。
	ReasonCutoff            = "cutoff"        // 已用超过 98%。
	ReasonUnknownQuota      = "unknown_quota" // 余量未知且配置为 exclude。
	ReasonPriorFailure      = "prior_failure" // 此卡在本轮故障切换中已放弃该渠道。
	ReasonFamily            = "family"        // 复核卡优先换族：本档有别族可用时，同族候选被滤掉。
	ReasonAuthorModel       = "review_author_model"

	ReasonSubscriptionRedline = "subscription_redline"
	ReasonExhaustionPool      = "subscription_pool_exhausted"
	ReasonProtectedTier       = "tier_borrow_protected"
	ReasonCapability          = "capability"
	ReasonSpeedUnsupported    = "speed_unsupported"
	ReasonManualOnly          = "manual_only"
	ReasonBalanceReserve      = "balance_reserve"
	ReasonPoolConcurrency     = "pool_concurrency"
	ReasonInvalidRedline      = "invalid_redline"
)

// BillingMode classifies a channel's billing boundary for unknown-quota routing.
// No model or vendor names are hardcoded here.
type BillingMode string

const (
	BillingSubscription BillingMode = "subscription"
	BillingMeteredAPI   BillingMode = "metered_api"
	BillingUnknown      BillingMode = "unknown"
	BillingSynthetic    BillingMode = "synthetic"
)

// ClassifyChannelBilling determines a channel's billing mode using pure
// structural signals and explicit channel_billing config. Precedence:
//  1. RunnerFake -> synthetic (allow)
//  2. EngineProfile != "" or explicit "metered_api" -> metered_api (exclude)
//  3. Explicit "subscription" or valid subscription confirmation -> subscription (allow)
//  4. Otherwise -> unknown (exclude, fail-closed D-09)
func ClassifyChannelBilling(ch model.Channel, channelBilling map[string]string, hasSubscriptionConfirmation bool) BillingMode {
	if ch.Runner == model.RunnerFake {
		return BillingSynthetic
	}
	configured := ""
	if channelBilling != nil {
		configured = channelBilling[ch.ID]
	}
	if ch.EngineProfile != "" || configured == string(BillingMeteredAPI) {
		return BillingMeteredAPI
	}
	if configured == string(BillingSubscription) || hasSubscriptionConfirmation {
		return BillingSubscription
	}
	return BillingUnknown
}

// ErrPinnedUnavailable means the explicit channel is missing or not healthy.
// Select does not fall through to automatic selection.
var ErrPinnedUnavailable = errors.New("pinned channel unavailable")

// ErrCompatibleRuntimeHeld is not a reason to release a user's explicit pin.
var ErrCompatibleRuntimeHeld = errors.New(model.CompatibleRuntimeHold)

// ErrNoCandidate means no channel survived tier match and the automatic filters.
var ErrNoCandidate = errors.New("no route candidate")

// Quotas is the remaining-balance view Select consults. *quota.Ledger implements it.
type Quotas interface {
	Remaining(ctx context.Context, channelID string) (quota.Estimate, error)
}

// DispatchProfile describes automatic preferences. It never supplies a pin.
type DispatchProfile struct {
	Name      string
	Kinds     map[model.CardKind]model.Route
	ExpiresAt *time.Time
}

func (p *DispatchProfile) Status(now time.Time) string {
	if p == nil || p.Name == "" {
		return "unset"
	}
	if p.ExpiresAt != nil && !now.Before(*p.ExpiresAt) {
		return "expired"
	}
	return "active"
}

func (p *DispatchProfile) Record(kind model.CardKind, now time.Time) *model.ProfileRouteRecord {
	status := p.Status(now)
	if status == "unset" {
		return nil
	}
	record := &model.ProfileRouteRecord{Name: p.Name, Status: status, Preferred: p.Kinds[kind]}
	if status == "expired" {
		record.FallbackReason = status
	} else if record.Preferred.Channel == "" || record.Preferred.Model == "" {
		record.FallbackReason = "kind_not_configured"
	}
	return record
}

// Request is one routing decision.
type Request struct {
	HealthProbeEligible map[model.Route]bool // Exact channel/model pairs admitted for a real-task probe.

	Profile        *DispatchProfile
	Card           model.Card          // 待派发的卡，含 tier、requires 和显式渠道。
	Objective      model.Objective     // 所属目标，含显式渠道。卡上的指定优先于目标。
	AuthorFamily   string              // 作者模型族；空则用卡上的 AuthorFamily。
	AvoidChannels  map[string]bool     // 同一故障链内自动切换已放弃的渠道；人工 pin 不受影响。
	Channels       []model.Channel     // 可派发的渠道。
	Positioning    []model.Positioning // 当前定位表。
	InUse          map[string]int      // 渠道 id → 正在使用的并发数。
	Quota          Quotas              // 余量；nil 表示全部未知。
	Classified     model.Tier          // 入队分级结果。卡上已有 tier 时不用。
	UnknownQuota   string              // ""/"auto" 按通道区分，allow 放宽，exclude 全拦截。
	ChannelBilling map[string]string   // channel id -> "subscription" | "metered_api"。
	Now            time.Time           // 判断封锁和 Pace 的时刻；零值用 time.Now。
	AttemptIndex   int                 // 本卡已有 attempts 数，供均衡哈希分散重试。

	SubscriptionPolicy *SubscriptionPolicy
	CheckPinnedPool    bool // Internal pins enforce pool exclusions and, for Spike, subscription rules.
	ReviewRouting      ReviewRouting

	// RequestedSpeed is the card or profile speed to dispatch. Empty keeps standard routing.
	RequestedSpeed string
	// SpeedSource is card or profile. It is recorded on a successful selection.
	SpeedSource string
	// SpeedSupported reports whether a channel can dispatch the requested speed.
	// A nil predicate with a non-empty RequestedSpeed fails closed.
	SpeedSupported func(model.Channel, string) bool
}
