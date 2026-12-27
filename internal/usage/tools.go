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
		if t.mayHaveUncountedTests {
			out.mayHaveUncountedTests = true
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
	mayRunTests      bool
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
	id          string
	start       bool
	category    string
	mayRunTests bool
	bytes       *int64
	bytesKnown  bool
	duration    *int64
	hasVersion  bool
	version     string
	readRange   string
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
	cat, cmdStr, cmdArgv, hasCmd := itemCategory(itemType, item)
	var cls commandClass
	if cat == catShell {
		if hasCmd {
			cls = classifyShellCommand(cmdStr, cmdArgv)
		}
	} else {
		cls = commandClass{category: cat, mayRunTests: cat == catOther}
	}
	ev := toolEvent{
		id:          jsonString(item["id"]),
		start:       kind == "item.started",
		category:    cls.category,
		mayRunTests: cls.mayRunTests,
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
	var cls commandClass
	if cat == catShell {
		if cmdStr, cmdArgv, ok := extractCommand(args["command"]); ok {
			cls = classifyShellCommand(cmdStr, cmdArgv)
		}
	} else {
		cls = commandClass{category: cat, mayRunTests: cat == catOther}
	}
	ev := toolEvent{
		id:          firstString(doc, "call_id", "id"),
		start:       subtype == "started",
		category:    cls.category,
		mayRunTests: cls.mayRunTests,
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
		if cat == catShell {
			if cmdStr, cmdArgv, ok := extractCommand(input["command"]); ok {
				cls := classifyShellCommand(cmdStr, cmdArgv)
				ev.category = cls.category
				ev.mayRunTests = cls.mayRunTests
			}
		} else {
			ev.category = cat
			ev.mayRunTests = cat == catOther
		}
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
		ev.mayRunTests = true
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
		c = &callState{seq: len(p.order), category: ev.category, mayRunTests: ev.mayRunTests}
		p.order = append(p.order, c)
		p.pending[ev.category] = append(p.pending[ev.category], c)
	default:
		if ev.category != "" {
			if q := p.pending[ev.category]; len(q) > 0 {
				c = q[0]
				p.pending[ev.category] = q[1:]
			} else if q := p.pending[""]; len(q) > 0 {
				c = q[0]
				p.pending[""] = q[1:]
			}
		} else {
			c = p.popOldestPending()
		}
		if c == nil {
			c = &callState{seq: len(p.order), category: ev.category, mayRunTests: ev.mayRunTests}
			p.order = append(p.order, c)
		}
	}
	if ev.category != "" {
		if c.category == "" {
			c.category = ev.category
			c.mayRunTests = ev.mayRunTests
		} else if c.category != ev.category {
			c.category = catOther
			c.mayRunTests = true
		} else if ev.mayRunTests {
			c.mayRunTests = true
		}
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
	// A capture can be truncated before the first recognizable event.
	out.streamUnclosed = p.inTurn || p.openThread || p.afterEnd || p.truncated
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
			c.mayRunTests = true
		}
		if c.mayRunTests {
			out.mayHaveUncountedTests = true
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
	out.streamCompleted = (p.sawTurn || p.sawEnd) && !out.streamUnclosed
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

func itemCategory(itemType string, item map[string]json.RawMessage) (string, string, []string, bool) {
	switch itemType {
	case "command_execution", "local_shell_call":
		if cmdStr, argv, ok := extractCommand(item["command"]); ok {
			return catShell, cmdStr, argv, true
		}
		if act := item["action"]; len(act) > 0 && act[0] == '{' {
			var obj map[string]json.RawMessage
			if json.Unmarshal(act, &obj) == nil {
				if cmdStr, argv, ok := extractCommand(obj["command"]); ok {
					return catShell, cmdStr, argv, true
				}
			}
		}
		return catShell, "", nil, false
	case "mcp_tool_call":
		cat := nameCategory(jsonString(item["tool"]))
		if cat == catShell {
			if cmdStr, argv, ok := extractCommand(item["command"]); ok {
				return cat, cmdStr, argv, true
			}
			if args := item["arguments"]; len(args) > 0 && args[0] == '{' {
				var obj map[string]json.RawMessage
				if json.Unmarshal(args, &obj) == nil {
					if cmdStr, argv, ok := extractCommand(obj["command"]); ok {
						return cat, cmdStr, argv, true
					}
				}
			}
		}
		return cat, "", nil, false
	default:
		return nameCategory(itemType), "", nil, false
	}
}

func extractCommand(raw json.RawMessage) (string, []string, bool) {
	if len(raw) == 0 {
		return "", nil, false
	}
	switch raw[0] {
	case '"':
		s := jsonString(raw)
		if strings.TrimSpace(s) == "" {
			return "", nil, false
		}
		return s, nil, true
	case '[':
		var arr []string
		if json.Unmarshal(raw, &arr) != nil || len(arr) == 0 {
			return "", nil, false
		}
		for _, a := range arr {
			if strings.TrimSpace(a) != "" {
				return "", arr, true
			}
		}
		return "", nil, false
	default:
		return "", nil, false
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
	case "bash", "shell", "sh", "zsh", "powershell", "pwsh", "exec", "command", "runterminalcmd",
		"runcommand", "runshellcommand", "commandexecution", "localshell", "localshellcall", "shelltoolcall", "bashtoolcall":
		return catShell
	default:
		return catOther
	}
}

type commandClass struct {
	category    string
	mayRunTests bool
}

// AcceptanceCommand is the timing evidence from one executed summary entry.
// A nil duration distinguishes absent evidence from a measured zero.
type AcceptanceCommand struct {
	Command    string `json:"command"`
	DurationMS *int64 `json:"duration_ms"`
}

// AcceptanceDurations sums total and test time independently. When tests is
// nil, testUnknown distinguishes unmeasurable tests from a test-free list.
func AcceptanceDurations(commands []AcceptanceCommand) (total, tests *int64, testUnknown bool) {
	var all, test tokenSum
	for _, cmd := range commands {
		all.observe(cmd.DurationMS)
		cls := classifyCommandString(cmd.Command, 0)
		if cls.mayRunTests {
			test.observe(nil)
		} else if cls.category == catTest {
			test.observe(cmd.DurationMS)
		}
	}
	total, _ = all.values()
	tests, _ = test.values()
	return total, tests, test.observed && tests == nil
}

const maxShellUnwrapDepth = 6

func commandCategory(cmd string) string {
	return classifyCommandString(cmd, 0).category
}

func classifyShellCommand(cmdStr string, argv []string) commandClass {
	if len(argv) > 0 {
		return classifyArgv(argv, 0)
	}
	return classifyCommandString(cmdStr, 0)
}

type shellOp uint8

const (
	opNone shellOp = iota
	opSeq
	opAnd
	opOr
	opPipe
	opBg
)

type staticExit uint8

const (
	statusUnknown staticExit = iota
	statusAlwaysTrue
	statusAlwaysFalse
)

type shellSegment struct {
	text          string
	prevOp        shellOp
	nextOp        shellOp
	parenDepth    int
	minParenDepth int
}

type shellSplit struct {
	segments      []shellSegment
	hasPipe       bool
	hasBg         bool
	hasHeredocSub bool
}

type segmentInfo struct {
	controlFlow  bool
	hasCmdSub    bool
	staticStatus staticExit
}

func classifyCommandString(cmd string, depth int) commandClass {
	if depth > maxShellUnwrapDepth || strings.TrimSpace(cmd) == "" {
		return commandClass{category: catOther, mayRunTests: true}
	}
	split, ok := splitShellSegments(cmd)
	if !ok {
		return commandClass{category: catOther, mayRunTests: true}
	}
	best := catOther
	bestRank := 8
	mayRunTests := split.hasHeredocSub
	sawCommand := false
	sawTest := false
	allTest := true
	hasControlFlow := false
	listStatus := statusUnknown
	unreachableParenDepth := 0
	for _, seg := range split.segments {
		if unreachableParenDepth > 0 && seg.minParenDepth < unreachableParenDepth {
			unreachableParenDepth = 0
		}
		if seg.prevOp != opAnd && seg.prevOp != opOr {
			listStatus = statusUnknown
		}
		reachable := unreachableParenDepth == 0
		if reachable {
			if seg.prevOp == opAnd && listStatus == statusAlwaysFalse {
				reachable = false
			} else if seg.prevOp == opOr && listStatus == statusAlwaysTrue {
				reachable = false
			}
			if !reachable && seg.parenDepth > seg.minParenDepth {
				unreachableParenDepth = seg.minParenDepth + 1
			}
		}

		cls, info, empty := classifySegment(seg.text, depth)
		if empty {
			continue
		}
		sawCommand = true
		if info.controlFlow {
			hasControlFlow = true
		}
		if cls.category == catTest {
			sawTest = true
		} else {
			allTest = false
		}
		if cls.mayRunTests {
			mayRunTests = true
		}
		if !reachable {
			if cls.category == catTest || cls.mayRunTests {
				mayRunTests = true
			}
			continue
		}
		if r := categoryRank(cls.category); r < bestRank {
			best = cls.category
			bestRank = r
		}
		if seg.nextOp == opPipe || seg.prevOp == opPipe || info.controlFlow || info.hasCmdSub || split.hasHeredocSub {
			listStatus = statusUnknown
		} else {
			switch seg.prevOp {
			case opAnd:
				if listStatus == statusAlwaysTrue {
					listStatus = info.staticStatus
				} else if info.staticStatus == statusAlwaysFalse {
					listStatus = statusAlwaysFalse
				} else {
					listStatus = statusUnknown
				}
			case opOr:
				if listStatus == statusAlwaysFalse {
					listStatus = info.staticStatus
				} else if info.staticStatus == statusAlwaysTrue {
					listStatus = statusAlwaysTrue
				} else {
					listStatus = statusUnknown
				}
			default:
				listStatus = info.staticStatus
			}
		}
	}
	if !sawCommand {
		return commandClass{category: catOther, mayRunTests: split.hasHeredocSub}
	}
	// Only treat a shell call's duration as confirmed test time when every
	// segment is a confirmed test command without pipelines, backgrounding,
	// or control-flow constructs that can skip tests or mix non-test time.
	if sawTest && (!allTest || split.hasPipe || split.hasBg || hasControlFlow) {
		mayRunTests = true
	}
	return commandClass{category: best, mayRunTests: mayRunTests}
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

func classifySegment(seg string, depth int) (commandClass, segmentInfo, bool) {
	args, hasCmdSub, ok := tokenizeShell(seg)
	if !ok {
		return commandClass{category: catOther, mayRunTests: true}, segmentInfo{}, false
	}
	if len(args) == 0 {
		return commandClass{}, segmentInfo{}, true
	}
	cls, info := classifyArgvWithInfo(args, depth)
	info.hasCmdSub = hasCmdSub
	if hasCmdSub {
		cls.mayRunTests = true
		info.staticStatus = statusUnknown
	}
	return cls, info, false
}

func classifyArgv(args []string, depth int) commandClass {
	cls, _ := classifyArgvWithInfo(args, depth)
	return cls
}

func classifyArgvWithInfo(args []string, depth int) (commandClass, segmentInfo) {
	if depth > maxShellUnwrapDepth {
		return commandClass{category: catOther, mayRunTests: true}, segmentInfo{}
	}
	var info segmentInfo
	negations := 0
	i := 0
	for i < len(args) {
		switch args[i] {
		case "if", "then", "elif", "else", "do", "while", "until", "select", "function":
			info.controlFlow = true
			i++
			continue
		case "!":
			negations++
			i++
			continue
		case "{":
			i++
			continue
		case "fi", "done", "esac":
			info.controlFlow = true
			if i == len(args)-1 {
				return commandClass{category: catOther, mayRunTests: false}, info
			}
			i++
			continue
		case "}":
			if i == len(args)-1 {
				return commandClass{category: catOther, mayRunTests: false}, info
			}
			i++
			continue
		case "for", "case":
			info.controlFlow = true
			return commandClass{category: catOther, mayRunTests: false}, info
		}
		if looksLikeEnv(args[i]) {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return commandClass{category: catOther, mayRunTests: false}, info
	}
	cls := classifyCommandArgs(args[i:], depth)
	if !info.controlFlow && !isLocalPath(args[i]) {
		switch baseCommand(args[i]) {
		case "false":
			info.staticStatus = statusAlwaysFalse
		case "true", ":":
			info.staticStatus = statusAlwaysTrue
		}
		if negations%2 == 1 {
			switch info.staticStatus {
			case statusAlwaysFalse:
				info.staticStatus = statusAlwaysTrue
			case statusAlwaysTrue:
				info.staticStatus = statusAlwaysFalse
			}
		}
	}
	return cls, info
}

func classifyCommandArgs(args []string, depth int) commandClass {
	if depth > maxShellUnwrapDepth || len(args) == 0 {
		return commandClass{category: catOther, mayRunTests: true}
	}
	name := baseCommand(args[0])
	if isLocalPath(args[0]) && name != "gradlew" && name != "mvnw" {
		return commandClass{category: catOther, mayRunTests: true}
	}
	switch name {
	case "env":
		rest, hasInner, ok := unwrapEnv(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		if !hasInner {
			return commandClass{category: catOther, mayRunTests: false}
		}
		return classifyArgv(rest, depth+1)
	case "command":
		rest, queryOnly, ok := unwrapCommandBuiltin(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		if queryOnly {
			return commandClass{category: catOther, mayRunTests: false}
		}
		return classifyArgv(rest, depth+1)
	case "sudo":
		rest, ok := unwrapSudo(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyArgv(rest, depth+1)
	case "timeout":
		rest, ok := unwrapTimeout(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyArgv(rest, depth+1)
	case "time":
		rest, ok := unwrapSimpleFlags(args, map[string]bool{"-p": true, "-v": true}, nil)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyArgv(rest, depth+1)
	case "nice":
		rest, ok := unwrapNice(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyArgv(rest, depth+1)
	case "exec":
		rest, ok := unwrapSimpleFlags(args, map[string]bool{"-c": true, "-l": true}, map[string]bool{"-a": true})
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyArgv(rest, depth+1)
	case "nohup":
		if len(args) < 2 {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyArgv(args[1:], depth+1)
	case "stdbuf":
		rest, ok := unwrapStdbuf(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyArgv(rest, depth+1)
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "mksh", "fish":
		inner, ok := unwrapPosixShell(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyCommandString(inner, depth+1)
	case "cmd":
		inner, ok := unwrapCmdExe(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyCommandString(inner, depth+1)
	case "powershell", "pwsh":
		inner, ok := unwrapPowerShell(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyCommandString(inner, depth+1)
	case "npx":
		rest, ok := unwrapNpx(args)
		if !ok {
			return commandClass{category: catOther, mayRunTests: true}
		}
		return classifyArgv(rest, depth+1)
	case "uv":
		if len(args) > 2 && args[1] == "run" {
			if rest, ok := unwrapUVRun(args[2:]); ok {
				return classifyArgv(rest, depth+1)
			}
			return commandClass{category: catOther, mayRunTests: true}
		}
	case "poetry", "pipenv":
		if len(args) > 2 && args[1] == "run" {
			return classifyArgv(args[2:], depth+1)
		}
	case "bundle", "bundler":
		if len(args) > 2 && args[1] == "exec" {
			return classifyArgv(args[2:], depth+1)
		}
	case "pnpm", "yarn":
		if len(args) > 2 && args[1] == "exec" {
			return classifyArgv(args[2:], depth+1)
		}
	}
	return argvClass(name, args)
}

func unwrapEnv(args []string) ([]string, bool, bool) {
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if a == "-i" || a == "-0" || a == "-" || a == "--ignore-environment" || a == "--null" {
			i++
			continue
		}
		if a == "-u" || a == "-C" || a == "--unset" || a == "--chdir" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--unset=") || strings.HasPrefix(a, "--chdir=") {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false, false
		}
		break
	}
	for i < len(args) && looksLikeEnv(args[i]) {
		i++
	}
	if i >= len(args) {
		return nil, false, true
	}
	return args[i:], true, true
}

func unwrapCommandBuiltin(args []string) ([]string, bool, bool) {
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if a == "-v" || a == "-V" {
			return nil, true, true
		}
		if a == "-p" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false, false
		}
		break
	}
	if i >= len(args) {
		return nil, false, false
	}
	return args[i:], false, true
}

func unwrapSudo(args []string) ([]string, bool) {
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		switch a {
		case "-E", "-H", "-n", "-S", "-k", "-K", "-b", "-v", "-A", "-P":
			i++
			continue
		case "-u", "-g", "-C", "-D", "-h", "-p", "-r", "-t", "-T", "-U":
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false
		}
		break
	}
	for i < len(args) && looksLikeEnv(args[i]) {
		i++
	}
	if i >= len(args) {
		return nil, false
	}
	return args[i:], true
}

func unwrapTimeout(args []string) ([]string, bool) {
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		switch a {
		case "--preserve-status", "--foreground", "--verbose", "-v":
			i++
			continue
		case "-k", "-s", "--kill-after", "--signal":
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--kill-after=") || strings.HasPrefix(a, "--signal=") ||
			(len(a) > 2 && (strings.HasPrefix(a, "-k") || strings.HasPrefix(a, "-s"))) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false
		}
		break
	}
	// Consume duration argument.
	if i+1 >= len(args) {
		return nil, false
	}
	return args[i+1:], true
}

func unwrapSimpleFlags(args []string, boolFlags, valueFlags map[string]bool) ([]string, bool) {
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if boolFlags[a] {
			i++
			continue
		}
		if valueFlags[a] {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false
		}
		break
	}
	if i >= len(args) {
		return nil, false
	}
	return args[i:], true
}

func unwrapNice(args []string) ([]string, bool) {
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if a == "-n" || a == "--adjustment" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--adjustment=") || (len(a) > 2 && strings.HasPrefix(a, "-n")) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false
		}
		break
	}
	if i >= len(args) {
		return nil, false
	}
	return args[i:], true
}

func unwrapStdbuf(args []string) ([]string, bool) {
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if a == "-i" || a == "-o" || a == "-e" || a == "--input" || a == "--output" || a == "--error" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--input=") || strings.HasPrefix(a, "--output=") || strings.HasPrefix(a, "--error=") ||
			(len(a) > 2 && (strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "-o") || strings.HasPrefix(a, "-e"))) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false
		}
		break
	}
	if i >= len(args) {
		return nil, false
	}
	return args[i:], true
}

func unwrapPosixShell(args []string) (string, bool) {
	i := 1
	sawC := false
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if a == "-o" || a == "+o" {
			if a == "-o" && i+1 < len(args) && args[i+1] == "noexec" {
				return "", false
			}
			i += 2
			continue
		}
		if a == "--rcfile" || a == "--init-file" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--") {
			if a == "--noexec" {
				return "", false
			}
			if strings.HasPrefix(a, "--command=") {
				return strings.TrimPrefix(a, "--command="), true
			}
			if a == "--command" {
				sawC = true
			}
			i++
			continue
		}
		if len(a) >= 2 && (a[0] == '-' || a[0] == '+') {
			flags := a[1:]
			if a[0] == '-' && strings.ContainsRune(flags, 'n') {
				return "", false
			}
			if a[0] == '-' && strings.ContainsRune(flags, 'c') {
				sawC = true
			}
			i++
			if strings.ContainsRune(flags, 'o') {
				if a[0] == '-' && i < len(args) && args[i] == "noexec" {
					return "", false
				}
				i++
			}
			continue
		}
		break
	}
	if !sawC || i >= len(args) {
		return "", false
	}
	return args[i], true
}

func unwrapCmdExe(args []string) (string, bool) {
	i := 1
	for i < len(args) {
		low := strings.ToLower(args[i])
		if low == "/c" || low == "/k" {
			if i+1 >= len(args) {
				return "", false
			}
			if i+2 == len(args) {
				return args[i+1], true
			}
			return strings.Join(args[i+1:], " "), true
		}
		if strings.HasPrefix(low, "/") {
			i++
			continue
		}
		return "", false
	}
	return "", false
}

func unwrapPowerShell(args []string) (string, bool) {
	i := 1
	for i < len(args) {
		low := strings.ToLower(args[i])
		switch low {
		case "-c", "-command", "/c", "/command":
			if i+1 >= len(args) {
				return "", false
			}
			if i+2 == len(args) {
				return args[i+1], true
			}
			return strings.Join(args[i+1:], " "), true
		case "-noprofile", "-nop", "-noninteractive", "-noni", "-nologo", "-nol", "-sta", "-mta", "-noexit":
			i++
			continue
		case "-executionpolicy", "-ep", "-windowstyle", "-w", "-inputformat", "-outputformat", "-workingdirectory", "-wd":
			i += 2
			continue
		}
		return "", false
	}
	return "", false
}

func unwrapNpx(args []string) ([]string, bool) {
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		switch a {
		case "-y", "--yes", "--no", "--no-install", "-q", "--quiet", "--prefer-offline", "--offline":
			i++
			continue
		case "-p", "--package", "-c", "--call":
			if a == "-c" || a == "--call" {
				return nil, false
			}
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--package=") {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false
		}
		break
	}
	if i >= len(args) {
		return nil, false
	}
	return args[i:], true
}

