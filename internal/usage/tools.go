package usage

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

const (
	catSearch = "search"
	catSource = "source_read"
	catDiff   = "diff"
	catTest   = "test"
	catBuild  = "build"
	catWrite  = "write/edit"
	catWait   = "wait"
	catOther  = "other"
	catShell  = "shell"
)

// parseToolStream reads one executor event capture. An empty capture returns
// nil. Only top-level protocol objects are events. JSON nested in model text,
// tool arguments, or result bodies is not a tool call. The report keeps
// counts and byte sizes only.
func parseToolStream(stream string, trustedInput *int64) *ToolReport {
	if strings.TrimSpace(stream) == "" {
		return nil
	}
	p := &toolParser{
		byID:    map[string]*callState{},
		pending: map[string][]*callState{},
		seen:    map[[32]byte]struct{}{},
	}
	p.truncated = scanTopLevel([]byte(stream), p.event)
	return p.report(trustedInput)
}

type toolRollup struct {
	forcePartial         bool
	dropFullUnattributed bool
}

func rollupTools(items []resolved, opt toolRollup) *ToolReport {
	any := false
	for _, item := range items {
		if item.Tools != nil {
			any = true
			break
		}
	}
	if !any {
		return nil
	}
	out := &ToolReport{
		Version: ToolReportVersion,
		Source:  ToolSourceTrusted,
		Manager: ManagerAttribution{Coverage: CoveragePartial},
	}
	var calls int64
	var byteAcc fieldAcc
	var turnAcc fieldAcc
	missingStream := 0
	sawUnknown, sawPartial, sawComplete := false, false, false
	cats := map[string]*catMerge{}
	for _, item := range items {
		if item.Tools == nil {
			missingStream++
			continue
		}
		t := item.Tools
		switch t.Coverage {
		case CoverageComplete:
			sawComplete = true
		case CoveragePartial:
			sawPartial = true
		default:
			sawUnknown = true
		}
		if t.Overflow {
			out.Overflow = true
		}
		if t.ToolCalls > math.MaxInt64-calls {
			out.Overflow = true
		} else {
			calls += t.ToolCalls
		}
		if t.KnownResultBytes != nil {
			byteAcc.observe(t.KnownResultBytes, true)
		}
		if (t.ToolCalls > 0 && t.ToolResultBytes == nil) || t.Coverage == CoverageUnknown {
			byteAcc.missing = true
		}
		if t.ProviderTurns != nil {
			turnAcc.observe(t.ProviderTurns, true)
		} else {
			turnAcc.missing = true
		}
		mergeCats(cats, t.Categories)
	}
	if missingStream > 0 {
		byteAcc.missing = true
		turnAcc.missing = true
		for _, cat := range cats {
			cat.bytes.missing = true
			cat.repeatedMissing = true
		}
	}
	out.ToolCalls = calls
	if byteAcc.overflow || turnAcc.overflow {
		out.Overflow = true
	}
	if !out.Overflow {
		out.ToolResultBytes = byteAcc.full()
		out.KnownResultBytes = cloneIntPtr(byteAcc.known)
		out.ProviderTurns = turnAcc.full()
	}
	out.Categories = catsToStruct(cats, out.Overflow)
	if calls > 0 && !out.Overflow {
		var other int64
		if out.Categories != nil && out.Categories.Other != nil {
			other = out.Categories.Other.Calls
		}
		out.UnclassifiedBPS = cloneInt(other * 10000 / calls)
	}
	switch {
	case missingStream > 0 || sawPartial || (sawUnknown && sawComplete):
		out.Coverage = CoveragePartial
	case sawUnknown:
		out.Coverage = CoverageUnknown
	case sawComplete:
		out.Coverage = CoverageComplete
	default:
		out.Coverage = CoverageUnknown
	}
	if opt.forcePartial && out.Coverage == CoverageComplete {
		out.Coverage = CoveragePartial
	}
	var inAcc fieldAcc
	for _, item := range items {
		if item.Input != nil && (item.Quality == QualityPartial || item.Quality == QualityTerminal) {
			inAcc.observe(item.Input, true)
		} else {
			inAcc.missing = true
		}
	}
	if inAcc.overflow {
		out.Overflow = true
		out.KnownUnattributedInput = nil
	} else {
		out.KnownUnattributedInput = cloneIntPtr(inAcc.known)
		if !opt.dropFullUnattributed {
			out.UnattributedInput = inAcc.full()
		}
	}
	return out
}

