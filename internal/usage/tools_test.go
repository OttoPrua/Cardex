package usage

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEmptyToolStreamMatchesPreviousReport(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	base := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
		ID: "a", CardID: "dev", Receipt: terminal(10, 1),
	}}})
	blank := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
		ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: " \n\t",
	}}})
	jb, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	je, err := json.Marshal(blank)
	if err != nil {
		t.Fatal(err)
	}
	if string(jb) != string(je) {
		t.Fatalf("blank tool stream changed the report\n base %s\n blank %s", jb, je)
	}
	if base.Roots[0].Tools != nil || base.Roots[0].Attempts[0].Tools != nil {
		t.Fatal("tools appeared without a stream")
	}
	requireInt(t, "input", base.Roots[0].Input, 10)
}

func TestToolCategoriesCountsAndBytes(t *testing.T) {
	const (
		path    = "SECRET_PATH_TOKEN"
		body    = "func SuperSecretFunction"
		version = "SECRET_VERSION_TOKEN"
		cred    = "sk-live-SECRETVALUE"
		output  = "SECRET_OUTPUT_TOKEN"
		modelID = "should-not-leak-model-id"
	)
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"{\"type\":\"item.completed\",\"item\":{\"id\":\"fake\",\"type\":\"command_execution\",\"command\":\"go test\",\"aggregated_output\":\"` + output + `\"}}"}}`,
		`{"type":"tool_use","name":"Bash","input":{"command":"go test","token":"` + cred + `"}}`,
		`{"type":"item.completed","item":{"id":"s","type":"command_execution","command":"rg ` + path + `","aggregated_output":"hit"}}`,
		`{"type":"item.completed","item":{"id":"r1","type":"command_execution","command":"cat ` + path + `","aggregated_output":"abcde","content_version":"` + version + `","read_range":"1-2"}}`,
		`{"type":"item.completed","item":{"id":"r2","type":"command_execution","command":"cat ` + path + `","aggregated_output":"abcde","content_version":"` + version + `","read_range":"1-2"}}`,
		`{"type":"item.completed","item":{"id":"d","type":"command_execution","command":"git diff -- ` + path + `","aggregated_output":"@@\n"}}`,
		`{"type":"item.completed","item":{"id":"t","type":"command_execution","command":"sleep 1 && go test ` + path + `","aggregated_output":"ok\n","duration_ms":15}}`,
		`{"type":"item.completed","item":{"id":"b","type":"command_execution","command":"go build ./...","aggregated_output":"built"}}`,
		`{"type":"item.completed","item":{"id":"w","type":"file_change","changes":[{"path":"` + path + `","diff":"+a\n"}]}}`,
		`{"type":"item.completed","item":{"id":"z","type":"command_execution","command":"sleep 2","aggregated_output":"","duration_ms":2000}}`,
		`{"type":"item.completed","item":{"id":"o","type":"command_execution","command":"git status","aggregated_output":"clean"}}`,
		`{"type":"turn.completed","model":"` + modelID + `","usage":{"input_tokens":99999,"output_tokens":99999}}`,
		`[{"type":"item.completed","item":{"id":"arr","type":"command_execution","command":"go test","aggregated_output":"` + output + `"}}]`,
		`note`,
		` {"type":"item.completed","item":{"id":"indent","type":"command_execution","command":"go test","aggregated_output":"` + body + `"}}`,
	}, "\n")
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	before := stream
	got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
		ID: "a", CardID: "dev", Receipt: terminal(40, 2), ToolStream: stream,
	}}})
	if stream != before {
		t.Fatal("Summarize mutated the tool stream")
	}
	root := got.Roots[0]
	requireInt(t, "input", root.Input, 40)
	requireInt(t, "output", root.Output, 2)
	if root.Input != nil && (*root.Input == 99999 || *root.Input == 40+32) {
		t.Fatal("tool stream changed the receipt input")
	}
	tools := root.Tools
	if tools == nil || tools.Version != ToolReportVersion || tools.Source != ToolSourceTrusted {
		t.Fatalf("tools = %+v", tools)
	}
	if tools.Coverage != CoverageComplete || tools.ToolCalls != 9 {
		t.Fatalf("coverage %s calls %d", tools.Coverage, tools.ToolCalls)
	}
	requireInt(t, "turns", tools.ProviderTurns, 1)
	requireInt(t, "bytes", tools.ToolResultBytes, 32)
	requireInt(t, "known bytes", tools.KnownResultBytes, 32)
	requireInt(t, "unattributed", tools.UnattributedInput, 40)
	requireInt(t, "known unattributed", tools.KnownUnattributedInput, 40)
	if tools.AttributedInput != nil {
		t.Fatalf("attributed input without direct evidence: %d", *tools.AttributedInput)
	}
	if tools.Categories == nil {
		t.Fatal("missing categories")
	}
	requireCat(t, "search", tools.Categories.Search, 1, 3)
	requireCat(t, "source", tools.Categories.SourceRead, 2, 10)
	requireInt(t, "repeated", tools.Categories.SourceRead.RepeatedBytes, 5)
	requireCat(t, "diff", tools.Categories.Diff, 1, 3)
	requireCat(t, "test", tools.Categories.Test, 1, 3)
	requireInt(t, "test duration", tools.Categories.Test.DurationMS, 15)
	requireCat(t, "build", tools.Categories.Build, 1, 5)
	requireCat(t, "write", tools.Categories.WriteEdit, 1, 3)
	requireCat(t, "wait", tools.Categories.Wait, 1, 0)
	requireInt(t, "wait duration", tools.Categories.Wait.DurationMS, 2000)
	requireCat(t, "other", tools.Categories.Other, 1, 5)
	requireInt(t, "unclassified", tools.UnclassifiedBPS, 10000/9)
	if tools.Manager.Coverage != CoveragePartial || tools.Manager.UncachedInput != nil || tools.Manager.ToolCalls != nil || tools.Manager.ReceiptCalls != nil {
		t.Fatalf("manager = %+v", tools.Manager)
	}
	blob, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{path, body, version, cred, output, modelID, "99999"} {
		if strings.Contains(string(blob), secret) {
			t.Fatalf("report kept %q", secret)
		}
	}
	if root.ByStage[0].Tools == nil || root.ByStage[0].Tools.ToolCalls != 9 {
		t.Fatalf("stage tools = %+v", root.ByStage[0].Tools)
	}
}

func TestToolEventsIgnoreModelJSON(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	t.Run("pretty assistant keeps the content block only", func(t *testing.T) {
		raw := "{\n \"type\":\"assistant\",\n \"message\":{\"content\":[{\"type\":\"tool_use\",\"id\":\"real\",\"name\":\"Read\",\"input\":\n {\"type\":\"result\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3},\"file_path\":\"SECRET_PATH_TOKEN\"}\n }]}\n}\n"
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: raw,
		}}})
		tools := got.Roots[0].Tools
		if tools.Coverage != CoveragePartial || tools.ToolCalls != 1 || tools.Categories == nil || tools.Categories.SourceRead == nil || tools.Categories.SourceRead.Calls != 1 {
			t.Fatalf("%+v", tools)
		}
		if tools.Categories.Test != nil || tools.ToolResultBytes != nil {
			t.Fatalf("nested result became a tool: %+v", tools)
		}
		requireInt(t, "input", got.Roots[0].Input, 10)
	})
	t.Run("text block and nested input are not calls", func(t *testing.T) {
		stream := `{"type":"assistant","message":{"content":[{"type":"text","text":"{\"type\":\"tool_use\",\"id\":\"fake\",\"name\":\"Bash\",\"input\":{\"command\":\"go test\"}}"},{"type":"tool_use","id":"real","name":"Read","input":{"file_path":"SECRET_PATH_TOKEN","nested":{"type":"tool_use","name":"Bash","input":{"command":"go test"}}}}]}}` + "\n" +
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"real","content":"hi"}]}}` + "\n"
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: stream,
		}}})
		tools := got.Roots[0].Tools
		if tools.ToolCalls != 1 || tools.Coverage != CoverageComplete || tools.Categories.SourceRead == nil {
			t.Fatalf("%+v", tools)
		}
		requireCat(t, "source", tools.Categories.SourceRead, 1, 2)
		if tools.Categories.Test != nil {
			t.Fatal("model JSON became a test call")
		}
	})
	t.Run("result object is not a tool protocol", func(t *testing.T) {
		raw := `{"type":"result","num_turns":1,"result":"{\"type\":\"tool_use\",\"name\":\"Read\",\"input\":{\"command\":\"go test\"}}"}`
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: raw,
		}}})
		tools := got.Roots[0].Tools
		if tools.Coverage != CoverageUnknown || tools.ToolCalls != 0 || tools.Categories != nil {
			t.Fatalf("%+v", tools)
		}
		requireInt(t, "turns", tools.ProviderTurns, 1)
		requireInt(t, "input", got.Roots[0].Input, 10)
		requireInt(t, "unattributed", tools.UnattributedInput, 10)
	})
}