func unwrapUVRun(args []string) ([]string, bool) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		switch a {
		case "--no-sync", "--frozen", "--locked", "--all-extras", "--no-dev", "--isolated", "--quiet", "-q":
			i++
			continue
		case "--with", "--with-editable", "--python", "-p", "--group", "--extra", "--directory", "-C", "--project":
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--with=") || strings.HasPrefix(a, "--python=") ||
			strings.HasPrefix(a, "--group=") || strings.HasPrefix(a, "--extra=") ||
			strings.HasPrefix(a, "--directory=") || strings.HasPrefix(a, "--project=") {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			return nil, false
		}
		break
	}
	if i >= len(args) {
		return nil, false
	}
	return args[i:], true
}

func argvClass(name string, args []string) commandClass {
	switch name {
	case "rg", "grep", "ag", "ack", "fd":
		return commandClass{category: catSearch}
	case "find":
		for _, a := range args[1:] {
			if a == "-exec" || a == "-execdir" || a == "-ok" || a == "-okdir" {
				return commandClass{category: catSearch, mayRunTests: true}
			}
		}
		return commandClass{category: catSearch}
	case "cat", "head", "tail", "less", "more", "bat", "nl":
		return commandClass{category: catSource}
	case "diff":
		return commandClass{category: catDiff}
	case "git":
		sub := gitSubcommand(args[1:])
		switch sub {
		case "grep":
			return commandClass{category: catSearch}
		case "diff":
			return commandClass{category: catDiff}
		case "show":
			return commandClass{category: catSource}
		case "status", "log", "branch", "rev-parse", "ls-files", "ls-tree", "cat-file",
			"blame", "shortlog", "describe", "tag", "remote", "config", "add", "rm", "mv",
			"restore", "reset", "checkout", "switch", "stash", "fetch", "pull", "push",
			"merge", "rebase", "cherry-pick", "commit", "format-patch", "apply", "am",
			"worktree", "clean", "check-ignore", "merge-base", "rev-list", "symbolic-ref",
			"for-each-ref", "reflog", "init", "clone", "submodule", "version", "--version", "help":
			return commandClass{category: catOther}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "go":
		sub, flags := goSubcommand(args[1:])
		switch sub {
		case "test":
			if goTestCompileOnly(flags) {
				return commandClass{category: catBuild}
			}
			return commandClass{category: catTest}
		case "build":
			return commandClass{category: catBuild}
		case "vet", "fmt", "list", "doc", "mod", "env", "version", "work", "get", "install", "clean", "fix", "help":
			return commandClass{category: catOther}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "npm", "pnpm", "yarn", "bun":
		return jsPkgManagerClass(args[1:])
	case "cargo":
		sub := cargoSubcommand(args[1:])
		switch sub {
		case "test", "nextest":
			return commandClass{category: catTest}
		case "build":
			return commandClass{category: catBuild}
		case "check", "clippy", "fmt", "metadata", "tree", "fetch", "update", "doc", "clean", "version", "--version", "-V":
			return commandClass{category: catOther}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "deno":
		if len(args) > 1 {
			switch args[1] {
			case "test":
				return commandClass{category: catTest}
			case "check", "fmt", "lint", "info", "doc", "--version", "-V":
				return commandClass{category: catOther}
			}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "dotnet":
		if len(args) > 1 {
			switch args[1] {
			case "test":
				return commandClass{category: catTest}
			case "build":
				return commandClass{category: catBuild}
			case "restore", "clean", "format", "--version", "--info":
				return commandClass{category: catOther}
			}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "swift", "flutter", "dart":
		if len(args) > 1 {
			switch args[1] {
			case "test":
				return commandClass{category: catTest}
			case "build":
				return commandClass{category: catBuild}
			case "analyze", "format", "pub", "--version":
				return commandClass{category: catOther}
			}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "mix":
		if len(args) > 1 {
			switch args[1] {
			case "test":
				return commandClass{category: catTest}
			case "compile":
				return commandClass{category: catBuild}
			}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "zig":
		if len(args) > 1 && args[1] == "build" {
			for _, a := range args[2:] {
				if a == "test" {
					return commandClass{category: catTest}
				}
			}
			return commandClass{category: catBuild}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "bazel", "bazelisk", "buck", "buck2":
		if len(args) > 1 {
			switch args[1] {
			case "test":
				return commandClass{category: catTest}
			case "build":
				return commandClass{category: catBuild}
			case "query", "cquery", "aquery", "info", "version":
				return commandClass{category: catOther}
			}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "mvn", "mvnw", "gradle", "gradlew":
		return jvmBuildToolClass(args[1:])
	case "pytest", "py.test":
		return pytestClass(args[1:])
	case "jest", "vitest", "mocha", "gotestsum", "ctest", "rspec", "phpunit",
		"ava", "nosetests", "nose2", "bats", "shunit2", "prove":
		return commandClass{category: catTest}
	case "playwright", "cypress":
		if len(args) > 1 && (args[1] == "test" || args[1] == "run") {
			return commandClass{category: catTest}
		}
		if len(args) > 1 && (args[1] == "install" || args[1] == "--version") {
			return commandClass{category: catOther}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "python", "python3", "python2", "py":
		return pythonClass(args[1:])
	case "make", "gmake":
		return makeClass(args[1:])
	case "tsc":
		return commandClass{category: catBuild}
	case "sleep", "wait":
		return commandClass{category: catWait}
	case "tee", "patch":
		return commandClass{category: catWrite}
	case "cardex":
		if len(args) > 1 && args[1] == "wait" {
			return commandClass{category: catWait}
		}
		return commandClass{category: catOther}
	case "test":
		if args[0] == "test" || args[0] == "/bin/test" || args[0] == "/usr/bin/test" {
			return commandClass{category: catOther}
		}
		return commandClass{category: catOther, mayRunTests: true}
	case "cd", "pwd", "ls", "dir", "tree", "echo", "printf", "true", "false", ":",
		"mkdir", "rmdir", "rm", "cp", "mv", "touch", "chmod", "chown", "ln",
		"wc", "sort", "uniq", "cut", "tr", "sed", "jq", "yq", "cmp", "comm", "join", "paste",
		"fold", "column", "rev", "tac", "seq", "basename", "dirname", "realpath", "readlink",
		"stat", "file", "du", "df", "mktemp", "date", "uname", "whoami", "id", "which", "whereis",
		"type", "ps", "pgrep", "kill", "pkill", "printenv", "export", "unset", "set", "readonly",
		"local", "declare", "typeset", "[", "[[", "shift", "return", "exit", "break",
		"continue", "umask", "ulimit", "clear", "gofmt", "goimports", "staticcheck",
		"golangci-lint", "eslint", "prettier", "ruff", "flake8", "mypy", "black", "rustfmt",
		"shasum", "sha256sum", "md5sum", "base64", "tar", "zip", "unzip", "gzip", "gunzip",
		"curl", "wget", "gh":
		return commandClass{category: catOther}
	default:
		return commandClass{category: catOther, mayRunTests: true}
	}
}

func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix":
			i++
			continue
		case "-p", "--paginate", "-P", "--no-pager", "--bare", "--no-replace-objects",
			"--literal-pathspecs", "--glob-pathspecs", "--noglob-pathspecs", "--icase-pathspecs",
			"--no-optional-locks":
			continue
		}
		if strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree=") ||
			strings.HasPrefix(a, "--namespace=") || strings.HasPrefix(a, "-C") && len(a) > 2 {
			continue
		}
		return a
	}
	return ""
}

func goSubcommand(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-C" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-C=") {
			continue
		}
		return a, args[i+1:]
	}
	return "", nil
}

func goTestCompileOnly(args []string) bool {
	compile := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-args" || arg == "--args" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		flag, value, hasValue := strings.Cut(arg, "=")
		flag = strings.TrimPrefix(strings.TrimPrefix(flag, "-"), "-")
		if flag == "c" {
			if !hasValue {
				compile = true
			} else if v, err := strconv.ParseBool(value); err == nil {
				compile = v
			}
		} else if !hasValue {
			switch strings.TrimPrefix(flag, "test.") {
			case "run", "skip", "bench", "fuzz", "o", "exec", "tags", "gcflags", "ldflags":
				i++
			}
		}
	}
	return compile
}

func pytestClass(args []string) commandClass {
	for _, arg := range args {
		switch arg {
		case "--":
			return commandClass{category: catTest}
		case "--collect-only", "--collectonly", "--co":
			return commandClass{category: catOther}
		}
	}
	return commandClass{category: catTest}
}

func cargoSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "+") {
			continue
		}
		return a
	}
	return ""
}

func jsPkgManagerClass(args []string) commandClass {
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "--prefix", "-C", "--dir", "--cwd", "--workspace", "-w", "--filter", "-F":
			i += 2
			continue
		case "--silent", "-s", "--workspaces", "-r":
			i++
			continue
		}
		if strings.HasPrefix(a, "--prefix=") || strings.HasPrefix(a, "--dir=") ||
			strings.HasPrefix(a, "--cwd=") || strings.HasPrefix(a, "--workspace=") ||
			strings.HasPrefix(a, "--filter=") {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return commandClass{category: catOther, mayRunTests: true}
	}
	sub := args[i]
	if sub == "test" || sub == "t" || isTestScriptName(sub) {
		return commandClass{category: catTest}
	}
	if sub == "run" && i+1 < len(args) {
		script := args[i+1]
		if isTestScriptName(script) {
			return commandClass{category: catTest}
		}
		if script == "build" {
			return commandClass{category: catBuild}
		}
		return commandClass{category: catOther, mayRunTests: true}
	}
	if sub == "build" {
		return commandClass{category: catBuild}
	}
	switch sub {
	case "install", "i", "ci", "add", "remove", "rm", "uninstall", "ls", "list", "info", "view",
		"outdated", "audit", "why", "pack", "version", "--version", "-v":
		return commandClass{category: catOther}
	}
	return commandClass{category: catOther, mayRunTests: true}
}