type catMerge struct {
	calls           int64
	bytes           fieldAcc
	dur             int64
	durSet          bool
	durMissing      bool
	durOverflow     bool
	repeated        fieldAcc
	repeatedMissing bool
}

func mergeCats(dst map[string]*catMerge, cats *ToolCategories) {
	if cats == nil {
		return
	}
	pairs := []struct {
		name   string
		stat   *ToolCategoryStat
		source bool
	}{
		{catSearch, cats.Search, false},
		{catSource, cats.SourceRead, true},
		{catDiff, cats.Diff, false},
		{catTest, cats.Test, false},
		{catBuild, cats.Build, false},
		{catWrite, cats.WriteEdit, false},
		{catWait, cats.Wait, false},
		{catOther, cats.Other, false},
	}
	for _, pair := range pairs {
		if pair.stat == nil {
			continue
		}
		m := dst[pair.name]
		if m == nil {
			m = &catMerge{}
			dst[pair.name] = m
		}
		mergeStat(m, pair.stat, pair.source)
	}
}

func mergeStat(m *catMerge, st *ToolCategoryStat, source bool) {
	if st.Calls > math.MaxInt64-m.calls {
		m.bytes.overflow = true
		m.bytes.known = nil
		return
	}
	m.calls += st.Calls
	if st.KnownResultBytes != nil {
		m.bytes.observe(st.KnownResultBytes, true)
	}
	if st.Calls > 0 && st.ResultBytes == nil {
		m.bytes.missing = true
	}
	if st.Calls > 0 && st.DurationMS == nil {
		m.durMissing = true
	}
	if st.DurationMS != nil && !m.durOverflow {
		if *st.DurationMS > math.MaxInt64-m.dur {
			m.durOverflow = true
		} else {
			m.dur += *st.DurationMS
			m.durSet = true
		}
	}
	if source {
		if st.RepeatedBytes != nil {
			m.repeated.observe(st.RepeatedBytes, true)
		} else if st.Calls > 0 {
			m.repeatedMissing = true
		}
	}
}

func catsToStruct(m map[string]*catMerge, overflow bool) *ToolCategories {
	if len(m) == 0 {
		return nil
	}
	out := &ToolCategories{}
	for name, cat := range m {
		st := &ToolCategoryStat{Calls: cat.calls}
		if !overflow && !cat.bytes.overflow {
			st.KnownResultBytes = cloneIntPtr(cat.bytes.known)
			st.ResultBytes = cat.bytes.full()
		}
		if cat.durSet && !cat.durMissing && !cat.durOverflow && !overflow {
			st.DurationMS = cloneInt(cat.dur)
		}
		if name == catSource && !cat.repeatedMissing && !cat.repeated.overflow && !overflow {
			st.RepeatedBytes = cat.repeated.full()
		}
		switch name {
		case catSearch:
			out.Search = st
		case catSource:
			out.SourceRead = st
		case catDiff:
			out.Diff = st
		case catTest:
			out.Test = st
		case catBuild:
			out.Build = st
		case catWrite:
			out.WriteEdit = st
		case catWait:
			out.Wait = st
		default:
			out.Other = st
		}
	}
	return out
}

type callState struct {
	category         string
	seq              int
	bytes            *int64
	bytesKnown       bool
	bytesConflict    bool
	duration         *int64
	durationConflict bool
	version          string
	hasVersion       bool
	versionConflict  bool
	readRange        string
	rangeConflict    bool
}

type toolEvent struct {
	id         string
	start      bool
	category   string
	bytes      *int64
	bytesKnown bool
	duration   *int64
	hasVersion bool
	version    string
	readRange  string
}

type toolParser struct {
	protocol         bool
	inTurn           bool
	openThread       bool
	sawEnd           bool
	afterEnd         bool
	truncated        bool
	byID             map[string]*callState
	order            []*callState
	pending          map[string][]*callState
	seen             map[[32]byte]struct{}
	turnCount        int64
	sawTurn          bool
	numTurns         *int64
	numTurnsSet      bool
	numTurnsConflict bool
}

