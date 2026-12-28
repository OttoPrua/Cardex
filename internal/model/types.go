package model

import (
	"encoding/json"
	"time"
)

// Project is one repository Cardex drives.
type Project struct {
	HardRules      []string `json:"hard_rules,omitempty"`  // Project-level rules inherited by card prompts.
	ID             string   `json:"id"`                    // 项目标识。
	RepoPath       string   `json:"repo_path"`             // 主 checkout 路径。
	WorktreeRoot   string   `json:"worktree_root"`         // worktree 根目录，默认在项目根的 worktrees/cardex/。
	TestCmd        string   `json:"test_cmd"`              // 默认的全量测试命令。
	DesignDir      string   `json:"design_dir"`            // 设计文档目录，默认 docs/design/。
	ForbiddenPaths []string `json:"forbidden_paths"`       // 触碰前需要使用者确认的路径。
	Sandbox        string   `json:"sandbox"`               // 项目默认：空表示卡在 Cardex 沙箱内跑；"off" 表示卡默认在沙箱外跑。卡上的 on/off 优先。
	Review         string   `json:"review"`                // 项目默认复核模式：空或 auto、off、check、review。见 docs/review-policy.md。
	ScratchDir     string   `json:"scratch_dir,omitempty"` // 本项目派卡与验收的临时目录根。空则用 home 的 scratch_dir，再空则用进程临时目录。
	Events         string   `json:"events,omitempty"`      // 卡生命周期事件：空或 off 关闭，on 开启。目标未设置时沿用这里。默认关闭。
}

// Acceptance is an objective's commands and checklist. Both are optional.
type Acceptance struct {
	Commands  []string `json:"commands"`  // 验收命令。
	Checklist []string `json:"checklist"` // 验收检查清单。
}

// Budget is a soft reminder line and a hard stop, in tokens.
type Budget struct {
	SoftTokens int64 `json:"soft_tokens"` // 软预算，用到八成时提醒。
	HardTokens int64 `json:"hard_tokens"` // 硬预算，达到后暂停。
}

// Objective is a body of work inside a project.
type Objective struct {
	HardRules         []string        `json:"hard_rules,omitempty"` // Objective rules added to project rules in card prompts.
	ID                string          `json:"id"`                   // 目标标识。
	Project           string          `json:"project"`              // 所属项目。
	Title             string          `json:"title"`                // 目标标题。
	Acceptance        Acceptance      `json:"acceptance"`           // 验收命令和检查清单。
	Budget            Budget          `json:"budget"`               // 目标的软硬 token 预算。
	Priority          int             `json:"priority"`             // 调度优先级，数值越大越优先。
	Mode              ObjectiveMode   `json:"mode"`                 // auto 自动生成卡，manual 不自动生成。
	FreezeMode        FreezeMode      `json:"freeze_mode"`          // safe 或 fast。
	Origin            string          `json:"origin"`               // 创建者会话，形如 kind:id。
	Status            ObjectiveStatus `json:"status"`               // active、paused、done_candidate、done、canceled。
	IntegrationBranch string          `json:"integration_branch"`   // 集成分支，cardex/<objective>/main。
	Channel           string          `json:"channel"`              // 显式指定的渠道；空则自动路由，且不受红线过滤。
	Model             string          `json:"model"`                // 显式指定的模型；空则自动路由。
	Review            string          `json:"review"`               // 复核模式：空表示沿用项目；auto、off、check、review。
	Events            string          `json:"events,omitempty"`     // 卡生命周期事件：空沿用项目，on 开启，off 关闭。默认关闭。
}

// DesignNode is one node in an objective's design tree.
type DesignNode struct {
	ID               string           `json:"id"`        // 节点标识。
	Objective        string           `json:"objective"` // 所属目标。
	Parent           string           `json:"parent"`    // 父节点；方向层为空。
	Layer            Layer            `json:"layer"`     // direction、module 或 detail。
	Title            string           `json:"title,omitempty"`
	DesignHoldReason string           `json:"design_hold_reason,omitempty"`
	NextQIDSeq       int              `json:"next_qid_seq,omitempty"`
	DocPath          string           `json:"doc_path"`       // 集成分支上的节点文档路径。
	OpenQuestions    OpenQuestionList `json:"open_questions"` // 尚未关闭的问题。旧数据可以是字符串数组。
	Status           NodeStatus       `json:"status"`         // drafting、freezable、frozen、reopened。
}