func isTestScriptName(s string) bool {
	return s == "test" || strings.HasPrefix(s, "test:") || strings.HasPrefix(s, "test-") || strings.HasPrefix(s, "test_")
}

func jvmBuildToolClass(args []string) commandClass {
	sawBuild := false
	for _, a := range args {
		if strings.HasPrefix(a, "-") || looksLikeEnv(a) {
			continue
		}
		if a == "test" || strings.HasSuffix(a, ":test") {
			return commandClass{category: catTest}
		}
		switch a {
		case "compile", "build", "assemble", "classes", "testClasses", "package":
			sawBuild = true
		default:
			return commandClass{category: catOther, mayRunTests: true}
		}
	}
	if sawBuild {
		return commandClass{category: catBuild}
	}
	return commandClass{category: catOther, mayRunTests: true}
}

func pythonClass(args []string) commandClass {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-V" || a == "--version" {
			return commandClass{category: catOther}
		}
		if a == "-m" {
			if i+1 >= len(args) {
				return commandClass{category: catOther, mayRunTests: true}
			}
			switch args[i+1] {
			case "pytest":
				return pytestClass(args[i+2:])
			case "unittest", "nose", "nose2", "doctest":
				return commandClass{category: catTest}
			case "json.tool", "compileall", "py_compile", "pip", "venv":
				return commandClass{category: catOther}
			default:
				return commandClass{category: catOther, mayRunTests: true}
			}
		}
		switch a {
		case "-u", "-B", "-O", "-OO", "-s", "-E", "-I", "-S", "-q", "-v":
			i++
			continue
		case "-W", "-X":
			i += 2
			continue
		}
		break
	}
	return commandClass{category: catOther, mayRunTests: true}
}