func (p *toolParser) once(raw []byte) bool {
	sum := sha256.Sum256(raw)
	if _, ok := p.seen[sum]; ok {
		return false
	}
	p.seen[sum] = struct{}{}
	return true
}

func (p *toolParser) markProtocol() {
	p.protocol = true
	if p.sawTurn || p.sawEnd {
		p.afterEnd = true
	}
}

func (p *toolParser) event(doc map[string]json.RawMessage, raw []byte) {
	kind := jsonString(doc["type"])
	switch kind {
	case "thread.started":
		p.markProtocol()
		p.openThread = true
	case "turn.started":
		p.markProtocol()
		p.inTurn = true
	case "turn.completed":
		p.protocol = true
		p.inTurn = false
		p.openThread = false
		p.afterEnd = false
		if p.turnCount < math.MaxInt64 {
			p.turnCount++
		}
		p.sawTurn = true
	case "turn.failed":
		if p.sawTurn || p.sawEnd {
			p.afterEnd = true
		}
	case "item.started", "item.completed":
		if !p.once(raw) {
			return
		}
		p.codexItem(kind, doc["item"])
	case "tool_call":
		if !p.once(raw) {
			return
		}
		p.cursorTool(doc)
	case "assistant", "user":
		if !p.once(raw) {
			return
		}
		p.contentMessage(doc["message"])
	case "result", "end":
		p.sawEnd = true
		p.inTurn = false
		p.openThread = false
		p.afterEnd = false
		if n, ok := jsonInt(doc["num_turns"]); ok {
			if !p.numTurnsSet {
				p.numTurns = cloneInt(n)
				p.numTurnsSet = true
			} else if p.numTurns == nil || *p.numTurns != n {
				p.numTurnsConflict = true
			}
		}
	}
}

func (p *toolParser) codexItem(kind string, raw json.RawMessage) {
	if len(raw) == 0 || raw[0] != '{' {
		return
	}
	var item map[string]json.RawMessage
	if json.Unmarshal(raw, &item) != nil {
		return
	}
	itemType := jsonString(item["type"])
	switch itemType {
	case "", "agent_message", "reasoning", "error", "plan", "message":
		if itemType != "" {
			p.markProtocol()
		}
		return
	}
	p.markProtocol()
	cat, cmd := itemCategory(itemType, item)
	if cat == catShell {
		if cmd == "" {
			cat = catOther
		} else {
			cat = commandCategory(cmd)
		}
	}
	ev := toolEvent{
		id:       jsonString(item["id"]),
		start:    kind == "item.started",
		category: cat,
	}
	if !ev.start {
		if n, ok := codexBytes(itemType, item); ok {
			ev.bytesKnown = true
			ev.bytes = cloneInt(n)
		}
	}
	if n, ok := jsonInt(item["duration_ms"]); ok {
		ev.duration = cloneInt(n)
	}
	if v := jsonString(item["content_version"]); v != "" {
		ev.hasVersion = true
		ev.version = v
	}
	ev.readRange = firstString(item, "read_range", "range")
	p.add(ev)
}

func (p *toolParser) cursorTool(doc map[string]json.RawMessage) {
	subtype := jsonString(doc["subtype"])
	if subtype != "started" && subtype != "completed" {
		return
	}
	raw := doc["tool_call"]
	if len(raw) == 0 || raw[0] != '{' {
		return
	}
	var tool map[string]json.RawMessage
	if json.Unmarshal(raw, &tool) != nil || len(tool) != 1 {
		return
	}
	p.markProtocol()
	var name string
	var bodyRaw json.RawMessage
	for key, value := range tool {
		name = key
		bodyRaw = value
	}
	var body map[string]json.RawMessage
	if len(bodyRaw) == 0 || bodyRaw[0] != '{' || json.Unmarshal(bodyRaw, &body) != nil {
		body = map[string]json.RawMessage{}
	}
	var args map[string]json.RawMessage
	if a := body["args"]; len(a) > 0 && a[0] == '{' {
		json.Unmarshal(a, &args)
	}
	cat := nameCategory(name)
	cmd := jsonString(args["command"])
	if cat == catShell {
		if cmd == "" {
			cat = catOther
		} else {
			cat = commandCategory(cmd)
		}
	}
	ev := toolEvent{
		id:       firstString(doc, "call_id", "id"),
		start:    subtype == "started",
		category: cat,
	}
	if !ev.start {
		if res, ok := body["result"]; ok {
			if n, ok := measureContent(res); ok {
				ev.bytesKnown = true
				ev.bytes = cloneInt(n)
			}
		}
	}
	if n, ok := jsonInt(doc["duration_ms"]); ok {
		ev.duration = cloneInt(n)
	} else if n, ok := jsonInt(body["duration_ms"]); ok {
		ev.duration = cloneInt(n)
	}
	if v := jsonString(args["content_version"]); v != "" {
		ev.hasVersion = true
		ev.version = v
	}
	ev.readRange = firstString(args, "read_range", "range")
	p.add(ev)
}