func TestToolStartFinishPairing(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	run := func(stream string) *ToolReport {
		t.Helper()
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev", Receipt: terminal(6, 1), ToolStream: stream,
		}}})
		if got.Roots[0].Tools == nil {
			t.Fatal("missing tools")
		}
		return got.Roots[0].Tools
	}
	t.Run("duplicate finish is one call", func(t *testing.T) {
		line := `{"type":"item.completed","item":{"id":"1","type":"command_execution","command":"go test ./internal/usage","aggregated_output":"ok","duration_ms":20}}`
		tools := run(strings.Join([]string{
			`{"type":"item.started","item":{"id":"1","type":"command_execution","command":"go test ./internal/usage"}}`,
			line,
			line,
			`{"type":"turn.completed"}`,
			`{"type":"turn.completed"}`,
		}, "\n"))
		if tools.Coverage != CoverageComplete || tools.ToolCalls != 1 {
			t.Fatalf("calls %+v", tools)
		}
		requireInt(t, "turns", tools.ProviderTurns, 2)
		requireCat(t, "test", tools.Categories.Test, 1, 2)
		requireInt(t, "duration", tools.Categories.Test.DurationMS, 20)
	})
	t.Run("missing finish keeps the call and drops the size", func(t *testing.T) {
		tools := run(`{"type":"item.started","item":{"id":"1","type":"web_search","query":"SECRET_PATH_TOKEN"}}` + "\n" + `{"type":"turn.completed"}`)
		if tools.Coverage != CoveragePartial || tools.ToolCalls != 1 {
			t.Fatalf("%+v", tools)
		}
		if tools.Categories.Search == nil || tools.Categories.Search.Calls != 1 || tools.Categories.Search.ResultBytes != nil || tools.ToolResultBytes != nil {
			t.Fatalf("search %+v", tools.Categories.Search)
		}
		requireInt(t, "unattributed", tools.UnattributedInput, 6)
	})
	t.Run("disagreeing finish is unknown bytes", func(t *testing.T) {
		tools := run(strings.Join([]string{
			`{"type":"item.completed","item":{"id":"1","type":"command_execution","command":"go test","aggregated_output":"ok","duration_ms":20}}`,
			`{"type":"item.completed","item":{"id":"1","type":"command_execution","command":"go test","aggregated_output":"ok\nfail","duration_ms":20}}`,
		}, "\n"))
		if tools.Coverage != CoveragePartial || tools.ToolCalls != 1 || tools.ToolResultBytes != nil || tools.KnownResultBytes != nil {
			t.Fatalf("%+v", tools)
		}
		requireInt(t, "duration", tools.Categories.Test.DurationMS, 20)
	})
	t.Run("two tools in one turn", func(t *testing.T) {
		tools := run(strings.Join([]string{
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"a","type":"command_execution","command":"rg needle","aggregated_output":"a"}}`,
			`{"type":"item.completed","item":{"id":"b","type":"command_execution","command":"git diff","aggregated_output":"b"}}`,
			`{"type":"turn.completed"}`,
		}, "\n"))
		if tools.ToolCalls != 2 {
			t.Fatalf("calls %d", tools.ToolCalls)
		}
		requireInt(t, "turns", tools.ProviderTurns, 1)
		requireCat(t, "search", tools.Categories.Search, 1, 1)
		requireCat(t, "diff", tools.Categories.Diff, 1, 1)
	})
	t.Run("cursor shell result bytes exclude the command", func(t *testing.T) {
		tools := run(strings.Join([]string{
			`{"type":"tool_call","subtype":"started","call_id":"c1","tool_call":{"shellToolCall":{"args":{"command":"go test SECRET_PATH_TOKEN"}}}}`,
			`{"type":"tool_call","subtype":"completed","call_id":"c1","tool_call":{"shellToolCall":{"args":{"command":"go test SECRET_PATH_TOKEN"},"result":{"success":{"stdout":"ok\n","stderr":"","exitCode":0}}}},"duration_ms":15}`,
		}, "\n"))
		if tools.Coverage != CoverageComplete || tools.ToolCalls != 1 {
			t.Fatalf("%+v", tools)
		}
		requireCat(t, "test", tools.Categories.Test, 1, 3)
		requireInt(t, "duration", tools.Categories.Test.DurationMS, 15)
		blob, _ := json.Marshal(tools)
		if strings.Contains(string(blob), "SECRET_PATH_TOKEN") {
			t.Fatal("command leaked")
		}
	})
}

func TestToolRepeatNeedsContentVersion(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	read := func(id, version, rng, body string) string {
		return `{"type":"item.completed","item":{"id":"` + id + `","type":"command_execution","command":"cat SAME_PATH_TOKEN","aggregated_output":"` + body + `","content_version":"` + version + `","read_range":"` + rng + `"}}`
	}
	t.Run("same version and range", func(t *testing.T) {
		stream := read("a", "v1", "1-2", "abcde") + "\n" + read("b", "v1", "1-2", "abcde") + "\n" + `{"type":"thread.started","thread_id":"t"}`
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(4, 1), ToolStream: stream}}})
		src := got.Roots[0].Tools.Categories.SourceRead
		requireCat(t, "source", src, 2, 10)
		requireInt(t, "repeated", src.RepeatedBytes, 5)
	})
	t.Run("version change is not a repeat", func(t *testing.T) {
		stream := read("a", "v1", "1-2", "abcde") + "\n" + read("b", "v2", "1-2", "abcde") + "\n" + `{"type":"thread.started","thread_id":"t"}`
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(4, 1), ToolStream: stream}}})
		requireInt(t, "repeated", got.Roots[0].Tools.Categories.SourceRead.RepeatedBytes, 0)
	})
	t.Run("range change is not a repeat", func(t *testing.T) {
		stream := read("a", "v1", "1-2", "abcde") + "\n" + read("b", "v1", "3-4", "zzzzz") + "\n" + `{"type":"thread.started","thread_id":"t"}`
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(4, 1), ToolStream: stream}}})
		requireInt(t, "repeated", got.Roots[0].Tools.Categories.SourceRead.RepeatedBytes, 0)
	})
	t.Run("path alone is not a version", func(t *testing.T) {
		stream := `{"type":"item.completed","item":{"id":"a","type":"command_execution","command":"cat SAME_PATH_TOKEN","aggregated_output":"abcde"}}` + "\n" +
			`{"type":"item.completed","item":{"id":"b","type":"command_execution","command":"cat SAME_PATH_TOKEN","aggregated_output":"abcde"}}` + "\n" +
			`{"type":"thread.started","thread_id":"t"}`
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(4, 1), ToolStream: stream}}})
		if got.Roots[0].Tools.Categories.SourceRead.RepeatedBytes != nil {
			t.Fatalf("path match counted as a repeat: %d", *got.Roots[0].Tools.Categories.SourceRead.RepeatedBytes)
		}
	})
	t.Run("attempts do not repeat across each other", func(t *testing.T) {
		one := read("a", "v1", "1-2", "abcd") + "\n" + `{"type":"thread.started","thread_id":"t"}`
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{
			{ID: "a", CardID: "dev", Receipt: terminal(4, 1), ToolStream: one},
			{ID: "b", CardID: "dev", Receipt: terminal(4, 1), ToolStream: one},
		}})
		requireInt(t, "input", got.Roots[0].Input, 8)
		requireInt(t, "repeated", got.Roots[0].Tools.Categories.SourceRead.RepeatedBytes, 0)
		requireCat(t, "source", got.Roots[0].Tools.Categories.SourceRead, 2, 8)
	})
}

func TestUnknownProtocolStaysUnknown(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	stream := strings.Join([]string{
		`{"type":"text","data":"{\"type\":\"tool_use\",\"name\":\"Bash\",\"input\":{\"command\":\"go test\"}}"}`,
		`{"type":"tool_use","name":"Bash","input":{"command":"go test","token":"SECRET_OUTPUT_TOKEN"}}`,
		`{"type":"assistant","message":"sandbox note"}`,
		`{"type":"end","num_turns":2,"usage":{"input_tokens":10,"output_tokens":1}}`,
	}, "\n")
	got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
		ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: stream,
	}}})
	root := got.Roots[0]
	requireInt(t, "input", root.Input, 10)
	tools := root.Tools
	if tools.Coverage != CoverageUnknown || tools.ToolCalls != 0 || tools.Categories != nil {
		t.Fatalf("%+v", tools)
	}
	requireInt(t, "turns", tools.ProviderTurns, 2)
	requireInt(t, "unattributed", tools.UnattributedInput, 10)
	if tools.AttributedInput != nil || tools.ToolResultBytes != nil {
		t.Fatalf("unknown protocol invented measurements: %+v", tools)
	}
	if tools.Manager.Coverage != CoveragePartial || tools.Manager.UncachedInput != nil {
		t.Fatalf("manager %+v", tools.Manager)
	}
	blob, _ := json.Marshal(got)
	if strings.Contains(string(blob), "SECRET_OUTPUT_TOKEN") || strings.Contains(string(blob), "go test") {
		t.Fatal("unknown stream leaked into the report")
	}
}

func TestManagerAttributionIsReserved(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t"}`,
		`{"type":"item.completed","item":{"id":"w","type":"command_execution","command":"cardex wait --objective o1","aggregated_output":""}}`,
		`{"type":"item.completed","item":{"id":"r","type":"command_execution","command":"cardex receipt list","aggregated_output":"[]"}}`,
		`{"type":"item.completed","item":{"id":"s","type":"command_execution","command":"cardex summary","aggregated_output":"x"}}`,
		`{"type":"item.completed","item":{"id":"v","type":"command_execution","command":"cardex verify","aggregated_output":"y"}}`,
	}, "\n")
	got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
		ID: "a", CardID: "dev", Receipt: terminal(18, 1), ToolStream: stream,
	}}})
	tools := got.Roots[0].Tools
	requireInt(t, "input", got.Roots[0].Input, 18)
	requireInt(t, "unattributed", tools.UnattributedInput, 18)
	if tools.ToolCalls != 4 || tools.Categories.Wait == nil || tools.Categories.Wait.Calls != 1 || tools.Categories.Other == nil || tools.Categories.Other.Calls != 3 {
		t.Fatalf("cli commands were not ordinary executor tools: %+v", tools.Categories)
	}
	mgr := tools.Manager
	if mgr.Coverage != CoveragePartial || mgr.ManagerTurns != nil || mgr.ToolCalls != nil || mgr.ReceiptCalls != nil || mgr.SummaryCalls != nil || mgr.VerifyCalls != nil || mgr.PollCalls != nil || mgr.EmptyWakes != nil || mgr.DuplicateWakes != nil || mgr.UncachedInput != nil {
		t.Fatalf("manager cost was derived from CLI calls: %+v", mgr)
	}
}

