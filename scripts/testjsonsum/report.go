package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// Report writes a markdown profile. Parent and subtest elapsed times are listed
// together and are not added into the package wall.
func Report(w io.Writer, sum *Summary) error {
	var b strings.Builder
	b.WriteString("# go test -json 耗时汇总\n\n")
	b.WriteString("时间只从 JSON 事件读取，没有改测试 helper。\n\n")
	b.WriteString("- `elapsed_ms` 是事件里的 Elapsed（`--- PASS/FAIL/SKIP` 上的秒数，分辨率 0.01s，测试包的单调钟）。顺序子测试已经含在父测试的 elapsed 里；父测试等待 `t.Parallel` 子测试的时间不含在父 elapsed 里。排序用这个数。\n")
	b.WriteString("- `wall_ms` 是该测试 `run` 到 `pass`/`fail`/`skip` 的 JSON 时间戳跨度。它和 elapsed 通常接近。相差超过 500ms 时标成偏离：时间戳跟着墙上时钟，elapsed 不跟着。\n")
	b.WriteString("- `package_wall_ms` 是包级事件的 Elapsed，即这次测试进程的墙钟。包合计只累加顶层测试的 elapsed，不把子测试再加一遍。\n")
	b.WriteString("- `parallel_overlap_ms` 是顶层测试运行区间（去掉该测试自己的 PAUSE 间隙）的求和减去并集。子测试区间不参与，嵌套不会被当成并行。\n")
	b.WriteString("- `exclusive_ms` 是父 elapsed 减去落在父测试时间戳跨度里的子测试 elapsed。同一次 `t.Run` 名字里的斜杠不会把后启动的兄弟算进先启动的子测试。出现过 PAUSE 的子测试不从父 elapsed 里扣。\n")
	b.WriteString("- 条数里的 pass/fail/skip/incomplete 含父子测试，只用于计数。包是否通过看包级 `result`，不看条数相加。\n\n")
	if sum.Truncated {
		fmt.Fprintf(&b, "输入在解析完之前截断：%s\n\n", sum.Warning)
	}
	for _, p := range sum.Packages {
		writePackage(&b, &p)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writePackage(b *strings.Builder, p *PackageSummary) {
	fmt.Fprintf(b, "## %s\n\n", p.Package)
	fmt.Fprintf(b, "- result: `%s`\n", p.Result)
	if p.FailedBuild != "" {
		fmt.Fprintf(b, "- failed_build: `%s`\n", p.FailedBuild)
	}
	fmt.Fprintf(b, "- package_wall_ms: %s\n", knownMS(p.PackageWallKnown, p.PackageWallMS, false))
	fmt.Fprintf(b, "- top_level_elapsed_sum_ms: %d\n", p.TopLevelElapsedSumMS)
	fmt.Fprintf(b, "- direct_subtest_elapsed_sum_ms: %d（分解，未加入 package_wall，也未加入 top_level_elapsed_sum）\n", p.DirectSubtestElapsedSumMS)
	fmt.Fprintf(b, "- parallel_overlap_ms: %d\n", p.ParallelOverlapMS)
	if p.WallSkewCount > 0 {
		fmt.Fprintf(b, "- wall_skew_count: %d\n", p.WallSkewCount)
		fmt.Fprintf(b, "- wall_skew_ms: %d（仅顶层测试；时间戳跨度与 elapsed 之差的绝对值之和，不加入 package_wall）\n", p.WallSkewMS)
	}
	fmt.Fprintf(b, "- subtest_parallel_overlap_ms: %d\n", p.SubtestParallelOverlapMS)
	fmt.Fprintf(b, "- top_level_running_sum_ms: %d\n", p.TopLevelRunningSumMS)
	fmt.Fprintf(b, "- top_level_running_union_ms: %d\n", p.TopLevelRunningUnionMS)
	fmt.Fprintf(b, "- top_level_count: %d\n", p.TopLevelCount)
	fmt.Fprintf(b, "- subtest_count: %d\n", p.SubtestCount)
	fmt.Fprintf(b, "- pass: %d fail: %d skip: %d incomplete: %d（含子测试）\n", p.Pass, p.Fail, p.Skip, p.Incomplete)
	if p.Result != "pass" {
		b.WriteString("- 这次运行不是绿色基线。\n")
	}
	b.WriteString("\n")
	b.WriteString("### 顶层测试\n\n")
	b.WriteString("按 elapsed_ms 从高到低。子测试行是分解，不能与顶层行相加。\n\n")
	b.WriteString("| rank | package | test | subtest | elapsed_ms | wall_ms | exclusive_ms | result |\n")
	b.WriteString("|---:|---|---|---|---:|---:|---:|---|\n")
	for i, g := range p.TopGroups {
		writeRow(b, fmt.Sprintf("%d", i+1), g.Row)
		shown := len(g.Subtests)
		const capN = 12
		if shown > capN {
			shown = capN
		}
		for _, sub := range g.Subtests[:shown] {
			writeRow(b, "", sub)
		}
		if len(g.Subtests) > shown {
			fmt.Fprintf(b, "| | | | | | | | 其余 %d 个直接子测试省略 |\n", len(g.Subtests)-shown)
		}
	}
	b.WriteString("\n### 最慢子测试\n\n")
	b.WriteString("按 elapsed_ms 从高到低。这些行已经出现在父测试的 elapsed 里（顺序，且启动时间落在父测试跨度内）或与父测试并行（出现过 PAUSE）。不要加进包墙钟。\n\n")
	b.WriteString("| rank | package | test | subtest | elapsed_ms | wall_ms | exclusive_ms | result |\n")
	b.WriteString("|---:|---|---|---|---:|---:|---:|---|\n")
	for i, row := range p.TopSubtests {
		writeRow(b, fmt.Sprintf("%d", i+1), row)
	}
	b.WriteString("\n")
	if len(p.Failures) == 0 && strings.TrimSpace(p.Excerpt) == "" {
		b.WriteString("### 失败\n\n无。\n\n")
		return
	}
	b.WriteString("### 失败与未完成\n\n")
	if p.Excerpt != "" {
		fmt.Fprintf(b, "包输出摘录：\n\n```text\n%s\n```\n\n", p.Excerpt)
	}
	for _, f := range p.Failures {
		name := f.Test
		if f.Subtest != "" {
			name += "/" + f.Subtest
		}
		fmt.Fprintf(b, "- `%s` result `%s`\n", name, f.Result)
		if f.Excerpt != "" {
			fmt.Fprintf(b, "\n```text\n%s\n```\n\n", f.Excerpt)
		}
	}
}

func writeRow(b *strings.Builder, rank string, row Row) {
	excl := "—"
	if row.ExclusiveKnown {
		excl = fmt.Sprintf("%d", row.ExclusiveMS)
		if row.ChildElapsedExceedsParentMS > 0 {
			excl = fmt.Sprintf("%d（子测试超出父测试 %d）", row.ExclusiveMS, row.ChildElapsedExceedsParentMS)
		}
	}
	fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s |\n",
		rank,
		cell(row.Package),
		cell(row.Test),
		cell(row.Subtest),
		knownMS(row.ElapsedKnown, row.ElapsedMS, false),
		wallCell(row),
		cell(excl),
		cell(row.Result),
	)
}

func wallCell(row Row) string {
	text := knownMS(row.WallKnown, row.WallMS, row.WallEstimated)
	if row.WallSkew {
		text += "（偏离）"
	}
	return text
}

func knownMS(known bool, ms int64, estimated bool) string {
	if !known {
		return "—"
	}
	text := fmt.Sprintf("%d", ms)
	if estimated {
		text += "（估算）"
	}
	if ms >= 1000 || ms <= -1000 {
		text += fmt.Sprintf("（%s）", time.Duration(ms)*time.Millisecond)
	}
	return text
}

func cell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// WriteJSON writes the summary as indented JSON.
func WriteJSON(w io.Writer, sum *Summary) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(sum)
}