func (p *toolParser) contentMessage(raw json.RawMessage) {
	if len(raw) == 0 || raw[0] != '{' {
		return
	}
	var msg map[string]json.RawMessage
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	content := msg["content"]
	if len(content) == 0 || content[0] != '[' {
		return
	}
	var blocks []json.RawMessage
	if json.Unmarshal(content, &blocks) != nil {
		return
	}
	p.markProtocol()
	for _, block := range blocks {
		if len(block) == 0 || block[0] != '{' {
			continue
		}
		var b map[string]json.RawMessage
		if json.Unmarshal(block, &b) != nil {
			continue
		}
		switch jsonString(b["type"]) {
		case "tool_use":
			p.add(contentTool(b, true))
		case "tool_result":
			p.add(contentTool(b, false))
		}
	}
}

func contentTool(b map[string]json.RawMessage, start bool) toolEvent {
	name := jsonString(b["name"])
	var input map[string]json.RawMessage
	if in := b["input"]; len(in) > 0 && in[0] == '{' {
		json.Unmarshal(in, &input)
	}
	if strings.EqualFold(name, "CallDynamicTool") {
		if inner := jsonString(input["toolName"]); inner != "" {
			name = inner
		}
	}
	ev := toolEvent{start: start}
	if start || name != "" {
		cat := nameCategory(name)
		cmd := jsonString(input["command"])
		if cat == catShell {
			if cmd == "" {
				cat = catOther
			} else {
				cat = commandCategory(cmd)
			}
		}
		ev.category = cat
	}
	if start {
		ev.id = jsonString(b["id"])
	} else {
		ev.id = firstString(b, "tool_use_id", "id")
		if c, ok := b["content"]; ok {
			if n, ok := measureContent(c); ok {
				ev.bytesKnown = true
				ev.bytes = cloneInt(n)
			}
		}
	}
	if v := jsonString(input["content_version"]); v != "" {
		ev.hasVersion = true
		ev.version = v
	}
	ev.readRange = firstString(input, "read_range", "range")
	if n, ok := jsonInt(b["duration_ms"]); ok {
		ev.duration = cloneInt(n)
	}
	return ev
}

func (p *toolParser) add(ev toolEvent) {
	if ev.category == catShell {
		ev.category = catOther
	}
	var c *callState
	switch {
	case ev.id != "":
		c = p.byID[ev.id]
		if c == nil {
			c = &callState{seq: len(p.order)}
			p.byID[ev.id] = c
			p.order = append(p.order, c)
		}
	case ev.start:
		c = &callState{seq: len(p.order), category: ev.category}
		p.order = append(p.order, c)
		if ev.category != "" {
			p.pending[ev.category] = append(p.pending[ev.category], c)
		}
	default:
		if ev.category != "" {
			if q := p.pending[ev.category]; len(q) > 0 {
				c = q[0]
				p.pending[ev.category] = q[1:]
			}
		} else {
			c = p.popOldestPending()
		}
		if c == nil {
			if ev.category == "" {
				ev.category = catOther
			}
			c = &callState{seq: len(p.order)}
			p.order = append(p.order, c)
		}
	}
	if ev.category != "" {
		if c.category == "" {
			c.category = ev.category
		} else if c.category != ev.category {
			c.category = catOther
		}
	} else if c.category == "" {
		c.category = catOther
	}
	if ev.start {
		// A start does not invent a result size.
	} else if ev.bytesKnown {
		switch {
		case c.bytesConflict:
		case !c.bytesKnown:
			c.bytesKnown = true
			c.bytes = ev.bytes
		case c.bytes != nil && ev.bytes != nil && *c.bytes == *ev.bytes:
		default:
			c.bytesKnown = false
			c.bytes = nil
			c.bytesConflict = true
		}
	}
	if ev.duration != nil && !c.durationConflict {
		if c.duration == nil {
			c.duration = ev.duration
		} else if *c.duration != *ev.duration {
			c.duration = nil
			c.durationConflict = true
		}
	}
	if ev.hasVersion && !c.versionConflict {
		if !c.hasVersion {
			c.hasVersion = true
			c.version = ev.version
		} else if c.version != ev.version {
			c.hasVersion = false
			c.version = ""
			c.versionConflict = true
		}
	}
	if ev.readRange != "" && !c.rangeConflict {
		if c.readRange == "" {
			c.readRange = ev.readRange
		} else if c.readRange != ev.readRange {
			c.readRange = ""
			c.rangeConflict = true
		}
	}
}