func TestToolBytesStayOutOfTokens(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	huge := strings.Repeat("x", 5000)
	stream := `{"type":"item.completed","item":{"id":"1","type":"command_execution","command":"cat file","aggregated_output":"` + huge + `"}}` + "\n" + `{"type":"thread.started","thread_id":"t"}`
	receipt := terminal(10, 1)
	receipt.ToolCalls = n(7)
	got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
		ID: "a", CardID: "dev", Receipt: receipt, ToolStream: stream,
	}}})
	root := got.Roots[0]
	requireInt(t, "input", root.Input, 10)
	requireInt(t, "output", root.Output, 1)
	if root.Tools.ToolCalls != 1 {
		t.Fatalf("receipt tool_calls replaced the stream: %d", root.Tools.ToolCalls)
	}
	requireInt(t, "bytes", root.Tools.ToolResultBytes, 5000)
	requireInt(t, "unattributed", root.Tools.UnattributedInput, 10)
	if root.Tools.AttributedInput != nil {
		t.Fatal("bytes were assigned as input tokens")
	}
	if root.KnownInput == nil || *root.KnownInput != 10 {
		t.Fatalf("known input = %+v", root.KnownInput)
	}
}

func TestToolAttributionSplitsEvidenceAndGaps(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	design := Card{ID: "design", ObjectiveID: "obj", Kind: kindDesign, Status: statusMerged}
	tool := func(id, out string) string {
		return `{"type":"item.completed","item":{"id":"` + id + `","type":"command_execution","command":"go test ./pkg","aggregated_output":"` + out + `"}}` + "\n" + `{"type":"thread.started","thread_id":"t"}`
	}
	t.Run("strict stays off the ordinary total", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{
			{ID: "n", CardID: "dev", Receipt: terminal(10, 1), ToolStream: tool("n", "ok")},
			{ID: "s", CardID: "dev", Evidence: EvidenceStrict, Receipt: terminal(500, 1), ToolStream: tool("s", "nope")},
		}})
		root := got.Roots[0]
		requireInt(t, "ordinary input", root.Input, 10)
		requireInt(t, "strict input", root.Strict.Input, 500)
		requireCat(t, "ordinary test", root.Tools.Categories.Test, 1, 2)
		requireCat(t, "strict test", root.Strict.Tools.Categories.Test, 1, 4)
		requireInt(t, "ordinary unattributed", root.Tools.UnattributedInput, 10)
	})
	t.Run("a streamless attempt keeps the rollup partial", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{
			{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: tool("a", "ok")},
			{ID: "b", CardID: "dev", Receipt: terminal(6, 1)},
		}})
		root := got.Roots[0]
		requireInt(t, "input", root.Input, 16)
		if root.Tools.Coverage != CoveragePartial {
			t.Fatalf("coverage %s", root.Tools.Coverage)
		}
		requireInt(t, "unattributed", root.Tools.UnattributedInput, 16)
		if root.Tools.ToolResultBytes != nil {
			t.Fatal("full byte total included an unscanned attempt")
		}
		requireInt(t, "known bytes", root.Tools.KnownResultBytes, 2)
	})
	t.Run("shared tools stay off the root", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev, design}, Attempts: []Attempt{
			{ID: "d", CardID: "dev", Receipt: terminal(10, 1)},
			{ID: "g", CardID: "design", Receipt: terminal(100, 1), ToolStream: tool("g", "ok")},
		}})
		if got.Roots[0].Tools != nil {
			t.Fatal("shared tools were copied onto the root")
		}
		requireInt(t, "dev", got.Roots[0].Input, 10)
		requireCat(t, "shared", got.Shared[0].Tools.Categories.Test, 1, 2)
		requireInt(t, "shared input", got.Shared[0].Input, 100)
	})
	t.Run("unknown chain is not a complete attribution", func(t *testing.T) {
		got := Summarize(Graph{Attempts: []Attempt{{
			ID: "z", CardID: "missing", Receipt: terminal(8, 1), ToolStream: tool("z", "ok"),
		}}})
		if got.Unknown.Input != nil {
			t.Fatal("unknown chain published a full input")
		}
		requireInt(t, "known", got.Unknown.KnownInput, 8)
		tools := got.Unknown.Tools
		if tools.Coverage != CoveragePartial || tools.UnattributedInput != nil {
			t.Fatalf("unknown tools %+v", tools)
		}
		requireInt(t, "known unattributed", tools.KnownUnattributedInput, 8)
		if got.Unknown.Attempts[0].Tools == nil || got.Unknown.Attempts[0].Tools.Coverage != CoverageComplete {
			t.Fatalf("attempt view %+v", got.Unknown.Attempts[0].Tools)
		}
	})
	t.Run("conflicting duplicate drops the stream", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{
			{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: tool("a", "ok")},
			{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: tool("b", "no")},
		}})
		root := got.Roots[0]
		if root.Input != nil || root.Tools != nil || root.ConflictAttempts != 1 || root.Attempts[0].Tools != nil {
			t.Fatalf("%+v", root)
		}
	})
	t.Run("identical stream is counted once", func(t *testing.T) {
		body := Attempt{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: tool("a", "ok")}
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{body, body}})
		if got.Roots[0].AttemptCount != 1 || got.Roots[0].Tools.ToolCalls != 1 {
			t.Fatalf("attempt %d calls %d", got.Roots[0].AttemptCount, got.Roots[0].Tools.ToolCalls)
		}
		requireInt(t, "input", got.Roots[0].Input, 10)
	})
}