// OpenQuestion is one design-node open question. Design §3 and §6.6.
// It is not a Question（待拍板）.
type OpenQuestion struct {
	ID         string             `json:"id"`          // 问题标识。
	Text       string             `json:"text"`        // 问题原文。旧字符串条目只填这一项。
	Type       OpenQuestionType   `json:"type"`        // fact、experiment、decision 或 owner。
	Status     OpenQuestionStatus `json:"status"`      // open、researching、answered、stale 或 unanswered。
	Asks       int                `json:"asks"`        // 复查次数。
	Answer     string             `json:"answer"`      // 结论。
	Evidence   string             `json:"evidence"`    // 证据：文件行号、命令输出或 URL。
	Confidence string             `json:"confidence"`  // 把握：高、中、低。
	Commit     string             `json:"commit"`      // 派发时集成分支 HEAD。
	CitedPaths []string           `json:"cited_paths"` // 证据里的路径。
}

// Legacy is the v1 status and source kept on an imported card.
type Legacy struct {
	Status     string `json:"status"`      // v1 原始状态。
	SourcePath string `json:"source_path"` // v1 来源路径。
	Reason     string `json:"reason"`      // v1 挂起或失败原因。
}

// Claim is a path and an optional symbol a card says it will change.
type Claim struct {
	ID     string `json:"id"`     // 声明标识。
	Card   string `json:"card"`   // 所属卡。
	Path   string `json:"path"`   // 路径；目录声明只表示在该目录下新建文件。
	Symbol string `json:"symbol"` // 可选符号：顶层函数、Type.Method 或类型；空表示整文件。
}

// Card is one unit of scheduled work.
type Card struct {
	ID            string     `json:"id"`              // 卡标识。
	Objective     string     `json:"objective"`       // 所属目标。
	Node          string     `json:"node"`            // 所属设计节点。
	Kind          CardKind   `json:"kind"`            // 卡的种类。
	Title         string     `json:"title"`           // 卡标题。
	Body          string     `json:"body"`            // 卡正文。
	Tier          Tier       `json:"tier"`            // T1、T2 或 T3；空则入队时分级。
	Requires      []string   `json:"requires"`        // 能力要求，例如 web、goal_mode。
	Claims        []Claim    `json:"claims"`          // 声明的路径和符号。
	Deps          []string   `json:"deps"`            // 依赖的卡标识。
	Acceptance    []string   `json:"acceptance"`      // 验收命令。
	Base          string     `json:"base"`            // 起点；新卡默认集成分支 HEAD，续做时是本卡分支。
	Status        CardStatus `json:"status"`          // 卡状态。
	WaitReason    string     `json:"wait_reason"`     // waiting 的原因，写明被哪张卡占了哪个符号。
	ReworkCount   int        `json:"rework_count"`    // 返工次数，唯一的返工计数。
	Legacy        Legacy     `json:"legacy"`          // 从 v1 导入的原始状态和来源路径。
	Channel       string     `json:"channel"`         // 显式指定的渠道，不过滤红线。
	Model         string     `json:"model"`           // 显式指定的模型。
	Speed         string     `json:"speed,omitempty"` // 显式速度；空表示标准。只存 fast。
	ManualChannel string     `json:"-"`               // card add --channel 记下的操作者渠道；空表示不是手动 pin。
	ManualModel   string     `json:"-"`               // card add --model 记下的操作者模型；空表示不是手动 pin。
	ReworkNote    string     `json:"rework_note"`     // 复核意见，附进下一次尝试的 prompt。
	AuthorFamily  string     `json:"author_family"`   // 作者模型族；复核卡优先换族，没有别族时同族也可以。
	Budget        Budget     `json:"budget"`          // 单卡预算。
	Sandbox       string     `json:"sandbox"`         // 空表示沿用项目设置；"on" 在 Cardex 沙箱内跑；"off" 整张卡在沙箱外跑。只能在 card add 时设定。
	Review        string     `json:"review"`          // 复核模式：空表示沿用目标和项目；auto、off、check、review。

	StrictDeps bool `json:"strict_deps,omitempty"` // Strict execution prerequisites; empty preserves legacy behavior.

	WaitQuestionID string `json:"-"` // Question bound to the current needs_input state.
}

// Route is the channel and model chosen before an attempt starts.
type Route struct {
	Channel string `json:"channel"`         // 渠道。
	Model   string `json:"model"`           // 模型。
	Speed   string `json:"speed,omitempty"` // 本次派发速度；空表示标准。
}