func makeClass(args []string) commandClass {
	var targets []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-C" || a == "-f" || a == "-I" || a == "-o" || a == "-W" || a == "--directory" || a == "--file" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") || looksLikeEnv(a) {
			continue
		}
		targets = append(targets, a)
	}
	if len(targets) == 0 {
		return commandClass{category: catBuild, mayRunTests: true}
	}
	allBuild := true
	sawAll := false
	for _, t := range targets {
		if isTestScriptName(t) {
			return commandClass{category: catTest}
		}
		if t == "all" {
			sawAll = true
		} else if t != "build" {
			allBuild = false
		}
	}
	if allBuild {
		return commandClass{category: catBuild, mayRunTests: sawAll}
	}
	return commandClass{category: catOther, mayRunTests: true}
}

func looksLikeEnv(s string) bool {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
				return false
			}
		} else if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func baseCommand(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	return strings.TrimSuffix(strings.ToLower(p), ".exe")
}

func isLocalPath(p string) bool {
	if p == "" {
		return false
	}
	norm := strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return false
	}
	if len(norm) >= 2 && norm[1] == ':' && ((norm[0] >= 'a' && norm[0] <= 'z') || (norm[0] >= 'A' && norm[0] <= 'Z')) {
		return false
	}
	return strings.Contains(norm, "/")
}

func isShellSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

type pendingHeredoc struct {
	delim     string
	quoted    bool
	stripTabs bool
}

func splitShellSegments(cmd string) (shellSplit, bool) {
	var out shellSplit
	var b strings.Builder
	var quote byte
	cmdSubDepth := 0
	var cmdSubQuote byte
	inBacktick := false
	parenDepth := 0
	segStartParenDepth := 0
	minParenDepth := 0
	prevOp := opNone
	var pending []pendingHeredoc

	flush := func(nextOp shellOp) {
		text := strings.TrimSpace(b.String())
		b.Reset()
		if text != "" {
			out.segments = append(out.segments, shellSegment{
				text:          text,
				prevOp:        prevOp,
				nextOp:        nextOp,
				parenDepth:    segStartParenDepth,
				minParenDepth: minParenDepth,
			})
			prevOp = nextOp
			minParenDepth = parenDepth
		} else if nextOp != opNone {
			if prevOp == opNone || nextOp != opSeq {
				prevOp = nextOp
			}
		}
		segStartParenDepth = parenDepth
	}

	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			b.WriteByte(c)
			continue
		}
		if quote == '"' {
			if c == '\\' && i+1 < len(cmd) {
				b.WriteByte(c)
				i++
				b.WriteByte(cmd[i])
				continue
			}
			if c == '"' {
				quote = 0
			}
			b.WriteByte(c)
			continue
		}
		if inBacktick {
			if c == '\\' {
				if i+1 >= len(cmd) {
					return shellSplit{}, false
				}
				b.WriteByte(c)
				i++
				b.WriteByte(cmd[i])
				continue
			}
			if c == '`' {
				inBacktick = false
			}
			b.WriteByte(c)
			continue
		}
		if cmdSubDepth > 0 {
			if cmdSubQuote == '\'' {
				if c == '\'' {
					cmdSubQuote = 0
				}
				b.WriteByte(c)
				continue
			}
			if cmdSubQuote == '"' {
				if c == '\\' && i+1 < len(cmd) {
					b.WriteByte(c)
					i++
					b.WriteByte(cmd[i])
					continue
				}
				if c == '"' {
					cmdSubQuote = 0
				}
				b.WriteByte(c)
				continue
			}
			if c == '\\' {
				if i+1 >= len(cmd) {
					return shellSplit{}, false
				}
				b.WriteByte(c)
				i++
				b.WriteByte(cmd[i])
				continue
			}
			if c == '\'' || c == '"' {
				cmdSubQuote = c
				b.WriteByte(c)
				continue
			}
			if c == '(' {
				cmdSubDepth++
			} else if c == ')' {
				cmdSubDepth--
			}
			b.WriteByte(c)
			continue
		}
		if c == '\\' {
			if i+1 >= len(cmd) {
				return shellSplit{}, false
			}
			if cmd[i+1] == '\n' {
				i++
				continue
			}
			if cmd[i+1] == '\r' && i+2 < len(cmd) && cmd[i+2] == '\n' {
				i += 2
				continue
			}
			b.WriteByte(c)
			i++
			b.WriteByte(cmd[i])
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			b.WriteByte(c)
			continue
		}
		if c == '`' {
			inBacktick = true
			b.WriteByte(c)
			continue
		}
		if (c == '$' || c == '<' || c == '>') && i+1 < len(cmd) && cmd[i+1] == '(' {
			cmdSubDepth++
			b.WriteByte(c)
			i++
			b.WriteByte(cmd[i])
			continue
		}
		if c == '<' && i+1 < len(cmd) && cmd[i+1] == '<' {
			if i+2 < len(cmd) && cmd[i+2] == '<' {
				b.WriteString("<<<")
				i += 2
				continue
			}
			hd, nextIdx, ok := parseHeredocOperator(cmd, i, &b)
			if !ok {
				return shellSplit{}, false
			}
			pending = append(pending, hd)
			i = nextIdx - 1
			continue
		}
		if c == '#' && (b.Len() == 0 || isShellSpace(cmd[i-1])) {
			for i+1 < len(cmd) && cmd[i+1] != '\n' {
				i++
			}
			continue
		}
		if c == '&' && i+1 < len(cmd) && cmd[i+1] == '&' {
			flush(opAnd)
			i++
			continue
		}
		if c == '|' && i+1 < len(cmd) && cmd[i+1] == '|' {
			flush(opOr)
			i++
			continue
		}
		if c == '|' && i+1 < len(cmd) && cmd[i+1] == '&' {
			out.hasPipe = true
			flush(opPipe)
			i++
			continue
		}
		if c == '|' {
			out.hasPipe = true
			flush(opPipe)
			continue
		}
		if c == ';' {
			flush(opSeq)
			continue
		}
		if c == '\n' {
			flush(opSeq)
			if len(pending) > 0 {
				nextIdx, hasSub, ok := consumeHeredocs(cmd, i+1, pending)
				if !ok {
					return shellSplit{}, false
				}
				if hasSub {
					out.hasHeredocSub = true
				}
				pending = pending[:0]
				i = nextIdx - 1
			}
			continue
		}
		if c == '&' {
			prev := byte(0)
			if i > 0 {
				prev = cmd[i-1]
			}
			next := byte(0)
			if i+1 < len(cmd) {
				next = cmd[i+1]
			}
			if prev == '>' || prev == '<' || next == '>' {
				b.WriteByte(c)
				continue
			}
			out.hasBg = true
			flush(opBg)
			continue
		}
		if c == '(' && (i == 0 || (cmd[i-1] != '$' && cmd[i-1] != '=')) {
			flush(opNone)
			parenDepth++
			segStartParenDepth = parenDepth
			continue
		}
		if c == ')' {
			flush(opNone)
			if parenDepth > 0 {
				parenDepth--
			}
			if parenDepth < minParenDepth {
				minParenDepth = parenDepth
			}
			segStartParenDepth = parenDepth
			continue
		}
		b.WriteByte(c)
	}
	if quote != 0 || cmdSubDepth != 0 || cmdSubQuote != 0 || inBacktick || parenDepth != 0 || len(pending) > 0 {
		return shellSplit{}, false
	}
	flush(opNone)
	return out, true
}