func TestToolShellWrappedClassification(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/zsh -lc 'go test ./internal/usage'","aggregated_output":"ok","duration_ms":1250}}`,
		`{"type":"item.completed","item":{"id":"s1","type":"command_execution","command":"/bin/bash -lc 'rg SECRET_NEEDLE internal/'","aggregated_output":"hit","duration_ms":30}}`,
		`{"type":"item.completed","item":{"id":"d1","type":"command_execution","command":"/bin/zsh -lc 'git -C /repo diff -- SECRET_PATH'","aggregated_output":"@@","duration_ms":15}}`,
		`{"type":"turn.completed"}`,
	}, "\n")
	got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
		ID: "a", CardID: "dev", Receipt: terminal(20, 2), ToolStream: stream,
	}}})
	tools := got.Roots[0].Tools
	if tools == nil || tools.Coverage != CoverageComplete || tools.ToolCalls != 3 {
		t.Fatalf("tools=%+v", tools)
	}
	if tools.Categories == nil || tools.Categories.Other != nil {
		t.Fatalf("shell-wrapped known tools fell into Other: %+v", tools.Categories)
	}
	requireCat(t, "test", tools.Categories.Test, 1, 2)
	requireInt(t, "test duration", tools.Categories.Test.DurationMS, 1250)
	requireCat(t, "search", tools.Categories.Search, 1, 3)
	requireCat(t, "diff", tools.Categories.Diff, 1, 2)
	blob, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SECRET_NEEDLE", "SECRET_PATH", "/bin/zsh"} {
		if strings.Contains(string(blob), secret) {
			t.Fatalf("tool report leaked %q", secret)
		}
	}
}

