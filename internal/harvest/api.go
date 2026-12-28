// Package harvest turns an attempt's workspace evidence into an outcome. Design §5.
package harvest

import (
	"errors"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/strongcustody"
)

// ErrNotImplemented is kept for compatibility; nothing in this package returns it now.
var ErrNotImplemented = errors.New("not implemented")

// Input is everything the harvester may look at. Event streams are best-effort.
type Input struct {
	Attempt    model.Attempt    // 正在收割的尝试。
	Card       model.Card       // 所属卡，含声明和验收命令。
	Exit       int              // 进程退出码。
	Output     []byte           // 执行器输出。
	ErrorClass model.ErrorClass // runner.Classify 的结果。
	Repo       string           // 用于比较符号的仓库。
	Home       string           // serve 解析出的 CARDEX_HOME。空则不写证据文件。
	Scratch    string           // 项目 scratch_dir。空则用 home 的 scratch_dir，再空则用进程临时目录。
	Runner     string           // 实际执行这次尝试的 runner。空则摘要里留空。
	// ExpectedChannel 和 ExpectedModel 是目标或卡上固定的渠道和模型。都空表示没有固定值。
	ExpectedChannel     string
	ExpectedModel       string
	CaptureStrongResult *strongcustody.Capture // Only an opted-in strong stage requests a complete canonical result.
	ExpectedTier        string                 // 复核卡的档位。空表示不拿档位做对照。
	ExpectedSpeed       string                 // 非空时摘要速度必须一致。空表示不拿速度做对照。

	SingleShot             bool
	SingleShotExit         model.SingleShotExit
	SingleShotDuration     time.Duration
	SingleShotVerifierRepo string
}

// Result is the outcome and the evidence behind it.
type Result struct {
	Outcome    model.Outcome    // 由工作区证据决定的结果。
	ErrorClass model.ErrorClass // 错误类。
	// TimeoutSource records executor, acceptance, both, or unknown.
	// Empty means harvest recorded no source. An older result omits it and
	// keeps the current retry decision, which still reads Outcome.
	TimeoutSource string
	Excerpt       string                // 错误或失败摘录。
	Claims        []model.Claim         // 按实际改动更新后的声明；超出声明不算失败。
	Evidence      string                // 判定依据。
	ResultText    string                // 宽松解析前的结果文件原文。
	StrongResult  *strongcustody.Result // Present only for complete, valid, successful opted-in results.
	EvidenceErr   error                 // acceptance.log 或 result.md 写失败。outcome 不变。

	singleShotPass *singleShotPass
}

// Harvest reads the exit code, the event stream, the diff, acceptance, and the result file.
// The implementation lives in harvest.go.