func parseHeredocOperator(cmd string, start int, b *strings.Builder) (pendingHeredoc, int, bool) {
	b.WriteString("<<")
	j := start + 2
	stripTabs := false
	if j < len(cmd) && cmd[j] == '-' {
		stripTabs = true
		b.WriteByte('-')
		j++
	}
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		b.WriteByte(cmd[j])
		j++
	}
	var delim strings.Builder
	quoted := false
	sawWord := false
	for j < len(cmd) {
		ch := cmd[j]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
			ch == ';' || ch == '&' || ch == '|' || ch == '<' || ch == '>' || ch == '(' || ch == ')' {
			break
		}
		sawWord = true
		switch ch {
		case '\'':
			quoted = true
			b.WriteByte(ch)
			j++
			closed := false
			for j < len(cmd) {
				b.WriteByte(cmd[j])
				if cmd[j] == '\'' {
					j++
					closed = true
					break
				}
				delim.WriteByte(cmd[j])
				j++
			}
			if !closed {
				return pendingHeredoc{}, 0, false
			}
		case '"':
			quoted = true
			b.WriteByte(ch)
			j++
			closed := false
			for j < len(cmd) {
				if cmd[j] == '\\' && j+1 < len(cmd) {
					next := cmd[j+1]
					if next == '"' || next == '\\' || next == '$' || next == '`' {
						b.WriteByte('\\')
						b.WriteByte(next)
						delim.WriteByte(next)
						j += 2
						continue
					}
					if next == '\n' {
						j += 2
						continue
					}
				}
				b.WriteByte(cmd[j])
				if cmd[j] == '"' {
					j++
					closed = true
					break
				}
				delim.WriteByte(cmd[j])
				j++
			}
			if !closed {
				return pendingHeredoc{}, 0, false
			}
		case '\\':
			if j+1 >= len(cmd) {
				return pendingHeredoc{}, 0, false
			}
			if cmd[j+1] == '\n' {
				j += 2
				continue
			}
			quoted = true
			b.WriteByte('\\')
			b.WriteByte(cmd[j+1])
			delim.WriteByte(cmd[j+1])
			j += 2
		default:
			b.WriteByte(ch)
			delim.WriteByte(ch)
			j++
		}
	}
	if !sawWord {
		return pendingHeredoc{}, 0, false
	}
	return pendingHeredoc{delim: delim.String(), quoted: quoted, stripTabs: stripTabs}, j, true
}