func TestToolShortCircuitAndHeredocDoNotFabricateTestDuration(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{name: "false && go test", cmd: `false && go test ./...`},
		{name: "zsh false && go test", cmd: `/bin/zsh -lc 'false && go test ./internal/usage'`},
		{name: "true || go test", cmd: `true || go test ./...`},
		{name: "cat single-quoted heredoc", cmd: "cat <<'EOF'\ngo test ./...\nEOF"},
		{name: "cat unquoted heredoc", cmd: "cat <<EOF\ngo test ./...\nEOF"},
		{name: "bash heredoc", cmd: "bash <<'EOF'\ngo test ./...\nEOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			itemJSON, err := json.Marshal(map[string]any{
				"type": "item.completed",
				"item": map[string]any{
					"id":                "c1",
					"type":              "command_execution",
					"command":           tc.cmd,
					"aggregated_output": "",
					"duration_ms":       1500,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			stream := strings.Join([]string{
				`{"type":"thread.started","thread_id":"th"}`,
				`{"type":"turn.started"}`,
				string(itemJSON),
				`{"type":"turn.completed"}`,
			}, "\n")
			got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
				ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: stream,
			}}})
			tools := got.Roots[0].Tools
			if tools == nil || tools.Categories == nil {
				t.Fatalf("tools=%+v", tools)
			}
			if tools.Categories.Test != nil && tools.Categories.Test.DurationMS != nil && *tools.Categories.Test.DurationMS > 0 {
				t.Fatalf("fabricated positive test duration in ToolReport: %+v", tools.Categories.Test)
			}
			if tools.Categories.Test != nil {
				t.Fatalf("expected nil Test category for %q, got %+v", tc.cmd, tools.Categories.Test)
			}
		})
	}
}

func requireCat(t *testing.T, name string, got *ToolCategoryStat, calls, bytes int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s missing", name)
	}
	if got.Calls != calls {
		t.Fatalf("%s calls = %d, want %d", name, got.Calls, calls)
	}
	requireInt(t, name+" bytes", got.ResultBytes, bytes)
	requireInt(t, name+" known bytes", got.KnownResultBytes, bytes)
}
