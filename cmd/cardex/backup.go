package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/OttoPrua/Cardex/internal/store"
)

func cmdBackup(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("backup", "create a protected database snapshot", "--pre-upgrade [--reason <text>]", stdout, stderr)
	preUpgrade := fs.Bool("pre-upgrade", false, "create a protected pre-upgrade snapshot")
	reason := fs.String("reason", "", "optional short label for the pre-upgrade snapshot filename")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if !*preUpgrade {
		fmt.Fprintln(stderr, "backup requires --pre-upgrade")
		return 2
	}
	home, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	dbPath := filepath.Join(home, "cardex.db")
	info, err := os.Stat(dbPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		fmt.Fprintln(stderr, "backup requires an initialized database")
		return 1
	}
	db, err := store.OpenForBackup(dbPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = db.Close() }()
	path, err := db.BackupBeforeUpgrade(context.Background(), *reason)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, map[string]any{"path": path, "kind": "pre-upgrade"})
	}
	fmt.Fprintln(stdout, path)
	return 0
}
