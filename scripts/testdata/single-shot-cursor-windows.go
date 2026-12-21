package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--fixture-descendant" {
		time.Sleep(28 * time.Second)
		return
	}
	exe, err := os.Executable()
	must(err)
	dir := filepath.Dir(exe)
	b, err := os.ReadFile(filepath.Join(dir, "case"))
	must(err)
	scenario := strings.TrimSpace(string(b))
	model, print := "", false
	for i := 1; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--model":
			if i+1 >= len(os.Args) {
				panic("missing --model value")
			}
			i++
			model = os.Args[i]
		case "--print":
			print = true
		}
	}
	if !print || model != "spike-fixture-model" {
		panic("unexpected synthetic route")
	}
	receipt := filepath.Join(dir, "receipt")
	log, err := os.OpenFile(receipt, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	must(err)
	_, err = fmt.Fprintf(log, "%d %d %s\n", os.Getpid(), time.Now().UnixNano(), model)
	must(err)
	must(log.Close())
	if scenario == "deadline" || scenario == "canceled" || scenario == "lost-host" || scenario == "lost-supervisor" {
		child := exec.Command(exe, "--fixture-descendant")
		must(child.Start())
		// Rename only after the child handle exists and the receipt is complete.
		must(os.WriteFile(receipt+".child.tmp", []byte(fmt.Sprint(child.Process.Pid)), 0600))
		must(os.Rename(receipt+".child.tmp", receipt+".child"))
		// Bounded even if the candidate accidentally launches outside containment.
		time.Sleep(28 * time.Second)
		must(child.Wait())
	}
	if strings.HasPrefix(scenario, "post-") || scenario == "acceptance-fails" || scenario == "positive" || scenario == "legacy-post" || scenario == "invalid-result" {
		result := "## 结论\nsynthetic Windows spike result\n"
		if scenario == "invalid-result" {
			result = "## not a result heading\nsynthetic artifact\n"
		}
		must(os.WriteFile(".cardex-result.md", []byte(result), 0600))
		must(os.WriteFile("evidence.txt", []byte("adequate evidence\n"), 0600))
	}
	switch scenario {
	case "pre-timeout", "post-timeout":
		fmt.Println(`{"type":"error","error":"context deadline exceeded"}`)
	case "pre-transport", "post-transport", "legacy-post":
		fmt.Println(`{"type":"error","error":"connection reset"}`)
	case "post-unavailable":
		fmt.Println(`{"type":"error","error":"unknown model"}`)
	case "post-unknown":
		fmt.Println(`{"type":"error","error":"synthetic unclassified terminal"}`)
	case "post-explicit-fault-zero":
		fmt.Println(`{"type":"error","error":"connection reset"}`)
		return
	case "post-unclassified-fault-zero":
		fmt.Println(`{"type":"result","subtype":"error_unknown","is_error":true,"result":"synthetic unclassified terminal"}`)
		return
	default:
		fmt.Println(`{"type":"result","subtype":"success","result":"synthetic fixture only","is_error":false,"usage":{"inputTokens":10,"outputTokens":4,"cacheReadTokens":3,"cacheWriteTokens":2}}`)
		return
	}
	os.Exit(23)
}