func (p *toolParser) popOldestPending() *callState {
	var best *callState
	var bestCat string
	for cat, q := range p.pending {
		if len(q) == 0 {
			continue
		}
		if best == nil || q[0].seq < best.seq {
			best = q[0]
			bestCat = cat
		}
	}
	if best == nil {
		return nil
	}
	p.pending[bestCat] = p.pending[bestCat][1:]
	return best
}

func (p *toolParser) report(trustedInput *int64) *ToolReport {
	out := &ToolReport{
		Version: ToolReportVersion,
		Source:  ToolSourceTrusted,
		Manager: ManagerAttribution{Coverage: CoveragePartial},
	}
	if p.sawTurn {
		out.ProviderTurns = cloneInt(p.turnCount)
	} else if p.numTurnsSet && !p.numTurnsConflict {
		out.ProviderTurns = cloneIntPtr(p.numTurns)
	}
	out.UnattributedInput = cloneIntPtr(trustedInput)
	out.KnownUnattributedInput = cloneIntPtr(trustedInput)
	if !p.protocol {
		out.Coverage = CoverageUnknown
		return out
	}
	by := map[string]*categoryBuild{}
	var all fieldAcc
	var calls int64
	for _, c := range p.order {
		if c.category == "" || c.category == catShell {
			c.category = catOther
		}
		if calls == math.MaxInt64 {
			out.Overflow = true
			break
		}
		calls++
		b := by[c.category]
		if b == nil {
			b = &categoryBuild{}
			by[c.category] = b
		}
		b.calls++
		if c.bytesKnown && !c.bytesConflict && c.bytes != nil {
			b.bytes.observe(c.bytes, true)
			all.observe(c.bytes, true)
		} else {
			b.bytes.missing = true
			all.missing = true
		}
		if c.duration == nil || c.durationConflict {
			b.durMissing = true
		} else if !b.durOverflow {
			if *c.duration > math.MaxInt64-b.dur {
				b.durOverflow = true
			} else {
				b.dur += *c.duration
				b.durSet = true
			}
		}
	}
	out.ToolCalls = calls
	if all.overflow {
		out.Overflow = true
	}
	if !out.Overflow {
		out.ToolResultBytes = all.full()
		out.KnownResultBytes = cloneIntPtr(all.known)
	}
	repeated := repeatedSource(p.order)
	if len(by) > 0 {
		out.Categories = &ToolCategories{}
		for name, b := range by {
			st := &ToolCategoryStat{Calls: b.calls}
			if !out.Overflow && !b.bytes.overflow {
				st.KnownResultBytes = cloneIntPtr(b.bytes.known)
				st.ResultBytes = b.bytes.full()
			}
			if b.durSet && !b.durMissing && !b.durOverflow && !out.Overflow {
				st.DurationMS = cloneInt(b.dur)
			}
			if name == catSource {
				st.RepeatedBytes = repeated
			}
			switch name {
			case catSearch:
				out.Categories.Search = st
			case catSource:
				out.Categories.SourceRead = st
			case catDiff:
				out.Categories.Diff = st
			case catTest:
				out.Categories.Test = st
			case catBuild:
				out.Categories.Build = st
			case catWrite:
				out.Categories.WriteEdit = st
			case catWait:
				out.Categories.Wait = st
			default:
				out.Categories.Other = st
			}
		}
	}
	if calls > 0 && !out.Overflow {
		var other int64
		if out.Categories != nil && out.Categories.Other != nil {
			other = out.Categories.Other.Calls
		}
		out.UnclassifiedBPS = cloneInt(other * 10000 / calls)
	}
	out.streamCompleted = (p.sawTurn || p.sawEnd) && !p.inTurn && !p.openThread && !p.afterEnd && !p.truncated
	out.streamUnclosed = p.inTurn || p.openThread || p.afterEnd || p.truncated
	out.interrupted = p.inTurn || p.truncated || (calls == 0 && (p.openThread || (!p.sawTurn && !p.sawEnd)))
	if all.missing || out.Overflow || out.interrupted {
		out.Coverage = CoveragePartial
	} else {
		out.Coverage = CoverageComplete
	}
	return out
}

