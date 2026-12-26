// Package prompt builds the executor prompt in a stable order. Design §8.
package prompt

import (
	"encoding/json"

	"github.com/OttoPrua/Cardex/internal/model"
)

// Input is the material Build concatenates.
type Input struct {
	ProjectRules   []string             // owner-set rules inherited before objective-specific rules
	Card           model.Card           // 卡正文、声明和验收命令。
	Objective      model.Objective      // 目标，用于定位上下文包。
	Nodes          []model.DesignNode   // 相关设计节点。
	PreviousDesign string               // 上轮设计结论。
	Facts          []model.OpenQuestion // 事实摘要。仅 design、plan、replan 渲染，含目标的 Q0。
	Context        string               // 上下文包正文；空则从集成分支的提交读取。
	ReworkNote     string               // 返工意见；没有则为空。
	ReviewFocus    string               // Runtime-only guidance for review cards.
	Repo           string               // 读取 context.md 和节点文档的仓库。
	Revision       string               // 读取文档所用的提交，通常是集成分支 HEAD。
	DesignDir      string               // 设计文档目录；空则 docs/design/。
	RepairHint     model.RepairHint     // controlled producer hint; never raw diagnostics.
	Stage          *StageContext        // Verified bounded evidence or nil.
	// FailureLocators is a coordinate document already checked against FailureBound.
	// Empty, or a document that no longer matches that bound, leaves the repair
	// summary exactly as it is. Review prompts ignore both fields.
	FailureLocators []byte
	FailureBound    model.FailureLocateBound
	// ConflictFiles is the exact unmerged path list for a KindRebase card.
	// Empty means Build falls back to the recorded card body, then renders
	// rebase.md without a file list.
	ConflictFiles []string
}

// StageContext replaces the broad context pack with scoped evidence and Git references.
type StageContext struct {
	Data                        json.RawMessage
	Review                      bool // the reviewer starts cold, without previous opinions or notes
	ReviewUnavailable           bool // reviewer has no frozen range or validation, including explicit standalone tasks
	StrictReviewObjects         bool // host-bound, exact Git objects without replacement or graft mapping
	ReviewAcceptanceUnavailable bool // frozen Git range is known, but no acceptance evidence was imported
	Rework                      bool // the previous review note has been captured from structured evidence
}

const MeasurementVersion = 1

// Measurement records shadow byte counts and local digests from BuildMeasured.
// It never contains prompt text or private filesystem paths.
type Measurement struct {
	Version            int    `json:"version"`
	Kind               string `json:"kind"`
	Stage              bool   `json:"stage"`
	StageFallback      bool   `json:"stage_fallback"`
	Base               string `json:"base,omitempty"`
	ContextBlob        string `json:"context_blob,omitempty"`
	GroupKey           string `json:"group_key"`
	TemplateBytes      int    `json:"template_bytes"`
	HardRulesBytes     int    `json:"hard_rules_bytes"`
	SharedBytes        int    `json:"shared_bytes"`
	FactsBytes         int    `json:"facts_bytes"`
	CardBytes          int    `json:"card_bytes"`
	TotalBytes         int    `json:"total_bytes"`
	StablePrefixBytes  int    `json:"stable_prefix_bytes"`
	StablePrefixDigest string `json:"stable_prefix_digest"`
}
