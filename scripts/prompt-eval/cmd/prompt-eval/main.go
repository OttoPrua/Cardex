package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	prompteval "github.com/OttoPrua/Cardex/scripts/prompt-eval"
)

type pathFlags []string

func (p *pathFlags) String() string {
	return fmt.Sprint([]string(*p))
}

func (p *pathFlags) Set(value string) error {
	*p = append(*p, value)
	return nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "compare" {
		fmt.Fprintln(stderr, "usage: prompt-eval compare --baseline <path> --candidate <path> --out <dir>")
		return 2
	}
	flags := flag.NewFlagSet("compare", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var baselinePaths, candidatePaths pathFlags
	flags.Var(&baselinePaths, "baseline", "baseline run.json or directory; repeatable")
	flags.Var(&candidatePaths, "candidate", "candidate run.json or directory; repeatable")
	outDir := flags.String("out", "", "directory for compare.json and compare.md")
	singleArm := flags.Bool("single-arm", false, "validate one 8x1 connectivity arm")
	maxSessions := flags.Int("max-sessions", prompteval.MaxComparisonSessions, "session cap (maximum 32)")
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *outDir == "" {
		fmt.Fprintln(stderr, "compare requires --out and no positional arguments")
		return 2
	}
	if *singleArm {
		if (len(baselinePaths) == 0) == (len(candidatePaths) == 0) {
			fmt.Fprintln(stderr, "single-arm mode requires exactly one of --baseline or --candidate")
			return 2
		}
	} else if len(baselinePaths) == 0 || len(candidatePaths) == 0 {
		fmt.Fprintln(stderr, "paired mode requires --baseline and --candidate")
		return 2
	}

	baseline, err := prompteval.LoadRecordedRuns(baselinePaths...)
	if err != nil && len(baselinePaths) > 0 {
		fmt.Fprintf(stderr, "load baseline: %v\n", err)
		return 2
	}
	candidate, err := prompteval.LoadRecordedRuns(candidatePaths...)
	if err != nil && len(candidatePaths) > 0 {
		fmt.Fprintf(stderr, "load candidate: %v\n", err)
		return 2
	}
	result, err := prompteval.Compare(baseline, candidate, prompteval.CompareOptions{
		SingleArm: *singleArm, MaxSessions: *maxSessions,
	})
	if err != nil {
		fmt.Fprintf(stderr, "compare: %v\n", err)
		return 2
	}
	if err := prompteval.WriteComparison(*outDir, result); err != nil {
		fmt.Fprintf(stderr, "write comparison: %v\n", err)
		return 2
	}
	fmt.Fprintf(stdout, "%s: %s/compare.json\n", result.Verdict, *outDir)
	switch result.Verdict {
	case prompteval.VerdictPass:
		return 0
	case prompteval.VerdictRegress, prompteval.VerdictFlaky:
		return 1
	default:
		return 2
	}
}