type categoryBuild struct {
	calls       int64
	bytes       fieldAcc
	dur         int64
	durSet      bool
	durMissing  bool
	durOverflow bool
}

func repeatedSource(calls []*callState) *int64 {
	seen := map[string]bool{}
	var sum int64
	var repeated bool
	versioned := 0
	unversioned := 0
	incomplete := false
	for _, c := range calls {
		if c.category != catSource {
			continue
		}
		if !c.hasVersion || c.versionConflict || c.rangeConflict {
			unversioned++
			continue
		}
		versioned++
		key := c.version + "\x00" + c.readRange
		if !seen[key] {
			seen[key] = true
			continue
		}
		if !c.bytesKnown || c.bytesConflict || c.bytes == nil {
			incomplete = true
			continue
		}
		if *c.bytes > math.MaxInt64-sum {
			incomplete = true
			continue
		}
		sum += *c.bytes
		repeated = true
	}
	if versioned == 0 || unversioned > 0 || incomplete {
		return nil
	}
	if !repeated {
		return cloneInt(0)
	}
	return cloneInt(sum)
}

func itemCategory(itemType string, item map[string]json.RawMessage) (string, string) {
	switch itemType {
	case "command_execution", "local_shell_call":
		return catShell, jsonString(item["command"])
	case "mcp_tool_call":
		cat := nameCategory(jsonString(item["tool"]))
		cmd := ""
		if cat == catShell {
			cmd = jsonString(item["command"])
			if cmd == "" {
				if args := item["arguments"]; len(args) > 0 && args[0] == '{' {
					var obj map[string]json.RawMessage
					if json.Unmarshal(args, &obj) == nil {
						cmd = jsonString(obj["command"])
					}
				}
			}
		}
		return cat, cmd
	default:
		return nameCategory(itemType), ""
	}
}

func codexBytes(itemType string, item map[string]json.RawMessage) (int64, bool) {
	switch itemType {
	case "file_change":
		raw, ok := item["changes"]
		if !ok {
			return 0, false
		}
		return measureDiffs(raw)
	case "command_execution", "local_shell_call":
		if n, ok := stringLen(item["aggregated_output"]); ok {
			return n, true
		}
		return stringLen(item["output"])
	default:
		if raw, ok := item["result"]; ok {
			return measureContent(raw)
		}
		if n, ok := stringLen(item["aggregated_output"]); ok {
			return n, true
		}
		return stringLen(item["output"])
	}
}

func nameCategory(name string) string {
	n := strings.Map(func(r rune) rune {
		if r == '_' || r == '-' {
			return -1
		}
		return r
	}, strings.ToLower(name))
	switch n {
	case "grep", "rg", "ripgrep", "glob", "search", "codesearch", "semanticsearch", "semsearch", "websearch",
		"greptoolcall", "globtoolcall", "semsearchtoolcall", "websearchtoolcall":
		return catSearch
	case "read", "readfile", "cat", "sourceread", "readtoolcall":
		return catSource
	case "diff", "gitdiff":
		return catDiff
	case "test", "runtest", "runtests", "pytest":
		return catTest
	case "build", "compile":
		return catBuild
	case "edit", "write", "strreplace", "applypatch", "filechange", "delete", "multiedit",
		"edittoolcall", "writetoolcall", "deletetoolcall", "strreplacetoolcall":
		return catWrite
	case "wait", "sleep", "await", "awaitshell", "awaittoolcall", "waittoolcall":
		return catWait
	case "bash", "shell", "sh", "zsh", "powershell", "exec", "command", "runterminalcmd",
		"commandexecution", "localshell", "localshellcall", "shelltoolcall", "bashtoolcall":
		return catShell
	default:
		return catOther
	}
}

