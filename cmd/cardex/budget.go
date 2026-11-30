package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"

	"github.com/OttoPrua/Cardex/internal/store"
)

func budgetReport(home string, args []string, objective bool, stdout, stderr io.Writer) int {
	name := "card usage"
	if objective {
		name = "objective budget"
	}
	fs := newFlagSet(name, "read the persisted usage ledger", "<id> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		fmt.Fprintln(stderr, name+" requires an id")
		return 2
	}
	dir, err := homePath(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx := context.Background()
	var out any
	var readErr error
	err = store.Inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
		id := fs.Arg(0)
		if objective {
			if _, readErr = db.GetObjective(ctx, id); readErr != nil {
				return
			}
			out, readErr = db.StrictBudgetStatus(ctx, id)
		} else {
			out, readErr = db.SummarizeCardUsage(ctx, id)
		}
	})
	if err == nil {
		err = readErr
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeJSON(stdout, out)
}