func consumeHeredocs(cmd string, pos int, pending []pendingHeredoc) (int, bool, bool) {
	hasSub := false
	for _, hd := range pending {
		found := false
		var unquotedBody strings.Builder
		for pos < len(cmd) {
			nl := strings.IndexByte(cmd[pos:], '\n')
			var line string
			var nextPos int
			if nl < 0 {
				line = cmd[pos:]
				nextPos = len(cmd)
			} else {
				line = cmd[pos : pos+nl]
				nextPos = pos + nl + 1
			}
			line = strings.TrimSuffix(line, "\r")
			cmp := line
			if hd.stripTabs {
				cmp = strings.TrimLeft(cmp, "\t")
			}
			pos = nextPos
			if cmp == hd.delim {
				found = true
				break
			}
			if !hd.quoted {
				unquotedBody.WriteString(line)
				unquotedBody.WriteByte('\n')
			}
		}
		if !found {
			return 0, false, false
		}
		if !hd.quoted && heredocHasCmdSub(unquotedBody.String()) {
			hasSub = true
		}
	}
	return pos, hasSub, true
}

func heredocHasCmdSub(body string) bool {
	// Strip unescaped backslash-newline continuations before scanning for
	// command substitution (`$(...)` or backticks).
	var cleaned strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' && i+1 < len(body) {
			next := body[i+1]
			if next == '\n' {
				i++
				continue
			}
			if next == '$' || next == '`' || next == '\\' {
				i++
				continue
			}
		}
		cleaned.WriteByte(body[i])
	}
	s := cleaned.String()
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			return true
		}
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '(' {
			return true
		}
	}
	return false
}