func commandCategory(cmd string) string {
	best := catOther
	bestRank := 8
	for _, seg := range splitSegments(cmd) {
		cat := segmentCategory(seg)
		if r := categoryRank(cat); r < bestRank {
			best = cat
			bestRank = r
		}
	}
	return best
}

func categoryRank(cat string) int {
	switch cat {
	case catTest:
		return 0
	case catBuild:
		return 1
	case catDiff:
		return 2
	case catSearch:
		return 3
	case catSource:
		return 4
	case catWrite:
		return 5
	case catWait:
		return 6
	default:
		return 7
	}
}

func segmentCategory(seg string) string {
	args := strings.Fields(seg)
	i := 0
	for i < len(args) && looksLikeEnv(args[i]) {
		i++
	}
	for i < len(args) {
		name := baseCommand(args[i])
		switch name {
		case "sudo", "command", "exec", "time", "nice", "nohup":
			i++
			continue
		}
		return argvCategory(name, args[i:])
	}
	return catOther
}

func argvCategory(name string, args []string) string {
	switch name {
	case "rg", "grep", "ag", "ack", "fd", "find":
		return catSearch
	case "cat", "head", "tail", "less", "more", "bat", "nl":
		return catSource
	case "diff":
		return catDiff
	case "git":
		if len(args) > 1 {
			switch args[1] {
			case "grep":
				return catSearch
			case "diff":
				return catDiff
			case "show":
				return catSource
			}
		}
		return catOther
	case "go":
		if len(args) > 1 {
			switch args[1] {
			case "test":
				return catTest
			case "build":
				return catBuild
			}
		}
		return catOther
	case "npm", "pnpm", "yarn":
		if len(args) > 1 && (args[1] == "test" || (args[1] == "run" && len(args) > 2 && args[2] == "test")) {
			return catTest
		}
		if len(args) > 1 && (args[1] == "build" || (args[1] == "run" && len(args) > 2 && args[2] == "build")) {
			return catBuild
		}
		return catOther
	case "cargo":
		if len(args) > 1 && args[1] == "test" {
			return catTest
		}
		if len(args) > 1 && args[1] == "build" {
			return catBuild
		}
		return catOther
	case "pytest", "py.test", "jest", "vitest", "mocha", "gotestsum":
		return catTest
	case "make":
		if len(args) > 1 && args[1] == "test" {
			return catTest
		}
		if len(args) == 1 || (len(args) > 1 && (args[1] == "build" || args[1] == "all")) {
			return catBuild
		}
		return catOther
	case "tsc":
		return catBuild
	case "sleep", "wait":
		return catWait
	case "tee", "patch":
		return catWrite
	case "cardex":
		if len(args) > 1 && args[1] == "wait" {
			return catWait
		}
		return catOther
	default:
		return catOther
	}
}

func looksLikeEnv(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	return strings.IndexByte(s, '=') > 0
}

func baseCommand(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	return strings.TrimSuffix(strings.ToLower(p), ".exe")
}

func splitSegments(cmd string) []string {
	var segs []string
	var b strings.Builder
	var quote byte
	flush := func() {
		segs = append(segs, b.String())
		b.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			b.WriteByte(c)
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '&' && i+1 < len(cmd) && cmd[i+1] == '&' {
			flush()
			i++
			continue
		}
		if c == '|' && i+1 < len(cmd) && cmd[i+1] == '|' {
			flush()
			i++
			continue
		}
		if c == '|' || c == ';' || c == '\n' {
			flush()
			continue
		}
		b.WriteByte(c)
	}
	flush()
	return segs
}

func measureDiffs(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || raw[0] != '[' {
		return 0, false
	}
	var arr []map[string]json.RawMessage
	if json.Unmarshal(raw, &arr) != nil {
		return 0, false
	}
	var n int64
	for _, ch := range arr {
		found := false
		for _, key := range []string{"diff", "patch", "unified_diff"} {
			add, ok := stringLen(ch[key])
			if !ok {
				continue
			}
			if add > math.MaxInt64-n {
				return 0, false
			}
			n += add
			found = true
			break
		}
		if !found {
			return 0, false
		}
	}
	return n, true
}

