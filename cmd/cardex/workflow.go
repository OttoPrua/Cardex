package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/loop"
)

const workflowUsage = `workflow — manage local routing and objective presets
  list [--json]
  show <name> [--json]
  import <file> [--force]
  export <name> [--out <file>]
  apply <name>     activate globally (undo with route profile clear)
`

type workflowView struct {
	loop.WorkflowConfig
	Status   string   `json:"status"`
	Warnings []string `json:"warnings,omitempty"`
}

func workflowStatus(w loop.WorkflowConfig, active string, now time.Time) string {
	if w.Profile.ExpiresAt != nil && !now.Before(*w.Profile.ExpiresAt) {
		return "expired"
	}
	if !w.Shadowed && w.Name == active {
		return "active"
	}
	return "inactive"
}

func findWorkflow(cfg loop.Config, name string) (loop.WorkflowConfig, error) {
	for _, w := range cfg.Workflows {
		if w.Name == name {
			return w, nil
		}
	}
	return loop.WorkflowConfig{}, fmt.Errorf("unknown or invalid workflow %q (see workflow list for warnings)", name)
}

func cmdWorkflow(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, workflowUsage) {
		return 0
	}
	verb := args[0]
	fs := newFlagSet("workflow "+verb, "manage local workflow presets", workflowUsage, stdout, stderr)
	var force bool
	var out string
	want := 1
	switch verb {
	case "list":
		want = 0
	case "show", "apply":
	case "import":
		fs.BoolVar(&force, "force", false, "replace an existing workflow file")
	case "export":
		fs.StringVar(&out, "out", "", "write the template to a new file")
	default:
		fmt.Fprint(stderr, workflowUsage)
		return 2
	}
	if code, ok := parseSet(fs, flagsFirst(fs, args[1:])); !ok {
		return code
	}
	if fs.NArg() != want {
		fmt.Fprint(stderr, workflowUsage)
		return 2
	}
	dir, err := homePath(home)
	if err == nil {
		err = homeguard.Check(dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if verb == "import" {
		name, err := loop.ImportWorkflow(dir, fs.Arg(0), force)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return emit(stdout, asJSON, map[string]string{"name": name}, "imported "+name)
	}

	cfg := loop.LoadConfig(dir)
	now := time.Now()
	if verb == "list" {
		views := make([]workflowView, 0, len(cfg.Workflows))
		for _, w := range cfg.Workflows {
			status := workflowStatus(w, cfg.ActiveProfile, now)
			if !asJSON {
				fmt.Fprintf(stdout, "%s\t%s\t%s\n", w.Name, status, w.Description)
			} else {
				views = append(views, workflowView{WorkflowConfig: w, Status: status})
			}
		}
		if asJSON {
			return writeJSON(stdout, map[string]any{"workflows": views, "active_profile": cfg.ActiveProfile, "warnings": cfg.Warnings})
		}
		for _, warning := range cfg.Warnings {
			fmt.Fprintln(stderr, "warning:", warning)
		}
		return 0
	}

	w, err := findWorkflow(cfg, fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	switch verb {
	case "apply":
		if w.Shadowed {
			fmt.Fprintf(stderr, "workflow %q is shadowed by config.json dispatch_profiles\n", w.Name)
			return 1
		}
		if workflowStatus(w, cfg.ActiveProfile, now) == "expired" {
			fmt.Fprintf(stderr, "workflow %q has expired\n", w.Name)
			return 1
		}
		if err := loop.SetActiveProfile(dir, w.Name); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		cfg.ActiveProfile = w.Name
	case "export":
		if workflowStatus(w, cfg.ActiveProfile, now) == "expired" {
			w.Profile.ExpiresAt = nil
		}
		if err := exportWorkflow(stdout, out, w); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	status := workflowStatus(w, cfg.ActiveProfile, now)
	if asJSON {
		return writeJSON(stdout, workflowView{WorkflowConfig: w, Status: status, Warnings: cfg.Warnings})
	}
	fmt.Fprintf(stdout, "%s\t%s\n", w.Name, status)
	for _, warning := range cfg.Warnings {
		fmt.Fprintln(stderr, "warning:", warning)
	}
	if verb == "show" {
		return writeJSON(stdout, w)
	}
	return 0
}

func exportWorkflow(stdout io.Writer, path string, w loop.WorkflowConfig) error {
	var buf bytes.Buffer
	if err := encodeJSON(&buf, w); err != nil {
		return err
	}
	// Keep readable formatting when it fits. At the limit even the encoder's
	// final newline can prevent the exported template from being imported.
	if buf.Len() > loop.MaxWorkflowBytes {
		var compact bytes.Buffer
		if err := json.Compact(&compact, buf.Bytes()); err != nil {
			return err
		}
		if compact.Len() > loop.MaxWorkflowBytes {
			return fmt.Errorf("normalized workflow exceeds 64 KiB")
		}
		buf = compact
	}
	if path == "" {
		_, err := buf.WriteTo(stdout)
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := buf.WriteTo(f)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}