func tokenizeShell(seg string) ([]string, bool, bool) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	hasCmdSub := false
	var quote byte
	cmdSubDepth := 0
	inBacktick := false
	flush := func() {
		if inToken {
			tokens = append(tokens, cur.String())
			cur.Reset()
			inToken = false
		}
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if quote == '"' {
			if c == '\\' && i+1 < len(seg) {
				next := seg[i+1]
				switch next {
				case '"', '\\', '$', '`':
					cur.WriteByte(next)
					i++
					continue
				case '\n':
					i++
					continue
				}
			}
			if c == '"' {
				quote = 0
				continue
			}
			if c == '`' || (c == '$' && i+1 < len(seg) && seg[i+1] == '(') {
				hasCmdSub = true
			}
			cur.WriteByte(c)
			continue
		}
		if inBacktick {
			if c == '\\' && i+1 < len(seg) {
				cur.WriteByte(c)
				i++
				cur.WriteByte(seg[i])
				continue
			}
			if c == '`' {
				inBacktick = false
			}
			cur.WriteByte(c)
			continue
		}
		if cmdSubDepth > 0 {
			if c == '\'' || c == '"' {
				quote = c
				cur.WriteByte(c)
				continue
			}
			if c == '\\' && i+1 < len(seg) {
				cur.WriteByte(c)
				i++
				cur.WriteByte(seg[i])
				continue
			}
			if c == '(' {
				cmdSubDepth++
			} else if c == ')' {
				cmdSubDepth--
			}
			cur.WriteByte(c)
			continue
		}
		if isShellSpace(c) {
			flush()
			continue
		}
		if c == '#' && !inToken {
			break
		}
		inToken = true
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '\\' {
			if i+1 >= len(seg) {
				return nil, false, false
			}
			i++
			cur.WriteByte(seg[i])
			continue
		}
		if c == '`' {
			hasCmdSub = true
			inBacktick = true
			cur.WriteByte(c)
			continue
		}
		if (c == '$' || c == '<' || c == '>') && i+1 < len(seg) && seg[i+1] == '(' {
			hasCmdSub = true
			cmdSubDepth = 1
			cur.WriteByte(c)
			i++
			cur.WriteByte(seg[i])
			continue
		}
		cur.WriteByte(c)
	}
	if quote != 0 || cmdSubDepth != 0 || inBacktick {
		return nil, false, false
	}
	flush()
	return tokens, hasCmdSub, true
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