func measureContent(raw json.RawMessage) (int64, bool) {
	return measureContentDepth(raw, 0)
}

func measureContentDepth(raw json.RawMessage, depth int) (int64, bool) {
	if depth > 8 || len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false
	}
	switch raw[0] {
	case '"':
		return stringLen(raw)
	case '[':
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) != nil {
			return 0, false
		}
		var n int64
		for _, el := range arr {
			add, ok := measureContentDepth(el, depth+1)
			if !ok {
				return 0, false
			}
			if add > math.MaxInt64-n {
				return 0, false
			}
			n += add
		}
		return n, true
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return 0, false
		}
		var n int64
		var any bool
		for _, key := range []string{"stdout", "stderr", "output", "aggregated_output", "text", "diff", "patch"} {
			add, ok := stringLen(obj[key])
			if !ok {
				continue
			}
			if add > math.MaxInt64-n {
				return 0, false
			}
			n += add
			any = true
		}
		if c, ok := obj["content"]; ok {
			add, ok := measureContentDepth(c, depth+1)
			if ok {
				if add > math.MaxInt64-n {
					return 0, false
				}
				n += add
				any = true
			}
		}
		if any {
			return n, true
		}
		for _, key := range []string{"success", "error", "result"} {
			if c, ok := obj[key]; ok {
				return measureContentDepth(c, depth+1)
			}
		}
		return 0, false
	default:
		return 0, false
	}
}

func stringLen(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return 0, false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return 0, false
	}
	return int64(len(s)), true
}

func jsonString(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func firstString(obj map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		if s := jsonString(obj[key]); s != "" {
			return s
		}
	}
	return ""
}

func jsonInt(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || raw[0] < '0' || raw[0] > '9' {
		return 0, false
	}
	var n int64
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	if strconv.FormatInt(n, 10) != string(raw) {
		return 0, false
	}
	return n, true
}

// scanTopLevel yields only top-level JSON objects. A nested object, a JSON
// array, and JSON inside a string are not events. This is the same boundary
// the usage receipt uses so model prose cannot mint a tool call. It reports
// whether a top-level JSON object was truncated or malformed.
func scanTopLevel(output []byte, fn func(map[string]json.RawMessage, []byte)) (truncated bool) {
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '[' && json.Valid(trimmed) {
		return false
	}
	if completeJSONObject(output) {
		var doc map[string]json.RawMessage
		if json.Unmarshal(trimmed, &doc) == nil {
			fn(doc, trimmed)
		}
		return false
	}
	i := 0
	n := len(output)
	allowLeadingSpace := true
	for i < n {
		for i < n && (output[i] == '\r' || output[i] == '\n') {
			i++
		}
		if i >= n {
			break
		}
		if allowLeadingSpace {
			for i < n && (output[i] == ' ' || output[i] == '\t') {
				i++
			}
			if i >= n {
				break
			}
		}
		if output[i] == '{' || output[i] == '[' {
			dec := json.NewDecoder(bytes.NewReader(output[i:]))
			var raw json.RawMessage
			if err := dec.Decode(&raw); err == nil {
				end := i + int(dec.InputOffset())
				if end >= n || output[end] == '\n' || output[end] == '\r' || output[end] == ' ' || output[end] == '\t' {
					if len(raw) > 0 && raw[0] == '{' {
						var doc map[string]json.RawMessage
						if json.Unmarshal(raw, &doc) == nil {
							fn(doc, raw)
						} else {
							truncated = true
						}
					}
					i = end
					allowLeadingSpace = true
					continue
				}
			}
			if output[i] == '{' {
				truncated = true
			}
		}
		nl := bytes.IndexByte(output[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
		allowLeadingSpace = false
	}
	return truncated
}

func completeJSONObject(output []byte) bool {
	trim := bytes.TrimSpace(output)
	if len(trim) == 0 || trim[0] != '{' || !bytes.Contains(trim, []byte("\n")) || !json.Valid(trim) {
		return false
	}
	var obj map[string]any
	return json.Unmarshal(trim, &obj) == nil && len(obj) > 0
}
