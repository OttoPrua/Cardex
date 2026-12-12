package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("testjsonsum", flag.ContinueOnError)
	fs.SetOutput(stderr)
	top := fs.Int("top", 20, "ranked top-level tests and subtests to print")
	format := fs.String("format", "md", "output format: md or json")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: testjsonsum [-top N] [-format md|json] [file ...]\n\n")
		fmt.Fprintf(stderr, "Read go test -json events from files, or from stdin when no file is given.\n")
		fmt.Fprintf(stderr, "Package totals use top-level tests only. Subtest elapsed time is listed separately.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch *format {
	case "md", "json":
	default:
		fmt.Fprintf(stderr, "unknown -format %q\n", *format)
		return 2
	}
	var readers []io.Reader
	if fs.NArg() == 0 {
		readers = []io.Reader{stdin}
	} else {
		var files []*os.File
		for _, path := range fs.Args() {
			f, err := os.Open(path)
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			files = append(files, f)
			readers = append(readers, f)
		}
		defer func() {
			for _, f := range files {
				f.Close()
			}
		}()
	}
	sum, err := SummarizeReaders(readers, *top)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if sum.Truncated {
		fmt.Fprintf(stderr, "truncated json: %s\n", sum.Warning)
	}
	var werr error
	if *format == "json" {
		werr = WriteJSON(stdout, sum)
	} else {
		werr = Report(stdout, sum)
	}
	if werr != nil {
		fmt.Fprintf(stderr, "%v\n", werr)
		return 1
	}
	return 0
}