// ProfileRouteRecord captures the preference at selection time, without prompt text.
type ProfileRouteRecord struct {
	Name           string `json:"name"`
	Status         string `json:"status"`
	Preferred      Route  `json:"preferred"`
	Applied        bool   `json:"applied"`
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// RouteCandidate is one model considered during routing.
type RouteCandidate struct {
	Channel    string  `json:"channel"`    // 候选渠道。
	Model      string  `json:"model"`      // 候选模型。
	Family     string  `json:"family"`     // 模型族。
	Tier       Tier    `json:"tier"`       // 候选所用等级。
	Preference int     `json:"preference"` // 定位表偏好分组。
	Remaining  float64 `json:"remaining"`  // 选择时的剩余比例。
}

// FilteredCandidate records why a candidate was removed.
type FilteredCandidate struct {
	Channel string `json:"channel"` // 被过滤的渠道。
	Model   string `json:"model"`   // 被过滤的模型。
	Reason  string `json:"reason"`  // 过滤原因。
}

// RouteScore is the Pace score of a candidate that survived filtering.
type RouteScore struct {
	Channel string  `json:"channel"` // 打分的渠道。
	Model   string  `json:"model"`   // 打分的模型。
	Score   float64 `json:"score"`   // Pace 分数，剩余比例除以距重置的小时数。
}

// RouteReason is the structured explanation stored on an attempt.
type RouteReason struct {
	Profile           *ProfileRouteRecord    `json:"profile,omitempty"`
	PinSelected       *bool                  `json:"pin_selected,omitempty"`
	Candidates        []RouteCandidate       `json:"candidates"` // 候选列表。
	Filtered          []FilteredCandidate    `json:"filtered"`   // 被过滤的候选和原因。
	Scores            []RouteScore           `json:"scores"`     // 最终分数。
	Dispatch          *RouteDispatch         `json:"dispatch,omitempty"`
	ProviderModel     *ProviderModelEvidence `json:"provider_model,omitempty"`
	ResolvedModel     string                 `json:"resolved_model,omitempty"`
	Subscription      []SubscriptionEvidence `json:"subscription,omitempty"`
	Soft              *SoftAvoidRecord       `json:"soft,omitempty"`
	Shadow            *SoftAvoidRecord       `json:"shadow,omitempty"`
	ResetBoost        *ResetBoostRecord      `json:"reset_boost,omitempty"`
	SubscriptionRules []SubscriptionRuleHit  `json:"subscription_rules,omitempty"`
	RequestedTier     Tier                   `json:"requested_tier,omitempty"`
	ActualTier        Tier                   `json:"actual_tier,omitempty"`
	BorrowReason      string                 `json:"borrow_reason,omitempty"`
	Balance           *BalanceRecord         `json:"balance,omitempty"`
}

// BalanceRecord explains one balanced-consumption trial or applied choice.
// Unknown quota fields stay nil; they are never coerced to 0 or 1.
type BalanceRecord struct {
	Version               string                 `json:"version"`
	Mode                  string                 `json:"mode"`
	Applied               bool                   `json:"applied"`
	AttemptIndex          int                    `json:"attempt_index"`
	Baseline              string                 `json:"baseline"`
	Chosen                string                 `json:"chosen"`
	ChosenPool            string                 `json:"chosen_pool,omitempty"`
	BottleneckWindow      string                 `json:"bottleneck_window,omitempty"`
	Remaining             *float64               `json:"remaining,omitempty"`
	HardReserve           *float64               `json:"hard_reserve,omitempty"`
	InFlightReserved      *float64               `json:"in_flight_reserved,omitempty"`
	Available             *float64               `json:"available,omitempty"`
	EstimatedCost         *float64               `json:"estimated_cost,omitempty"`
	HoursUntilReset       *float64               `json:"hours_until_reset,omitempty"`
	Confidence            string                 `json:"confidence,omitempty"`
	Weight                *float64               `json:"weight,omitempty"`
	Share                 *float64               `json:"share,omitempty"`
	FallbackReason        string                 `json:"fallback_reason,omitempty"`
	SuppressedRuleActions []string               `json:"suppressed_rule_actions,omitempty"`
	Pools                 []BalancePoolCandidate `json:"pools,omitempty"`
}

// BalancePoolCandidate is one logical pool after admission and weighting.
type BalancePoolCandidate struct {
	PoolID           string   `json:"pool_id"`
	State            string   `json:"state"`
	ExcludeReason    string   `json:"exclude_reason,omitempty"`
	BottleneckWindow string   `json:"bottleneck_window,omitempty"`
	Remaining        *float64 `json:"remaining,omitempty"`
	HardReserve      *float64 `json:"hard_reserve,omitempty"`
	InFlightReserved *float64 `json:"in_flight_reserved,omitempty"`
	Available        *float64 `json:"available,omitempty"`
	InFlightCount    int      `json:"in_flight_count"`
	Weight           float64  `json:"weight"`
	Share            float64  `json:"share"`
	HashKey          *float64 `json:"hash_key,omitempty"`
	TopCandidate     string   `json:"top_candidate,omitempty"`
}

type SubscriptionRuleHit struct {
	Rule      string     `json:"rule"`
	Mode      string     `json:"mode"`
	Channel   string     `json:"channel"`
	Key       string     `json:"key"`
	Model     string     `json:"model"`
	Window    string     `json:"window"`
	Period    string     `json:"period,omitempty"`
	Remaining float64    `json:"remaining"`
	ResetAt   *time.Time `json:"reset_at,omitempty"`
	Action    string     `json:"action"`
	Latched   bool       `json:"latched,omitempty"`
}

type SubscriptionEvidence struct {
	Channel       string     `json:"channel"`
	Key           string     `json:"key"`
	Provider      string     `json:"provider,omitempty"`
	State         string     `json:"state"`
	UnknownWhy    string     `json:"unknown_why,omitempty"`
	CapturedAt    *time.Time `json:"captured_at,omitempty"`
	Floor         *float64   `json:"floor,omitempty"`
	FloorWindow   string     `json:"floor_window,omitempty"`
	FloorReset    *time.Time `json:"floor_reset,omitempty"`
	RedlineHeld   bool       `json:"redline_held,omitempty"`
	RedlineUntil  *time.Time `json:"redline_until,omitempty"`
	RedlineSource string     `json:"redline_source,omitempty"`
}

type SoftAvoidRecord struct {
	Applied  bool     `json:"applied"`
	Baseline string   `json:"baseline"`
	Chosen   string   `json:"chosen"`
	Demoted  []string `json:"demoted"`
	Floor    float64  `json:"floor"`
}

type ResetBoostRecord struct {
	Applied  bool     `json:"applied"`
	Baseline string   `json:"baseline"`
	Chosen   string   `json:"chosen"`
	Boosted  []string `json:"boosted"`
}

// RouteDispatch snapshots the runner and constraints before fallback updates a card's pin.
type RouteDispatch struct {
	Runner                RunnerName `json:"runner"`
	Channel               string     `json:"expected_channel,omitempty"`
	Model                 string     `json:"expected_model,omitempty"`
	Tier                  Tier       `json:"expected_tier,omitempty"`
	ActualTier            Tier       `json:"actual_tier,omitempty"`
	CompatibleBindingID   string     `json:"compatible_binding_id,omitempty"` // Nonsecret staged API identity.
	ExhaustionPoolID      string     `json:"exhaustion_pool_id,omitempty"`
	StrictComparison      bool       `json:"strict_comparison,omitempty"`
	ComparisonInputDigest string     `json:"comparison_input_digest,omitempty"`
	Speed                 string     `json:"speed,omitempty"`        // 请求并实际派发的速度；空表示标准。
	SpeedSource           string     `json:"speed_source,omitempty"` // card 或 profile。
}

// SelectedTier returns the stored tier of the selected route, when known.
func (r RouteReason) SelectedTier(selected Route) Tier {
	if r.Dispatch != nil && r.Dispatch.Tier != TierNone {
		return r.Dispatch.ActualTier
	}
	if r.ActualTier != TierNone {
		return r.ActualTier
	}
	for _, cand := range r.Candidates {
		if cand.Channel == selected.Channel && cand.Model == selected.Model && cand.Tier.Rank() > 0 {
			return cand.Tier
		}
	}
	return TierNone
}

// Usage is token consumption with where the number came from.
type Usage struct {
	Tokens     int64   `json:"tokens"`     // 消耗的 token 数。
	Source     string  `json:"source"`     // 用量来源，例如事件流或时长估算。
	Confidence float64 `json:"confidence"` // 置信度，0 到 1。
}

// Attempt is one executor run of a card.
type Attempt struct {
	ID           string      `json:"id"`            // 尝试标识。
	Card         string      `json:"card"`          // 所属卡。
	Index        int         `json:"index"`         // 同一张卡上的尝试序号，从 0 起。
	Route        Route       `json:"route"`         // 派发前确定的渠道和模型。
	RouteReason  RouteReason `json:"route_reason"`  // 选择理由。
	Worktree     string      `json:"worktree"`      // 本次尝试的 worktree 路径。
	Branch       string      `json:"branch"`        // 卡分支，cardex/<objective>/c/<card>。
	BaseCommit   string      `json:"base_commit"`   // 起点提交。
	HeadCommit   string      `json:"head_commit"`   // 结束时的提交。
	PID          int         `json:"pid"`           // 宿主进程号，供重启后对账。
	StartedAt    time.Time   `json:"started_at"`    // 开始时间。
	EndedAt      time.Time   `json:"ended_at"`      // 结束时间。
	Exit         *int        `json:"exit"`          // 执行器退出码；未结束为空。
	Usage        Usage       `json:"usage"`         // token 用量及其来源和置信度。
	Outcome      Outcome     `json:"outcome"`       // 收割得出的结果。
	ErrorClass   ErrorClass  `json:"error_class"`   // 执行器错误类。
	ErrorExcerpt string      `json:"error_excerpt"` // 错误摘录。
	PromptPath   string      `json:"prompt_path"`   // 调度方事先写好的 prompt 文件路径。
}

// QuotaWindow is one configured usage window on a channel.
type QuotaWindow struct {
	Name          string     `json:"name"`                    // 窗口名，例如 5h、daily、weekly、monthly。
	ResetRule     string     `json:"reset_rule"`              // 重置规则：固定时刻或滚动。
	ResetAt       time.Time  `json:"reset_at"`                // 本窗口的重置时间。
	LimitTokens   int64      `json:"limit_tokens"`            // token 上限；0 表示未配置。
	LimitRequests int64      `json:"limit_requests"`          // 请求上限；0 表示未配置。
	UsedTokens    int64      `json:"used_tokens"`             // 窗口内已计入的 token。
	UsedRequests  *int64     `json:"used_requests,omitempty"` // 窗口内已计入的请求数；nil 表示未观测。
	ObservedAt    *time.Time `json:"observed_at,omitempty"`   // 快照采样时间；nil 表示历史未记录。
	Remaining     float64    `json:"remaining"`               // 剩余比例，1 表示全满；未配置上限时无意义。
	Confidence    float64    `json:"confidence"`              // 余量置信度。
}

// Channel is one configured executor account.
type Channel struct {
	ID            string        `json:"id"`             // 渠道标识。
	Runner        RunnerName    `json:"runner"`         // 执行器种类。
	EngineProfile string        `json:"engine_profile"` // 仅 claude 使用的 engines 档案。
	SourceGroup   string        `json:"source_group"`   // 同一订阅或账号。
	Family        string        `json:"family"`         // 模型族，复核卡要求与作者不同。
	Tier          Tier          `json:"tier"`           // 注册时声明的等级，供调度和测试使用。
	Models        []string      `json:"models"`         // 可用模型。
	Concurrency   int           `json:"concurrency"`    // 本地并发上限；0 表示不设本地上限，由渠道自身的限流决定。
	QuotaWindows  []QuotaWindow `json:"quota_windows"`  // 额度窗口。
	Redline       float64       `json:"redline"`        // 保留比例，剩余比例小于等于它则不参与自动选择。
	Health        Health        `json:"health"`         // ok、auth_failed 或 degraded。
	LastError     string        `json:"last_error"`     // 最近一次错误。
}

// Positioning is one approved row of the model-positioning table.
type Positioning struct {
	ID           string   `json:"id"`           // 定位行标识。
	Version      int      `json:"version"`      // 定位表版本，只在提案批准后增加。
	Model        string   `json:"model"`        // 模型名。
	Family       string   `json:"family"`       // 模型族。
	Tiers        []Tier   `json:"tiers"`        // 该模型能承担的等级。
	Capabilities []string `json:"capabilities"` // 能力，例如 web、goal_mode。
	Preference   int      `json:"preference"`   // 偏好分组，路由时先按它分组。
	// Kinds limits the row to these card kinds; empty means every kind.
	// One model may have several rows, each with its own kinds and preference,
	// so design, review and dev cards in the same tier can fall back differently.
	Kinds []CardKind `json:"kinds,omitempty"`
}

// Delivery is one notification attempt for a question.
type Delivery struct {
	At          time.Time `json:"at"`          // 投递时间。
	Adapter     string    `json:"adapter"`     // 适配器：codex、hermes、lark 或 file。
	Destination string    `json:"destination"` // 投递目的地。
	// StallEpisode is present only on new stalled-node questions. It is a
	// provenance marker, not an extra destination or a delivery attempt.
	StallEpisode string `json:"stall_episode,omitempty"`
	// UrgentBreaker is minted by DevStep for genuine non-stall breakers.
	UrgentBreaker bool `json:"urgent_breaker,omitempty"`
}

// Question is a decision waiting on a person.
type Question struct {
	ID         string       `json:"id"`         // 问题标识。
	Objective  string       `json:"objective"`  // 所属目标。
	Scope      string       `json:"scope"`      // 范围：节点或卡的标识。
	ScopeKind  string       `json:"scope_kind"` // node 或 card。
	Kind       QuestionKind `json:"kind"`       // freeze、reopen、breaker、budget、refusal、done、custom。
	Text       string       `json:"text"`       // 问题正文。
	Options    []string     `json:"options"`    // 可选答案。
	Answer     string       `json:"answer"`     // 已选答案；空表示未回复。
	Deliveries []Delivery   `json:"deliveries"` // 投递记录。
}

// StallBreakerReason is kept stable for old questions and the replan ledger.
const StallBreakerReason = "no merge within stall window"

// StallNoticeEntity and event types are the append-only manager wake outbox.
const (
	StallNoticeEntity       = "manager:stall-notices"
	EventStallNotice        = "breaker_stall_notice"
	EventStallWakeRouteHeld = "stall_wake_route_held"
)

// StallQuestionHoldKey binds a hold to a question, rather than a batch.
func StallQuestionHoldKey(id string) string { return "question:" + id }

// StallNotice links a stall episode to a real question. A legacy question has
// already used the regular notification path and must not enter a new batch.
type StallNotice struct {
	Objective    string   `json:"objective"`
	Node         string   `json:"node"`
	Question     string   `json:"question"`
	Episode      string   `json:"episode"`
	Anchor       string   `json:"anchor"`
	AnchorKind   string   `json:"anchor_kind"`
	Spend        int64    `json:"spend"`
	Legacy       bool     `json:"legacy,omitempty"`
	Destinations []string `json:"destinations,omitempty"`
}

// StallWakeEpisode records that this question must never fall back to
// ordinary, unpinned delivery if its manager outbox entry is lost.
func (q Question) StallWakeEpisode() string {
	for _, d := range q.Deliveries {
		if d.StallEpisode != "" {
			return d.StallEpisode
		}
	}
	return ""
}

func (q Question) HasUrgentBreakerProvenance() bool {
	for _, d := range q.Deliveries {
		if d.UrgentBreaker {
			return true
		}
	}
	return false
}

// HasStallBreakerShape checks the original question surface. Marked rows
// whose fields were edited still belong to stall handling, but no longer
// match the evidence needed to batch or deduplicate the operator question.
func (q Question) HasStallBreakerShape() bool {
	return q.ScopeKind == "node" && q.Kind == QuestionBreaker && q.Text == "breaker: "+StallBreakerReason
}

// IsStallWake classifies before mutable routing or urgency rules.
func (q Question) IsStallWake() bool {
	return q.StallWakeEpisode() != "" || q.HasStallBreakerShape()
}

func (s StallNotice) HasIdentity() bool {
	return s.Objective != "" && s.Node != "" && s.Question != "" && s.Episode != ""
}

// EventObjectiveDecision records when a stored answer last changed without copying its text.
const EventObjectiveDecision = "objective_decision"

// Event is an append-only fact used by the board and the scorecard.
type Event struct {
	ID     string          `json:"id"`     // 事件标识。
	TS     time.Time       `json:"ts"`     // 发生时间。
	Entity string          `json:"entity"` // 相关实体，形如 card:<id>。
	Type   string          `json:"type"`   // 事件类型。
	Data   json.RawMessage `json:"data"`   // 事件数据。
}

// ObjectiveFact stores a shared Research fact at objective granularity.
type ObjectiveFact struct {
	ObjectiveID  string    `json:"objective_id"`
	FactKey      string    `json:"fact_key"`
	QuestionText string    `json:"question_text"`
	Answer       string    `json:"answer,omitempty"`
	Evidence     string    `json:"evidence,omitempty"`
	CitedPaths   []string  `json:"cited_paths,omitempty"`
	Confidence   string    `json:"confidence,omitempty"`
	Commit       string    `json:"commit,omitempty"`
	SourceNodeID string    `json:"source_node_id,omitempty"`
	SourceCardID string    `json:"source_card_id,omitempty"`
	Status       string    `json:"status"`
	UpdatedAt    time.Time `json:"updated_at"`
}
