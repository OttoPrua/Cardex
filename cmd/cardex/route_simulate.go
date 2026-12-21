package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"

	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
)

func inspectRoutes(home string, read func(string, *store.Store) error) error {
	dir, err := homePath(home)
	if err != nil {
		return err
	}
	if err := homeguard.Check(dir); err != nil {
		return err
	}
	var readErr error
	if err := store.Inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
		readErr = read(dir, db)
	}); err != nil {
		return err
	}
	return readErr
}

func routeSimulate(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("route simulate", "preview automatic routes and subscription rules (including release_within) without changing the store", "<card> [--policy current|soft|full|balanced] [--json]", stdout, stderr)
	policy := fs.String("policy", "full", "compare current with soft, full, or balanced; current runs no comparison")
	if code, ok := parseSet(fs, hoistFlags(fs, args)); !ok {
		return code
	}
	if fs.NArg() != 1 || (*policy != "current" && *policy != "soft" && *policy != "full" && *policy != "balanced") {
		fmt.Fprintln(stderr, "route simulate <card> [--policy current|soft|full|balanced] [--json]")
		return 2
	}
	var result sched.RouteSimulation
	err := inspectRoutes(home, func(dir string, db *store.Store) error {
		var err error
		result, err = (&sched.Runner{Home: dir}).SimulateRoute(context.Background(), db, fs.Arg(0), *policy)
		return err
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !asJSON {
		fmt.Fprintf(stdout, "card %s  tier %s  kind %s  status %s  path %s\n", result.Card, result.Tier, result.Kind, result.Status, result.Path)
	}
	return writeJSON(stdout, result)
}
