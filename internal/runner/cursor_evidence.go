package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

// CursorSingleShotEvidence reports only observed structured fields. It
// does not alter legacy totals, provider accounting or routing thresholds.
func CursorSingleShotEvidence(output []byte, parsed model.Usage) (UsageReceipt, bool) {
	u := DescribeUsage(Cursor{}, output, parsed)
	var candidate map[string]json.RawMessage
	var terminal bool
	var explicitFailure bool
	inspect := func(line []byte) {
		var doc map[string]json.RawMessage
		if json.Unmarshal(line, &doc) != nil {
			return
		}
		var kind, subtype string
		var failed bool
		_ = json.Unmarshal(doc["type"], &kind)
		_ = json.Unmarshal(doc["subtype"], &subtype)
		_ = json.Unmarshal(doc["is_error"], &failed)
		if kind == "error" || (kind == "result" && (failed || strings.HasPrefix(subtype, "error"))) {
			explicitFailure = true
		}
		if _, ok := tokensFromUsage(doc["usage"], cursorUsageAliases); !ok {
			return
		}
		candidate = nil
		terminal = kind == "result"
		if terminal {
			_ = json.Unmarshal(doc["usage"], &candidate)
		}
	}
	if completeJSONObject(output) {
		inspect(output)
	} else {
		sc := bufio.NewScanner(bytes.NewReader(output))
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			inspect(sc.Bytes())
		}
		if sc.Err() != nil {
			// Loss of structured evidence is not a healthy exit witness.
			return u, true
		}
	}
	if !terminal || candidate == nil || u.Total == nil {
		u.Terminal = false
		u.Input, u.Output, u.CacheRead, u.CacheWrite, u.Reasoning = nil, nil, nil, nil, nil
		return u, explicitFailure
	}
	exact := func(key string) *int64 {
		if n, ok := nonnegJSONInt(candidate[key]); ok {
			return &n
		}
		return nil
	}
	u.Terminal = true
	u.Input = exact("inputTokens")
	u.Output = exact("outputTokens")
	u.CacheRead = exact("cacheReadTokens")
	u.CacheWrite = exact("cacheWriteTokens")
	return u, explicitFailure
}
